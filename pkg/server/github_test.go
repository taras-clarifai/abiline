package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
)

type githubTestTransport func(*http.Request) (*http.Response, error)

func (transport githubTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func githubRetryFixture(t *testing.T, cfg *Config, transport githubTestTransport) *githubHost {
	t.Helper()
	host, err := newGitHubHost(cfg, slog.New(slog.DiscardHandler), github.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	return host
}

func TestGitHubAutoMergeStatus(t *testing.T) {
	for _, tt := range []struct {
		name, nodeID, base, head, status string
		active, invalid                  bool
	}{
		{"inactive", "pr12", "main", "head", `"isInMergeQueue":false`, false, false},
		{"queued", "pr12", "main", "head", `"isInMergeQueue":true`, true, false},
		{"enabled", "pr12", "main", "head", `"isInMergeQueue":false,"autoMergeRequest":{}`, true, false},
		{"missing node ID", "", "main", "head", `"isInMergeQueue":false`, false, true},
		{"missing status", "pr12", "main", "head", `"autoMergeRequest":null`, false, true},
		{"changed base", "pr12", "release", "head", `"isInMergeQueue":false`, false, true},
		{"changed head", "pr12", "main", "other", `"isInMergeQueue":true`, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			host := githubRetryFixture(t, &Config{}, func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				rec := httptest.NewRecorder()
				fmt.Fprintf(rec, `{"data":{"node":{"id":"pr12","baseRefName":%q,"headRefName":"topic","headRefOid":%q,%s}}}`,
					tt.base, tt.head, tt.status)
				res := rec.Result()
				res.Request = req
				return res, nil
			})
			active, err := host.autoMergeActive(t.Context(), &pullRequest{
				nodeID: tt.nodeID,
				base:   "main",
				branch: "topic",
				sha:    "head",
			})
			if (err != nil) != tt.invalid || active != tt.active {
				t.Fatalf("auto-merge active: %v, error: %v", active, err)
			}
		})
	}
}

func TestGitHubAutoMergeRateLimitClassification(t *testing.T) {
	for _, tt := range []struct {
		name      string
		respond   func(rec *httptest.ResponseRecorder)
		wantRetry bool
	}{
		{
			name: "primary rate limit 403",
			respond: func(rec *httptest.ResponseRecorder) {
				rec.Header().Set(github.HeaderRateRemaining, "0")
				rec.Header().Set(github.HeaderRateReset, fmt.Sprint(time.Now().Add(-time.Minute).Unix()))
				rec.WriteHeader(http.StatusForbidden)
				fmt.Fprint(rec, `{"message":"API rate limit exceeded"}`)
			},
			wantRetry: true,
		},
		{
			name: "secondary rate limit 403",
			respond: func(rec *httptest.ResponseRecorder) {
				rec.WriteHeader(http.StatusForbidden)
				fmt.Fprint(rec, `{"message":"secondary rate limit","documentation_url":"https://docs.github.com/rest/overview/rate-limits-for-the-rest-api#about-secondary-rate-limits"}`)
			},
			wantRetry: true,
		},
		{
			name: "too many requests 429",
			respond: func(rec *httptest.ResponseRecorder) {
				rec.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(rec, `{"message":"rate limited"}`)
			},
			wantRetry: true,
		},
		{
			name: "permission forbidden 403",
			respond: func(rec *httptest.ResponseRecorder) {
				rec.WriteHeader(http.StatusForbidden)
				fmt.Fprint(rec, `{"message":"resource not accessible","documentation_url":"https://docs.github.com/rest"}`)
			},
			wantRetry: false,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var posts atomic.Int32
			host := githubRetryFixture(t, &Config{}, func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/repos/owner/backend":
					fmt.Fprint(rec, `{"full_name":"owner/backend","default_branch":"main","permissions":{"push":true},"allow_squash_merge":true}`)
				case req.Method == http.MethodPost && req.URL.Path == "/graphql":
					defer req.Body.Close()
					posts.Add(1)
					tt.respond(rec)
				default:
					t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
					rec.WriteHeader(http.StatusNotFound)
				}
				res := rec.Result()
				res.Request = req
				return res, nil
			})
			pull := &pullRequest{
				nodeID:   "pr12",
				base:     "main",
				branch:   "topic",
				sha:      "head",
				baseRepo: "owner/backend",
			}
			_, err := host.enableAutoMerge(t.Context(), pull, func() error { return nil })
			if errors.Is(err, errAutoMergeRetry) != tt.wantRetry {
				t.Fatalf("got %v (%T), want retry=%t", err, err, tt.wantRetry)
			}
			if posts.Load() != 1 {
				t.Fatalf("expected exactly 1 GraphQL POST, got %d", posts.Load())
			}
		})
	}
}

func TestGitHubPullRetryClassification(t *testing.T) {
	for _, tt := range []struct {
		status            int
		rateLimited, want bool
		requests          int
	}{
		{401, false, false, 1},
		{404, false, false, 1},
		{403, false, false, 1},
		{403, true, true, 1},
		{408, false, true, 6},
		{409, false, true, 6},
		{422, false, false, 1},
		{429, false, true, 6},
		{500, false, true, 6},
		{503, false, true, 6},
		{599, false, true, 6},
		{600, false, false, 1},
	} {
		var requests int
		host := githubRetryFixture(t, &Config{}, func(req *http.Request) (*http.Response, error) {
			requests++
			rec := httptest.NewRecorder()
			if tt.rateLimited {
				rec.Header().Set("X-RateLimit-Remaining", "0")
			}
			rec.WriteHeader(tt.status)
			fmt.Fprint(rec, `{"message":"unavailable"}`)
			res := rec.Result()
			res.Request = req
			return res, nil
		})
		synctest.Test(t, func(t *testing.T) {
			_, err := host.getPull(t.Context(), "owner/backend", 12)
			if err == nil || host.retryable(err) != tt.want || requests != tt.requests {
				t.Errorf("HTTP %d (rate limited %t): got %d requests, error %v; want %d requests, retryable=%t",
					tt.status, tt.rateLimited, requests, err, tt.requests, tt.want)
			}
		})
	}
}

func TestGitHubReactionRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		waits := []time.Duration{0, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second}
		last := time.Now()
		calls := 0
		host := githubRetryFixture(t, &Config{GitToken: "test-key"}, func(req *http.Request) (*http.Response, error) {
			defer req.Body.Close()
			var body struct{ Content string }
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Content != "eyes" ||
				req.Method != http.MethodPost || req.Header.Get("Authorization") != "Bearer test-key" {
				t.Fatalf("unexpected reaction on attempt %d: %+v, %v", calls+1, body, err)
			}
			if got := time.Since(last); got != waits[calls] {
				t.Fatalf("attempt %d waited %s, want %s", calls+1, got, waits[calls])
			}
			last = time.Now()
			calls++
			rec := httptest.NewRecorder()
			if calls < len(waits) {
				rec.WriteHeader(http.StatusBadGateway)
			}
			fmt.Fprint(rec, `{}`)
			return rec.Result(), nil
		})
		target := common.Target{
			Repository: "owner/backend",
			Number:     12,
		}
		err := host.react(t.Context(), target, common.TriggerEvent{Type: common.EventIssueOpened}, "")
		if err != nil || calls != len(waits) {
			t.Fatalf("reaction after %d requests: %v", calls, err)
		}
	})
}

func TestGitHubRetryCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		time.AfterFunc(100*time.Millisecond, cancel)
		host := githubRetryFixture(t, &Config{}, func(req *http.Request) (*http.Response, error) {
			defer req.Body.Close()
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusServiceUnavailable)
			return rec.Result(), nil
		})
		err := host.editFeedback(ctx, common.Target{Repository: "owner/backend"}, 1, "reply")
		if !errors.Is(err, context.Canceled) || time.Since(start) != 100*time.Millisecond {
			t.Fatalf("cancelled retry returned %v after %s", err, time.Since(start))
		}
	})
}

func TestGitHubRetryRespectsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		host := githubRetryFixture(t, &Config{}, func(req *http.Request) (*http.Response, error) {
			calls++
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusServiceUnavailable)
			return rec.Result(), nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := host.issue(ctx, "owner/backend", 12)
		if err == nil || err.Error() != "get issue: GitHub returned HTTP 503" || calls != 1 || time.Since(start) != 0 {
			t.Fatalf("got %v after %d requests in %s", err, calls, time.Since(start))
		}
	})
}

func TestGitHubCommentCreateRequiresReconciliation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, status := range []int{408, 409, 429, 503} {
			calls := 0
			host := githubRetryFixture(t, &Config{}, func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				calls++
				rec := httptest.NewRecorder()
				rec.WriteHeader(status)
				return rec.Result(), nil
			})
			_, err := host.postComment(t.Context(), common.Target{Repository: "owner/backend"}, "reply")
			if err == nil || !host.retryable(err) || calls != 1 {
				t.Errorf("HTTP %d: got %d POSTs and error %v, want one POST and a retryable error", status, calls, err)
			}
		}
	})
}

func TestGitHubRetryLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		calls := 0
		host := githubRetryFixture(t, &Config{}, func(req *http.Request) (*http.Response, error) {
			calls++
			rec := httptest.NewRecorder()
			switch calls {
			case 1:
				rec.Header().Set("Retry-After", "2")
				rec.WriteHeader(http.StatusTooManyRequests)
			case 2:
				rec.Header().Set(github.HeaderRateRemaining, "0")
				rec.Header().Set(github.HeaderRateReset, fmt.Sprint(start.Add(time.Minute).Unix()))
				rec.WriteHeader(http.StatusTooManyRequests)
			default:
				t.Fatal("retried before GitHub's rate limit reset")
			}
			res := rec.Result()
			res.Request = req
			return res, nil
		})
		_, err := host.issue(t.Context(), "owner/backend", 12)
		if err == nil || err.Error() != "get issue: GitHub returned HTTP 429" || calls != 2 || time.Since(start) != 2*time.Second {
			t.Fatalf("got %v after %d requests in %s", err, calls, time.Since(start))
		}
	})
}

func TestGitHubSecondaryRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		calls := 0
		host := githubRetryFixture(t, &Config{}, func(req *http.Request) (*http.Response, error) {
			calls++
			rec := httptest.NewRecorder()
			rec.Header().Set(github.HeaderRateRemaining, "10")
			rec.Header().Set(github.HeaderRateReset, fmt.Sprint(start.Add(time.Minute).Unix()))
			rec.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(rec, `{"documentation_url":"https://docs.github.com/rest#about-secondary-rate-limits"}`)
			res := rec.Result()
			res.Request = req
			return res, nil
		})
		_, err := host.issue(t.Context(), "owner/backend", 12)
		if err == nil || calls != 1 || time.Since(start) != 0 {
			t.Fatalf("secondary rate limit: %d requests in %s, error %v", calls, time.Since(start), err)
		}
	})
}

func TestGitHubConcurrentRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var calls atomic.Int32
		host := githubRetryFixture(t, &Config{}, func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			switch {
			case req.Method == http.MethodPost:
				defer req.Body.Close()
				fmt.Fprint(rec, `{}`)
			case calls.Add(1) == 1:
				rec.Header().Set("Retry-After", "2")
				rec.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(rec, `{"documentation_url":"https://docs.github.com/rest#about-secondary-rate-limits"}`)
			default:
				if time.Since(start) < 2*time.Second {
					t.Error("concurrent request bypassed GitHub's cooldown")
				}
				fmt.Fprint(rec, `{"number":12,"state":"closed"}`)
			}
			res := rec.Result()
			res.Request = req
			return res, nil
		})
		done := make(chan error, 1)
		go func() {
			_, err := host.issue(t.Context(), "owner/backend", 12)
			done <- err
		}()
		synctest.Wait()
		target := common.Target{
			Repository: "owner/backend",
			Number:     12,
		}
		if err := host.react(t.Context(), target, common.TriggerEvent{Type: common.EventIssueOpened}, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := host.issue(t.Context(), "owner/backend", 12); err == nil || !host.retryable(err) {
			t.Errorf("expected a retryable error during cooldown, got %v", err)
		}
		if err := <-done; err != nil || calls.Load() != 2 || time.Since(start) != 2*time.Second {
			t.Fatalf("rate-limited request: %v, %d calls in %s", err, calls.Load(), time.Since(start))
		}
	})
}

func TestGitHubRetryDuringPrimaryRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		host := githubRetryFixture(t, &Config{}, func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			if calls.Add(1) == 1 {
				rec.WriteHeader(http.StatusBadGateway)
			} else {
				rec.Header().Set(github.HeaderRateRemaining, "0")
				rec.Header().Set(github.HeaderRateReset, fmt.Sprint(time.Now().Add(time.Minute).Unix()))
				rec.WriteHeader(http.StatusForbidden)
			}
			res := rec.Result()
			res.Request = req
			return res, nil
		})
		done := make(chan error, 1)
		go func() {
			_, err := host.issue(t.Context(), "owner/backend", 12)
			done <- err
		}()
		synctest.Wait()
		if _, err := host.issue(t.Context(), "owner/backend", 13); err == nil || !host.retryable(err) {
			t.Fatalf("expected a primary rate limit, got %v", err)
		}
		if err := <-done; err == nil || !host.retryable(err) || calls.Load() != 2 {
			t.Fatalf("retry bypassed primary rate limit: %d requests, error %v", calls.Load(), err)
		}
	})
}

func TestInvalidGitHubResponse(t *testing.T) {
	transport := githubTestTransport(func(*http.Request) (*http.Response, error) {
		response := httptest.NewRecorder()
		fmt.Fprint(response, `{"private":`)
		return response.Result(), nil
	})
	client, err := github.NewClient(github.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	service := &githubHost{
		github: client,
		logger: slog.New(slog.DiscardHandler),
	}
	_, err = service.getPull(t.Context(), "owner/backend", 12)
	if !errors.Is(err, errGitHub) || err.Error() != "get pull request: GitHub returned an invalid response" {
		t.Fatalf("unexpected validation failure: %v", err)
	}
}

func TestVerifyWritableHeadBoundsGitHubBranchRequest(t *testing.T) {
	transport := githubTestTransport(func(r *http.Request) (*http.Response, error) {
		response := httptest.NewRecorder()
		switch r.URL.Path {
		case "/repos/owner/backend":
			fmt.Fprint(response, `{"full_name":"owner/backend","permissions":{"push":true},"default_branch":"main"}`)
		case "/repos/owner/backend/branches/topic":
			deadline, ok := r.Context().Deadline()
			if !ok || time.Until(deadline) > requestTimeout {
				t.Error("branch request did not have a bounded deadline")
			}
			return nil, context.DeadlineExceeded
		default:
			t.Errorf("unexpected GitHub request: %s", r.URL.Path)
			response.WriteHeader(http.StatusNotFound)
		}
		return response.Result(), nil
	})
	client, err := github.NewClient(github.WithTimeout(requestTimeout), github.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	service := &githubHost{
		github: client,
		logger: slog.New(slog.DiscardHandler),
	}
	if err := service.verifyWritableHead(t.Context(), "owner/backend", "topic", "fixture"); !errors.Is(err, errGitHub) {
		t.Fatalf("branch timeout returned %v", err)
	}
}

func TestApplyLabelEscapesLabelNames(t *testing.T) {
	var lookedUp, removed atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/backend/issues/1/labels":
			fmt.Fprint(w, `[{"name":"build#1: assigned"},{"name":"build"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/owner/backend/labels/build#1: finished":
			lookedUp.Store(true)
			fmt.Fprint(w, `{}`)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/owner/backend/issues/1/labels":
			fmt.Fprint(w, `[]`)
		case r.Method == http.MethodDelete && r.URL.Path == "/repos/owner/backend/issues/1/labels/build#1: assigned":
			removed.Store(true)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected label request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	base := api.URL + "/"
	client, err := github.NewClient(github.WithHTTPClient(api.Client()), github.WithURLs(&base, nil))
	if err != nil {
		t.Fatal(err)
	}
	service := &githubHost{
		cfg:    &Config{Agent: AgentConfig{Name: "build#1"}},
		github: client,
	}
	if err := service.applyLabel(t.Context(), common.Target{
		Repository: "owner/backend",
		Number:     1,
	}, "build#1: finished"); err != nil {
		t.Fatal(err)
	}
	if !lookedUp.Load() || !removed.Load() {
		t.Fatal("managed labels were not reconciled")
	}
}
