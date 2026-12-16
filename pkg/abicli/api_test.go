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

func TestServerRequestRetries(t *testing.T) {
	const limited = http.StatusTooManyRequests
	const unavailable = http.StatusServiceUnavailable
	tests := []struct {
		name       string
		statuses   []int
		timeout    time.Duration
		wantStatus int
	}{
		{
			name:     "replays request until accepted",
			statuses: []int{limited, limited, http.StatusAccepted},
		},
		{
			name:       "stops after five retries",
			statuses:   []int{limited, limited, limited, limited, limited, limited},
			wantStatus: limited,
		},
		{
			name:       "does not retry a full queue",
			statuses:   []int{unavailable},
			wantStatus: unavailable,
		},
		{
			name:       "stops retrying when the queue is full",
			statuses:   []int{limited, unavailable},
			wantStatus: unavailable,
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
					if calls >= len(tt.statuses) {
						t.Fatalf("unexpected request %d", calls+1)
					}
					if calls > 0 {
						want := time.Second << (calls - 1)
						if got := time.Since(last); got != want {
							t.Errorf("retry %d: waited %s, want %s", calls, got, want)
						}
					}
					last = time.Now()
					if req.Method != "POST" || req.URL.Path != common.EndpointTasks ||
						req.Header.Get("Authorization") != "Bearer test-key" || req.Header.Get("Content-Type") != "application/json" {
						t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
					}
					payload, readErr := io.ReadAll(req.Body)
					if closeErr := req.Body.Close(); readErr != nil || closeErr != nil || string(payload) != body {
						t.Errorf("request body = %q, read error = %v, close error = %v", payload, readErr, closeErr)
					}
					status := tt.statuses[calls]
					calls++
					return &http.Response{
						StatusCode: status,
						Body:       io.NopCloser(strings.NewReader("reply")),
					}, nil
				})

				reply, err := a.post(ctx, common.EndpointTasks, []byte(body), http.StatusAccepted)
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
					if err != nil || string(reply) != "reply" {
						t.Errorf("response = %q, error = %v", reply, err)
					}
				}
				if calls != len(tt.statuses) {
					t.Errorf("requests = %d, want %d", calls, len(tt.statuses))
				}
			})
		})
	}
}
