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
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"golang.org/x/time/rate"
)

const requestTimeout = 15 * time.Second

var (
	errInvalidRequest = errors.New("invalid request")
	errAutomatedEvent = errors.New("automated event")
	errNotAllowed     = errors.New("trigger author is not allowed")
	errNotFound       = errors.New("target or event not found")
	errConflict       = errors.New("task state conflicts with the request")
	errQueueFull      = errors.New("task queue is full")
	errGitHub         = errors.New("GitHub validation unavailable")
	admissionHash     = maphash.MakeSeed()
)

type Controller struct {
	services  []*Service
	queueMu   sync.Mutex
	workReady chan struct{}
}

func NewController(services ...*Service) *Controller {
	c := &Controller{
		services:  services,
		workReady: make(chan struct{}, 1),
	}
	for _, s := range services {
		s.controller = c
	}
	return c
}

type Service struct {
	cfg    *Config
	store  *db.Store
	cipher *db.Cipher
	provider
	logger            *slog.Logger
	maintenance       []maintenanceJob
	remoteURL         func(string) string
	controller        *Controller
	bootID            string
	systemdInvocation string
	admissionLocks    [64]sync.Mutex
	feedbackLocks     [64]sync.Mutex
	runsMu            sync.Mutex
	runs              map[string]*activeRun
	tokensMu          sync.Mutex
	protectedTokens   map[string]int64
}

// A closure lookup and the final check before reserving the same target must not overlap.
func (s *Service) admissionLock(t common.Target) *sync.Mutex {
	return &s.admissionLocks[maphash.Comparable(admissionHash, t)%uint64(len(s.admissionLocks))]
}

func NewService(cfg *Config, store *db.Store, logger *slog.Logger) (*Service, error) {
	if cfg.GitLab != nil {
		unbound, err := store.HasUnboundGitLabTasks(context.Background())
		if err != nil {
			return nil, err
		}
		if unbound {
			return nil, errGitLabUnbound
		}
		host, err := newGitLabHost(cfg, store)
		if err != nil {
			return nil, err
		}
		return newService(cfg, store, host, logger)
	}
	host, err := newGitHubHost(cfg, logger)
	if err != nil {
		return nil, err
	}
	return newService(cfg, store, host, logger)
}

func newService(cfg *Config, store *db.Store, host provider, logger *slog.Logger) (*Service, error) {
	cipher, err := db.NewCipher(cfg.EncryptionKey)
	if err != nil {
		return nil, err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, err
	}
	service := &Service{
		cfg:               cfg,
		store:             store,
		cipher:            cipher,
		provider:          host,
		logger:            logger,
		remoteURL:         func(repo string) string { return cfg.gitBase() + "/" + repo + ".git" },
		runs:              make(map[string]*activeRun),
		bootID:            strings.TrimSpace(string(boot)),
		systemdInvocation: currentSystemdInvocation(),
	}
	if provider, ok := host.(rotatingTokenProvider); ok {
		if err := service.restoreProtectedTokens(context.Background()); err != nil {
			return nil, err
		}
		provider.setTokenProtector(service.protectToken)
	}
	NewController(service)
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

func (c *Controller) Handler() http.Handler {
	return c.handler(rate.Every(time.Second))
}

func (s *Service) Handler() http.Handler {
	return s.controller.Handler()
}

func (s *Service) limitRequests(limiter, warnings *rate.Limiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !limiter.Allow() {
			const reason = "server request rate limit exceeded"
			w.Header().Set("Retry-After", "1")
			if warnings == nil || warnings.Allow() {
				common.RejectRequest(s.logger, w, r, http.StatusTooManyRequests, reason)
			} else {
				common.WriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": reason})
			}
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (c *Controller) handler(limit rate.Limit) http.Handler {
	s := c.services[0]
	authenticated := rate.NewLimiter(limit, 5)
	rejected := rate.NewLimiter(limit, 5)
	rejectedWarnings := rate.NewLimiter(rate.Every(time.Second), 1)
	denied := s.limitRequests(rejected, rejectedWarnings, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		common.RejectRequest(s.logger, w, r, http.StatusUnauthorized, "missing or invalid API key")
	}))
	protected := func(handler http.HandlerFunc) http.Handler {
		logged := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			s.logger.DebugContext(r.Context(), "handling authenticated request")
			handler(w, r)
			s.logger.DebugContext(r.Context(), "request handled", "duration_ms", time.Since(start).Milliseconds())
		})
		return common.BearerAuth(s.cfg.APIKey, s.limitRequests(authenticated, nil, logged), denied)
	}
	mux := http.NewServeMux()
	mux.Handle("POST "+common.EndpointTasksRun, protected(c.runIssue))
	for _, service := range c.services {
		if host, ok := service.provider.(*gitLabHost); ok {
			mux.Handle("POST "+common.EndpointEvents, protected(service.gitLabEvent(host)))
		} else {
			mux.Handle("POST "+common.EndpointTasksInit, protected(service.initTask))
			mux.Handle("POST "+common.EndpointTasks, protected(service.submitTask))
			mux.Handle("POST "+common.EndpointTasksControl, protected(service.controlTask))
			mux.Handle("POST "+common.EndpointTasksFinalize, protected(service.finalizeTask))
		}
	}
	unknown := s.limitRequests(rejected, rejectedWarnings, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probe := *r
		probe.Method = http.MethodPost
		if _, pattern := mux.Handler(&probe); pattern != "" {
			w.Header().Set("Allow", http.MethodPost)
			common.RejectRequest(s.logger, w, r, http.StatusMethodNotAllowed, "this endpoint requires POST")
			return
		}
		common.RejectRequest(s.logger, w, r, http.StatusNotFound, "unknown server endpoint")
	}))
	dispatch := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler, pattern := mux.Handler(r)
		if pattern == "" {
			handler = unknown
		}
		r.Pattern = pattern
		common.LogAttrs(r.Context()).Route = pattern
		handler.ServeHTTP(w, r)
	})
	return common.RequestID(common.Recover(s.logger, common.SoftTimeoutHandler(s.logger, requestTimeout, dispatch)))
}

// Only server-defined reasons may cross the API boundary, never raw GitHub, database or decoder errors.
type rejection struct {
	kind   error
	reason string
}

func (e rejection) Error() string { return e.reason }

func (e rejection) Unwrap() error { return e.kind }

func reject(kind error, reason string) error {
	return rejection{
		kind:   kind,
		reason: reason,
	}
}

func decodeRequest(w http.ResponseWriter, r *http.Request, request any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(request); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return reject(errInvalidRequest, "request exceeds 256 KiB")
		}
		if errors.Is(err, errInvalidRequest) {
			return err
		}
		return reject(errInvalidRequest, "invalid JSON request body or unsupported field")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return reject(errInvalidRequest, "expected a single JSON request body")
	}
	return nil
}

func (s *Service) respondError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errAutomatedEvent) {
		s.logger.DebugContext(r.Context(), "ignoring automated event")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	status, message := requestError(r.Context(), err)
	if status == http.StatusInternalServerError && !errors.Is(err, errTagUnavailable) {
		s.logError(r.Context(), "request failed", err, common.LogStatus, status)
	}
	common.RejectRequest(s.logger, w, r, status, message)
}

func requestError(ctx context.Context, err error) (int, string) {
	status := http.StatusInternalServerError
	message := "internal server error"
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		status, message = http.StatusServiceUnavailable, "request cancelled"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		status, message = http.StatusGatewayTimeout, "server request timed out"
	case errors.Is(err, errInvalidRequest):
		status, message = http.StatusBadRequest, errInvalidRequest.Error()
	case errors.Is(err, errNotAllowed):
		status, message = http.StatusForbidden, errNotAllowed.Error()
	case errors.Is(err, errTagNotAllowed):
		status, message = http.StatusForbidden, errTagNotAllowed.Error()
	case errors.Is(err, errTagUnavailable):
		message = errTagUnavailable.Error()
	case errors.Is(err, errNotFound), errors.Is(err, sql.ErrNoRows):
		status, message = http.StatusNotFound, errNotFound.Error()
	case errors.Is(err, errQueueFull):
		status, message = http.StatusConflict, errQueueFull.Error()
	case errors.Is(err, errStaleReview):
		status, message = http.StatusConflict, errStaleReview.Error()
	case errors.Is(err, errConflict), errors.Is(err, errHeadNotWritable), errors.Is(err, errPublicationInvalid):
		status, message = http.StatusConflict, errConflict.Error()
	case errors.Is(err, errGitHub):
		status, message = http.StatusBadGateway, errGitHub.Error()
	case errors.Is(err, errGitLab):
		status, message = http.StatusBadGateway, errGitLab.Error()
	}
	if reason, ok := errors.AsType[rejection](err); ok && ctx.Err() == nil {
		message = reason.Error()
	}
	return status, message
}
