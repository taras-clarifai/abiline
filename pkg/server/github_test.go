package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
)

type githubTestTransport func(*http.Request) (*http.Response, error)

func (transport githubTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestGitHubPullRetryClassification(t *testing.T) {
	for _, tt := range []struct {
		status            int
		rateLimited, want bool
	}{
		{404, false, false},
		{403, false, false},
		{403, true, true},
		{429, false, true},
		{503, false, true},
	} {
		transport := githubTestTransport(func(req *http.Request) (*http.Response, error) {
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
		host, err := newGitHubHost(&Config{}, slog.New(slog.DiscardHandler), github.WithTransport(transport))
		if err != nil {
			t.Fatal(err)
		}
		_, err = host.getPull(t.Context(), "owner/backend", 12)
		if err == nil || host.retryable(err) != tt.want {
			t.Errorf("HTTP %d (rate limited %t): expected retry=%t, got %v", tt.status, tt.rateLimited, tt.want, err)
		}
	}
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
