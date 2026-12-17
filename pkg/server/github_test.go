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
)

type githubTestTransport func(*http.Request) (*http.Response, error)

func (transport githubTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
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
	service := &Service{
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
	service := &Service{
		github: client,
		logger: slog.New(slog.DiscardHandler),
	}
	head := &github.PullRequestBranch{
		Ref: github.Ptr("topic"),
		SHA: github.Ptr("fixture"),
	}
	if err := service.verifyWritableHead(t.Context(), "owner/backend", head); !errors.Is(err, errGitHub) {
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
	service := &Service{
		cfg:    &Config{Agent: AgentConfig{Name: "build#1"}},
		github: client,
	}
	if err := service.applyLabel(t.Context(), "owner/backend", 1, "build#1: finished"); err != nil {
		t.Fatal(err)
	}
	if !lookedUp.Load() || !removed.Load() {
		t.Fatal("managed labels were not reconciled")
	}
}
