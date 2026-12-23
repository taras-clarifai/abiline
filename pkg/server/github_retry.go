package server

import (
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/jpillora/backoff"
	"gitlab.com/intmaker/abiline/pkg/common"
)

type githubRetryTransport struct {
	base   http.RoundTripper
	logger *slog.Logger

	mu       sync.Mutex
	cooldown time.Time
}

type githubReplayablePost struct{}

func retryableGitHubStatus(status int) bool {
	return status == http.StatusConflict || retryableStatus(status)
}

func canReplayGitHubRequest(req *http.Request) bool {
	// Only the caller can reconcile comments and reauthorize draft creation.
	if req.Method == http.MethodPost && req.Context().Value(githubReplayablePost{}) == nil {
		return false
	}
	return req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
}

func (t *githubRetryTransport) cooldownResponse(req *http.Request) *http.Response {
	t.mu.Lock()
	limited := time.Now().Before(t.cooldown)
	t.mu.Unlock()
	if !limited {
		return nil
	}
	if req.Body != nil {
		req.Body.Close()
	}
	// Mark the local response as cached so it cannot overwrite the SDK's rate-limit state.
	return &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Status:     "429 Too Many Requests",
		Request:    req,
		Header:     http.Header{"X-From-Cache": {"1"}},
		Body:       http.NoBody,
	}
}

func githubRetryAfter(res *http.Response) (time.Duration, bool) {
	delay := common.RetryAfter(res.Header.Get("Retry-After"))
	exhausted := res.Header.Get(github.HeaderRateRemaining) == "0"
	if !exhausted && res.StatusCode != http.StatusTooManyRequests {
		return delay, false
	}
	// Secondary limits can report a reset time even with primary quota left.
	if exhausted || delay <= 0 {
		if reset, err := strconv.ParseInt(res.Header.Get(github.HeaderRateReset), 10, 64); err == nil {
			delay = max(delay, time.Until(time.Unix(reset, 0)))
		}
	}
	return delay, true
}

func (t *githubRetryTransport) recordRetryAfter(res *http.Response) time.Duration {
	delay, limited := githubRetryAfter(res)
	// The SDK only sees the final response. Share intermediate limits with concurrent requests.
	if limited && delay > 0 {
		until := time.Now().Add(delay)
		t.mu.Lock()
		if until.After(t.cooldown) {
			t.cooldown = until
		}
		t.mu.Unlock()
	}
	return delay
}

func (t *githubRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	const maxRetries = 5
	delays := backoff.Backoff{
		Min: 500 * time.Millisecond,
		Max: 4 * time.Second,
	}
	ctx := req.Context()
	for attempt := 0; ; attempt++ {
		if res := t.cooldownResponse(req); res != nil {
			return res, nil
		}
		res, err := t.base.RoundTrip(req)
		if err != nil {
			return res, err
		}
		retryAfter := t.recordRetryAfter(res)
		if attempt == maxRetries || !retryableGitHubStatus(res.StatusCode) || !canReplayGitHubRequest(req) {
			return res, nil
		}
		delay := max(delays.Duration(), retryAfter)
		if deadline, ok := ctx.Deadline(); delay > delays.Max || ok && time.Until(deadline) <= delay {
			return res, nil
		}
		if res.Body != nil {
			io.Copy(io.Discard, io.LimitReader(res.Body, 4<<10))
			res.Body.Close()
		}
		t.logger.DebugContext(ctx, "retrying GitHub request", "github_status", res.StatusCode,
			"github_request_id", res.Header.Get("X-GitHub-Request-Id"), "retry", attempt+1, "delay", delay)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		if req.GetBody != nil {
			req = req.Clone(ctx)
			req.Body, err = req.GetBody()
			if err != nil {
				return nil, err
			}
		}
	}
}
