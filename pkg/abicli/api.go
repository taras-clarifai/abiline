package abicli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jpillora/backoff"
	"gitlab.com/intmaker/abiline/pkg/common"
)

var (
	errServerURL = errors.New("ABI_SERVER_URL must be an HTTPS URL, loopback HTTP URL or unix:///absolute/socket/path")
	errAPIKey    = errors.New("ABI_AGENT_API_KEY is missing or invalid")
	errTransport = errors.New("server response unavailable")
)

type api struct {
	baseURL string
	key     string
	http    *http.Client
	log     io.Writer
}

func newAPI(log io.Writer) (*api, error) {
	rawURL := os.Getenv("ABI_SERVER_URL")
	if rawURL == "" {
		rawURL = "http://127.0.0.1:8765"
	}
	baseURL, err := url.Parse(rawURL)
	if err != nil || !validServerURL(baseURL) {
		return nil, errServerURL
	}
	key := os.Getenv("ABI_AGENT_API_KEY")
	if strings.TrimSpace(key) == "" || strings.ContainsAny(key, "\r\n") {
		return nil, errAPIKey
	}
	client := &api{
		baseURL: strings.TrimRight(baseURL.String(), "/"),
		key:     key,
		http: &http.Client{
			Timeout: 20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		log: log,
	}
	if baseURL.Scheme == "unix" {
		client.baseURL = "http://localhost"
		client.http.Transport = &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", baseURL.Path)
			},
		}
	}
	return client, nil
}

func validServerURL(u *url.URL) bool {
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	if u.Scheme == "unix" {
		return u.Host == "" && !u.OmitHost && common.ValidateUnixSocketPath(u.Path)
	}
	host := u.Hostname()
	if host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	return u.Scheme == "http" && (strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback())
}

func (a *api) postJSON(ctx context.Context, path string, request any, accepted ...int) error {
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	_, err = a.post(ctx, path, body, accepted...)
	return err
}

func (a *api) finalize(ctx context.Context, t common.Target, reason string) error {
	fmt.Fprintf(a.log, "Finalizing %s %s#%d (%s)\n", t.Type, t.Repository, t.Number, reason)
	return a.postJSON(ctx, common.EndpointTasksFinalize, common.FinalizeRequest{
		Target: t,
		Reason: reason,
	}, http.StatusAccepted, http.StatusNoContent)
}

type responseError struct {
	path       string
	status     int
	reason     string
	retryAfter string
}

func (e responseError) Error() string {
	message := fmt.Sprintf("POST %s: HTTP %d %s", e.path, e.status, http.StatusText(e.status))
	if e.reason != "" {
		message += ": " + e.reason
	}
	return message
}

func retryAfter(value string) time.Duration {
	seconds, err := strconv.ParseUint(value, 10, 32)
	if err == nil || errors.Is(err, strconv.ErrRange) {
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return time.Until(date)
	}
	return 0
}

func (a *api) post(ctx context.Context, path string, body []byte, accepted ...int) ([]byte, error) {
	const maxRetries = 5
	delays := backoff.Backoff{
		Min: time.Second,
		Max: 16 * time.Second,
	}
	for attempt := 0; ; attempt++ {
		reply, err := a.postOnce(ctx, path, body, accepted)
		status, ok := err.(responseError)
		if !ok || status.status != http.StatusTooManyRequests || attempt == maxRetries {
			return reply, err
		}
		delay := max(delays.Duration(), retryAfter(status.retryAfter))
		if delay > time.Minute {
			return reply, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("POST %s: %w", path, ctx.Err())
		case <-time.After(delay + rand.N(time.Second)):
		}
	}
}

func (a *api) postOnce(ctx context.Context, path string, body []byte, accepted []int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, errServerURL
	}
	req.Header.Set("Authorization", "Bearer "+a.key)
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	reply, err := a.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("POST %s: %w", path, ctx.Err())
		}
		if op, ok := errors.AsType[*net.OpError](err); ok && op.Net == "unix" {
			return nil, fmt.Errorf("POST %s: %w: unix socket: %v", path, errTransport, op.Err)
		}
		return nil, fmt.Errorf("POST %s: %w", path, errTransport)
	}
	defer reply.Body.Close()
	const responseLimit = 4 << 10
	response, err := io.ReadAll(io.LimitReader(reply.Body, responseLimit+1))
	fmt.Fprintf(a.log, "POST %s -> %d %s (%s, request_id=%q)\n", path, reply.StatusCode,
		http.StatusText(reply.StatusCode), time.Since(start).Round(time.Millisecond), reply.Header.Get("X-Request-ID"))
	complete := err == nil && len(response) <= responseLimit
	if slices.Contains(accepted, reply.StatusCode) {
		if !complete {
			return nil, fmt.Errorf("POST %s: %w", path, errTransport)
		}
		if reply.StatusCode == http.StatusNoContent {
			return nil, nil
		}
		return response, nil
	}

	var reason string
	if complete {
		reason = rejectionReason(response)
	}
	if reason != "" {
		fmt.Fprintf(a.log, "Server rejected request: %s\n", reason)
	}
	return nil, responseError{
		path:       path,
		status:     reply.StatusCode,
		reason:     reason,
		retryAfter: reply.Header.Get("Retry-After"),
	}
}

func rejectionReason(body []byte) string {
	var failure struct {
		Reason string `json:"error"`
	}
	if json.Unmarshal(body, &failure) != nil {
		return ""
	}
	for _, r := range failure.Reason {
		if r < ' ' || r > '~' {
			return ""
		}
	}
	return failure.Reason
}
