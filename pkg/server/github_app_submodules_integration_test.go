//go:build integration

package server

import (
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/db"
)

func TestIntegrationGitHubAppSubmoduleRefresh(t *testing.T) {
	ctx := t.Context()
	t.Setenv("GITHUB_PAT", "")
	configs, err := LoadConfigs(strings.NewReader(githubAppYAML(t)))
	if err != nil {
		t.Fatal(err)
	}
	var issued, pushes atomic.Int32
	fixture := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/app/installations/456/access_tokens" {
			return false
		}
		fmt.Fprintf(w, `{"token":"installation-%d","expires_at":%q}`, issued.Add(1), time.Now().Add(time.Hour).Format(time.RFC3339))
		return true
	})
	s := githubAppService(t, fixture, configs[0])
	root := t.TempDir()
	repo := func(name string) string {
		t.Helper()
		path := filepath.Join(root, "org", name+".git")
		fixtureGit(t, root, "clone", localRepository(t), path)
		fixtureGit(t, path, "remote", "set-url", "origin", path)
		return path
	}
	parent, api, lib, nested := repo("parent"), repo("api"), repo("lib"), repo("nested")
	commit := func(dir, message string) {
		t.Helper()
		fixtureGit(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-am", message)
	}
	fixtureGit(t, api, "-c", "protocol.file.allow=always", "submodule", "add", "../nested.git", "nested")
	commit(api, "Pin nested dependency")
	for _, name := range []string{"api", "lib"} {
		fixtureGit(t, parent, "-c", "protocol.file.allow=always", "submodule", "add", "../"+name+".git", name)
	}
	commit(parent, "Pin sibling repositories")

	var deny atomic.Bool
	space := s.workspace(db.Task{
		ID:         "test",
		Branch:     "task",
		BaseBranch: "main",
		Submodules: true,
	})
	const isolated = `test -z "${GITHUB_PAT+x}${GIT_CONFIG_COUNT+x}${GIT_CONFIG_VALUE_0+x}"`
	space.GitBase = servePrivateGit(t, root, &issued, &pushes, &deny)
	space.Remote = space.GitBase + "/org/parent.git"
	space.GitCommand = []string{"/bin/sh", "-ec", isolated + `; exec /usr/bin/git "$@"`, "git"}
	space.Expected, err = space.Create(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := space.RefreshSubmoduleRefs(ctx, ""); err != nil {
		t.Fatal(err)
	}
	s.provider.(*githubHost).installation.current.Store(nil)
	commit(api, "Advance API")
	commit(lib, "Advance library")
	commit(nested, "Advance nested branch")
	deny.Store(true)
	if err := space.RefreshSubmoduleRefs(ctx, ""); err == nil {
		t.Fatal("refresh succeeded despite denied library access")
	}
	deny.Store(false)
	if err := space.RefreshSubmoduleRefs(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if issued.Load() != 2 {
		t.Fatalf("issued %d tokens, want one rotation", issued.Load())
	}
	if gitCommit(t, filepath.Join(space.Path, "api", "nested"), "origin/main") != gitCommit(t, nested, "main") {
		t.Fatal("stale nested branch")
	}
	hook := filepath.Join(t.TempDir(), "before.sh")
	if err := os.WriteFile(hook, []byte(isolated), 0600); err != nil {
		t.Fatal(err)
	}
	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, hook, nil); err != nil {
		t.Fatal(err)
	}
	setAgentScript(t, s, isolated+`
		git -c protocol.allow=never submodule update --remote --no-fetch --checkout >&2
		git -c protocol.allow=never submodule foreach 'git submodule update --recursive --no-fetch --checkout' >&2`)
	t.Run("enable on existing checkout", func(t *testing.T) {
		existing := space
		existing.Repository, existing.Path = space.Repository+"-existing", space.Path+"-existing"
		existing.Submodules = false
		if _, err := existing.Create(ctx, ""); err != nil {
			t.Fatal(err)
		}
		fixtureGit(t, existing.Path, "config", "submodule.api.url", "/missing")
		if err := existing.InitializeSubmodules(ctx, ""); err != nil {
			t.Fatal(err)
		}
		existing.Submodules = true
		if changed, err := existing.HasChanges(ctx); err != nil || changed {
			t.Fatalf("initialization moved a pin: %v %v", changed, err)
		}
		if _, err := existing.RunOpenCode(ctx, s.cfg.Agent.OpenCodeCommand, "", "session", "Update pins", nil); err != nil {
			t.Fatal(err)
		}
		if gitCommit(t, filepath.Join(existing.Path, "api"), "HEAD") != gitCommit(t, api, "main") {
			t.Fatal("offline update missed the new branch tip")
		}
	})
	if _, err := space.RunOpenCode(ctx, s.cfg.Agent.OpenCodeCommand, "", "session", "Update pins", nil); err != nil {
		t.Fatal(err)
	}
	for _, module := range []string{api, lib} {
		name := strings.TrimSuffix(filepath.Base(module), ".git")
		if gitCommit(t, filepath.Join(space.Path, name), "HEAD") != gitCommit(t, module, "main") {
			t.Fatalf("stale pin for %s", name)
		}
	}
	head, changed, err := space.Candidate(ctx, "update", "", []string{"installation-1", "installation-2"})
	if err != nil || !changed {
		t.Fatalf("candidate: changed=%t, err=%v", changed, err)
	}
	if err := space.Push(ctx, "", "update", head, ""); err != nil {
		t.Fatal(err)
	}
	if pushes.Load() != 1 || gitCommit(t, parent, "task") != head {
		t.Fatal("expected a single push of the parent candidate")
	}
}

func servePrivateGit(t *testing.T, root string, issued, pushes *atomic.Int32, deny *atomic.Bool) string {
	t.Helper()
	backend := cgi.Handler{
		Path: "/usr/bin/git",
		Args: []string{"http-backend"},
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=fixture"},
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if !ok || user != "x-access-token" || password != fmt.Sprintf("installation-%d", issued.Load()) {
			t.Errorf("missing or stale installation token for %s", r.URL.Path)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if deny.Load() && strings.HasPrefix(r.URL.Path, "/org/lib.git/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if strings.Contains(r.URL.String(), "receive-pack") {
			if !strings.HasPrefix(r.URL.Path, "/org/parent.git/") {
				t.Errorf("unexpected push to %s", r.URL.Path)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if r.Method == http.MethodPost {
				pushes.Add(1)
			}
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	cert := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: server.Certificate().Raw,
	})
	if err := os.WriteFile(filepath.Join(dir, "ca.pem"), cert, 0600); err != nil {
		t.Fatal(err)
	}
	const script = `#!/bin/sh
GIT_SSL_CAINFO="${0%/*}/ca.pem" exec /usr/bin/git "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return server.URL
}
