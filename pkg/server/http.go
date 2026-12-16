package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"hash/maphash"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
	"golang.org/x/time/rate"
)

const requestTimeout = 15 * time.Second

var (
	errInvalidRequest = errors.New("invalid request")
	errNotAllowed     = errors.New("trigger author is not allowed")
	errNotFound       = errors.New("target or event not found")
	errConflict       = errors.New("task state conflicts with the request")
	errQueueFull      = errors.New("task queue is full")
	errGitHub         = errors.New("GitHub validation unavailable")
	admissionHash     = maphash.MakeSeed()
)

type Service struct {
	cfg               *Config
	store             *db.Store
	cipher            *db.Cipher
	github            *github.Client
	feedback          *github.Client
	reactions         *github.Client
	logger            *slog.Logger
	maintenance       []maintenanceJob
	remoteURL         func(string) string
	workReady         chan struct{}
	bootID            string
	systemdInvocation string
	admissionLocks    [64]sync.Mutex
	runsMu            sync.Mutex
	runs              map[string]*activeRun
	commentAuthorID   atomic.Int64
}

// A closure lookup and the final check before reserving the same target must not overlap.
func (s *Service) admissionLock(t common.Target) *sync.Mutex {
	return &s.admissionLocks[maphash.Comparable(admissionHash, t)%uint64(len(s.admissionLocks))]
}

func NewService(cfg *Config, store *db.Store, github *github.Client, logger *slog.Logger) (*Service, error) {
	cipher, err := db.NewCipher(cfg.EncryptionKey)
	if err != nil {
		return nil, err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, err
	}
	// Keep reaction, comment and task API rate-limit caches independent.
	feedback, err := github.Clone()
	if err != nil {
		return nil, err
	}
	reactions, err := github.Clone()
	if err != nil {
		return nil, err
	}
	service := &Service{
		cfg:               cfg,
		store:             store,
		cipher:            cipher,
		github:            github,
		feedback:          feedback,
		reactions:         reactions,
		logger:            logger,
		remoteURL:         runner.GitHubRemote,
		workReady:         make(chan struct{}, 1),
		runs:              make(map[string]*activeRun),
		bootID:            strings.TrimSpace(string(boot)),
		systemdInvocation: currentSystemdInvocation(),
	}
	service.maintenance = []maintenanceJob{
		newMaintenanceJob("expire idle tasks", service.expireTasks, requestTimeout),
		newMaintenanceJob("deliver pending comments", service.deliverComments, 0),
		newMaintenanceJob("finish task cleanup", service.cleanFinalizedTasks, 0),
		newMaintenanceJob("reconcile pending publication", service.publishPending, 0),
		newMaintenanceJob("reconcile progress labels", service.reconcileLabels, requestTimeout),
	}
	if service.systemdInvocation != "" {
		logger.Info("systemd restart recovery enabled")
	}
	return service, nil
}

func (s *Service) Handler() http.Handler {
	return s.handler(rate.Every(time.Second))
}

func limitRequests(limiter *rate.Limiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !limiter.Allow() {
			w.Header().Set("Retry-After", "1")
			common.ErrorJSON(w, http.StatusTooManyRequests, "")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Service) handler(limit rate.Limit) http.Handler {
	authenticated := rate.NewLimiter(limit, 5)
	rejected := rate.NewLimiter(limit, 5)
	denied := limitRequests(rejected, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.logger.ErrorContext(r.Context(), "request authentication failed", common.LogStatus, http.StatusUnauthorized)
		w.Header().Set("WWW-Authenticate", "Bearer")
		common.ErrorJSON(w, http.StatusUnauthorized, "")
	}))
	protected := func(handler http.HandlerFunc) http.Handler {
		logged := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			s.logger.DebugContext(r.Context(), "handling authenticated request")
			handler(w, r)
			s.logger.DebugContext(r.Context(), "request handled", "duration_ms", time.Since(start).Milliseconds())
		})
		return common.BearerAuth(s.cfg.APIKey, limitRequests(authenticated, logged), denied)
	}
	mux := http.NewServeMux()
	mux.Handle("POST "+common.EndpointTasksInit, protected(s.initTask))
	mux.Handle("POST "+common.EndpointTasks, protected(s.submitTask))
	mux.Handle("POST "+common.EndpointTasksControl, protected(s.controlTask))
	mux.Handle("POST "+common.EndpointTasksFinalize, protected(s.finalizeTask))
	dispatch := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler, pattern := mux.Handler(r)
		if pattern == "" {
			handler = limitRequests(rejected, handler)
		}
		r.Pattern = pattern
		common.LogAttrs(r.Context()).Route = pattern
		handler.ServeHTTP(w, r)
	})
	return common.RequestID(common.Recover(s.logger, common.SoftTimeoutHandler(requestTimeout, dispatch)))
}

func decodeRequest(w http.ResponseWriter, r *http.Request, request any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(request); err != nil {
		return errInvalidRequest
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errInvalidRequest
	}
	return nil
}

func (s *Service) respondError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(r.Context().Err(), context.Canceled) {
		s.logError(r.Context(), "request cancelled", err, common.LogStatus, http.StatusServiceUnavailable)
		common.ErrorJSON(w, http.StatusServiceUnavailable, "")
		return
	}
	status := http.StatusInternalServerError
	message := ""
	switch {
	case errors.Is(err, errInvalidRequest):
		status, message = http.StatusBadRequest, errInvalidRequest.Error()
	case errors.Is(err, errNotAllowed):
		status, message = http.StatusForbidden, errNotAllowed.Error()
	case errors.Is(err, errTagNotAllowed):
		status, message = http.StatusForbidden, errTagNotAllowed.Error()
	case errors.Is(err, errNotFound), errors.Is(err, sql.ErrNoRows):
		status, message = http.StatusNotFound, errNotFound.Error()
	case errors.Is(err, errQueueFull):
		status, message = http.StatusConflict, errQueueFull.Error()
	case errors.Is(err, errConflict), errors.Is(err, errStaleReview),
		errors.Is(err, errHeadNotWritable), errors.Is(err, errPublicationInvalid):
		status, message = http.StatusConflict, errConflict.Error()
	case errors.Is(r.Context().Err(), context.DeadlineExceeded):
		status = http.StatusGatewayTimeout
	case errors.Is(err, errGitHub):
		status, message = http.StatusBadGateway, errGitHub.Error()
	}
	s.logError(r.Context(), "request rejected", err, common.LogStatus, status)
	common.ErrorJSON(w, status, message)
}
