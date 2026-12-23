//go:build integration

package runner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIntegrationGitTokenRefresh(t *testing.T) {
	head := strings.Repeat("a", 40)
	var requests atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repo.git/info/refs" {
			http.NotFound(w, r)
			return
		}
		user, token, ok := r.BasicAuth()
		if !ok || user != "x-access-token" || token != fmt.Sprint("installation-", requests.Add(1)) {
			t.Error("Git did not use the current installation token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprintf(w, "%s\trefs/heads/topic\n", head)
	}))
	defer remote.Close()

	var calls int
	w := Workspace{
		Remote:  remote.URL + "/repo.git",
		GitBase: remote.URL,
		Branch:  "topic",
		TokenSource: func(ctx context.Context) (string, error) {
			calls++
			if calls > 2 {
				return "", context.DeadlineExceeded
			}
			return fmt.Sprint("installation-", calls), nil
		},
	}
	for range 2 {
		if got, err := w.RemoteHead(t.Context(), "ignored"); err != nil || got != head {
			t.Fatalf("remote head = %q, %v", got, err)
		}
	}
	if _, err := w.RemoteHead(t.Context(), "ignored"); !errors.Is(err, context.DeadlineExceeded) || requests.Load() != 2 {
		t.Fatalf("failed refresh: %v, %d remote requests", err, requests.Load())
	}
}
