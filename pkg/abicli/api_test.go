package abicli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
)

type retryTransport func(*http.Request) (*http.Response, error)

func (transport retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestServerURL(t *testing.T) {
	t.Setenv("ABI_AGENT_API_KEY", "test-key")
	for _, raw := range []string{"unix:///run/abiline/abiline.sock", "https://abi.example.com", "http://[::1]:8765"} {
		t.Setenv("ABI_SERVER_URL", raw)
		if _, err := newAPI(io.Discard); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
	for _, raw := range []string{
		"unix://host/run/socket", "unix:relative", "unix:///", "unix:///run/socket?key=x",
		"unix:///run/socket#fragment", "unix:///run/%00", "unix:///run/../socket",
		"http://host.docker.internal:8765", "https://user@abi.example.com",
	} {
		t.Setenv("ABI_SERVER_URL", raw)
		if _, err := newAPI(io.Discard); !errors.Is(err, errServerURL) {
			t.Errorf("expected invalid URL for %q, got %v", raw, err)
		}
	}
}

func TestServerRejectionReason(t *testing.T) {
	for _, test := range []struct {
		body string
		want string
	}{
		{`{"error":"pull request branch is protected","details":"private"}`, "pull request branch is protected"},
		{`{"error":"denied\n::warning::private"}`, ""},
		{`{"error":"` + strings.Repeat("private", 1024) + `"}`, ""},
		{`<html>private proxy error</html>`, ""},
	} {
		var log strings.Builder
		client := api{
			baseURL: "http://localhost",
			log:     &log,
			http: &http.Client{
				Transport: retryTransport(func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()
					return &http.Response{
						StatusCode: http.StatusConflict,
						Body:       io.NopCloser(strings.NewReader(test.body)),
					}, nil
				}),
			},
		}
		err := client.queue(t.Context(), []byte("{}"), "task_42")
		if err == nil || !strings.Contains(err.Error(), "HTTP 409 Conflict") || !strings.Contains(err.Error(), test.want) ||
			!strings.Contains(log.String(), test.want) || strings.Contains(log.String()+err.Error(), "private") {
			t.Fatalf("unexpected rejection: %v, log: %s", err, &log)
		}
	}
}

func TestServerRequestRetries(t *testing.T) {
	const limited = http.StatusTooManyRequests
	const full = http.StatusConflict
	tests := []struct {
		name       string
		statuses   []int
		retryAfter string
		minWait    time.Duration
		timeout    time.Duration
		wantStatus int
	}{
		{
			name:     "replays request until accepted",
			statuses: []int{limited, limited, http.StatusAccepted},
		},
		{
			name:       "waits for retry after seconds",
			statuses:   []int{limited, http.StatusAccepted},
			retryAfter: "7",
			minWait:    7 * time.Second,
		},
		{
			name:       "ignores an invalid retry after",
			statuses:   []int{limited, http.StatusAccepted},
			retryAfter: "invalid",
		},
		{
			name:       "stops instead of retrying before a long server delay",
			statuses:   []int{limited},
			retryAfter: "3600",
			wantStatus: limited,
		},
		{
			name:       "stops after five retries",
			statuses:   []int{limited, limited, limited, limited, limited, limited},
			wantStatus: limited,
		},
		{
			name:       "does not retry a full queue",
			statuses:   []int{full},
			wantStatus: full,
		},
		{
			name:       "stops retrying when the queue is full",
			statuses:   []int{limited, full},
			wantStatus: full,
		},
		{
			name:     "cancels the backoff",
			statuses: []int{limited},
			timeout:  500 * time.Millisecond,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ABI_SERVER_URL", "http://127.0.0.1:8765")
			t.Setenv("ABI_AGENT_API_KEY", "test-key")
			synctest.Test(t, func(t *testing.T) {
				a, err := newAPI(io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				ctx := t.Context()
				if tt.timeout != 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tt.timeout)
					defer cancel()
				}
				const body = `{"message":"test"}`
				var calls int
				last := time.Now()
				a.http.Transport = retryTransport(func(req *http.Request) (*http.Response, error) {
					payload, readErr := io.ReadAll(req.Body)
					if closeErr := req.Body.Close(); readErr != nil || closeErr != nil || string(payload) != body {
						t.Errorf("request body = %q, read error = %v, close error = %v", payload, readErr, closeErr)
					}
					if calls >= len(tt.statuses) {
						t.Errorf("unexpected request %d", calls+1)
						return &http.Response{
							StatusCode: http.StatusBadRequest,
							Body:       http.NoBody,
						}, nil
					}
					if calls > 0 {
						minimum := max(time.Second<<(calls-1), tt.minWait)
						if got := time.Since(last); got < minimum || got >= minimum+time.Second {
							t.Errorf("retry %d: waited %s, want [%s, %s)", calls, got, minimum, minimum+time.Second)
						}
					}
					last = time.Now()
					if req.Method != "POST" || req.URL.Path != common.EndpointTasks ||
						req.Header.Get("Authorization") != "Bearer test-key" || req.Header.Get("Content-Type") != "application/json" {
						t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
					}
					status := tt.statuses[calls]
					calls++
					return &http.Response{
						StatusCode: status,
						Header:     http.Header{"Retry-After": {tt.retryAfter}},
						Body:       io.NopCloser(strings.NewReader(`{"task_id":"task_42","execution_id":"exec_42","status":"queued"}`)),
					}, nil
				})

				err = a.queue(ctx, []byte(body), "task_42")
				switch {
				case tt.timeout != 0:
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("error = %v, want deadline exceeded", err)
					}
				case tt.wantStatus != 0:
					var status responseError
					if !errors.As(err, &status) || status.status != tt.wantStatus {
						t.Errorf("error = %v, want HTTP %d", err, tt.wantStatus)
					}
				default:
					if err != nil {
						t.Errorf("submission error = %v", err)
					}
				}
				if calls != len(tt.statuses) {
					t.Errorf("requests = %d, want %d", calls, len(tt.statuses))
				}
			})
		})
	}
}

func TestConcurrentRetriesAfterHTTPDate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const clients = 6
		start := time.Now()
		resume := start.Add(5 * time.Second).UTC()
		client := api{
			baseURL: "http://localhost",
			log:     io.Discard,
			http: &http.Client{
				Transport: retryTransport(func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()
					if time.Now().Equal(start) {
						return &http.Response{
							StatusCode: http.StatusTooManyRequests,
							Header:     http.Header{"Retry-After": {resume.Format(http.TimeFormat)}},
							Body:       http.NoBody,
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusNoContent,
						Body:       http.NoBody,
					}, nil
				}),
			},
		}
		retries := make(chan time.Time, clients)
		for range clients {
			go func() {
				if _, err := client.post(t.Context(), common.EndpointTasksControl, nil, http.StatusNoContent); err != nil {
					t.Error(err)
				}
				retries <- time.Now()
			}()
		}
		times := make(map[time.Time]bool)
		for range clients {
			at := <-retries
			if at.Before(resume) || !at.Before(resume.Add(time.Second)) {
				t.Errorf("retried at %v, want within one second after %v", at, resume)
			}
			times[at] = true
		}
		if len(times) == 1 {
			t.Error("all clients retried at the same instant")
		}
	})
}
