//go:build integration

package runner

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func submoduleCacheFixture(t *testing.T, warm bool) (Workspace, string) {
	t.Helper()
	w := publishedSubmoduleWorkspace(t)
	if warm {
		if err := w.RefreshSubmoduleRefs(t.Context(), ""); err != nil {
			t.Fatal(err)
		}
	} else {
		// Reuse the checkout with a fresh controller, regardless of what Create cached.
		w.Repository = t.TempDir()
		fixtureGit(t, w.Repository, "clone", "--bare", w.Remote, ".")
	}
	return w, fixtureGitOutput(t, w.Remote, "config", "-f", ".gitmodules", "submodule.dep.url")
}

func checkSubmoduleRefresh(t *testing.T, w Workspace, module string) {
	t.Helper()
	ctx := t.Context()
	state, err := w.Resume(ctx)
	assertResumeRecovered(t, state, err, w.Expected)
	local := filepath.Join(w.Path, "dep")
	pin := fixtureGitOutput(t, w.Remote, "rev-parse", w.Expected+":dep")
	tip := fixtureGitOutput(t, module, "rev-parse", "main")
	wsWrite(t, local, "README", "pending edits\n")
	before, err := w.hookState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.RefreshSubmoduleRefs(ctx, ""); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"origin/main", "origin/HEAD"} {
		if got := fixtureGitOutput(t, local, "rev-parse", ref+"^{commit}"); got != tip {
			t.Fatalf("%s = %s, want %s", ref, got, tip)
		}
	}
	if got := fixtureGitOutput(t, local, "rev-parse", "HEAD"); got != pin {
		t.Fatalf("checked out %s, want pin %s", got, pin)
	}
	if after, err := w.hookState(ctx); err != nil || after != before {
		t.Fatalf("refresh changed the checkout or index: %v", err)
	}
}

func TestIntegrationSubmoduleCachePrunedPin(t *testing.T) {
	for _, cache := range []string{"cold", "warm"} {
		t.Run(cache, func(t *testing.T) {
			w, module := submoduleCacheFixture(t, cache == "warm")
			fixtureGit(t, module, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
				"commit", "--amend", "-m", "Replace root")
			fixtureGit(t, module, "reflog", "expire", "--expire=now", "--all")
			fixtureGit(t, module, "gc", "--prune=now")
			checkSubmoduleRefresh(t, w, module)
		})
	}
}

func TestIntegrationRefreshPrunedParentPin(t *testing.T) {
	ctx := t.Context()
	w, module, nested := nestedSubmoduleWorkspace(t)
	fixtureGit(t, module, "reset", "--hard", "HEAD^")
	fixtureGit(t, module, "reflog", "expire", "--expire=now", "--all")
	fixtureGit(t, module, "gc", "--prune=now")
	fixtureGit(t, w.Path, "-C", "dep", "config", "-f", ".gitmodules", "submodule.dep.url", "/missing")
	for range 2 {
		commitModule(t, nested, "Advance nested branch")
		if err := w.RefreshSubmoduleRefs(ctx, ""); err != nil {
			t.Fatal(err)
		}
		got := fixtureGitOutput(t, w.Path, "-C", "dep/dep", "rev-parse", "origin/main")
		if got != fixtureGitOutput(t, nested, "rev-parse", "main") {
			t.Fatalf("nested branch was not refreshed: %s", got)
		}
	}
}

func TestIntegrationSubmoduleCacheAcrossSync(t *testing.T) {
	for _, change := range []string{"README", "pin", "url"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			w, module := submoduleCacheFixture(t, true)
			fixtureGit(t, w.Remote, "checkout", w.Branch)
			maxInits := 0
			switch change {
			case "pin":
				wsWrite(t, module, "README", "new pin\n")
				commitModule(t, module, "New pin")
				fixtureGit(t, w.Remote, "submodule", "update", "--remote", "--checkout")
				maxInits = 1
			case "url":
				replacement := t.TempDir()
				fixtureGit(t, replacement, "clone", module, ".")
				module = replacement
				fixtureGit(t, w.Remote, "config", "-f", ".gitmodules", "submodule.dep.url", module)
				maxInits = 1
			default:
				wsWrite(t, w.Remote, "README", "updated\n")
			}
			commitModule(t, w.Remote, "Update "+change)
			head := fixtureGitOutput(t, w.Remote, "rev-parse", "HEAD")

			log := recordSubmoduleInits(t)
			if err := w.SyncHead(ctx, "", SyncTarget{
				Branch: w.Branch,
				SHA:    head,
			}); err != nil {
				t.Fatal(err)
			}
			w.Expected, w.Published = head, head
			if err := w.ClearSync(ctx, head); err != nil {
				t.Fatal(err)
			}
			wsWrite(t, module, "README", "after sync\n")
			commitModule(t, module, "Advance after sync")
			checkSubmoduleRefresh(t, w, module)
			inits, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if len(inits) > maxInits {
				t.Fatalf("submodule initializations during sync and refresh = %d, want at most %d", len(inits), maxInits)
			}
		})
	}
}

func TestIntegrationSubmoduleCacheSelfHeals(t *testing.T) {
	for _, damage := range []string{"missing-head", "non-directory"} {
		t.Run(damage, func(t *testing.T) {
			w, module := submoduleCacheFixture(t, true)
			cache := w.submoduleCache()
			switch damage {
			case "missing-head":
				// Simulate an interrupted os.RemoveAll that deleted .git/HEAD.
				if err := os.Remove(filepath.Join(cache, ".git", "HEAD")); err != nil {
					t.Fatal(err)
				}
			case "non-directory":
				// Replace the cache directory with a file.
				if err := os.RemoveAll(cache); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cache, []byte("corrupt"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			// A damaged cache must self-heal by rebuilding instead of failing.
			if err := w.RefreshSubmoduleRefs(t.Context(), ""); err != nil {
				t.Fatalf("refresh after %s did not self-heal: %v", damage, err)
			}
			// The rename-swap must not leave a stale .old directory.
			if _, err := os.Stat(cache + ".old"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stale cache directory remains after %s", damage)
			}
			// Submodule refs must be correct after the rebuild.
			local := filepath.Join(w.Path, "dep")
			tip := fixtureGitOutput(t, module, "rev-parse", "main")
			for _, ref := range []string{"origin/main", "origin/HEAD"} {
				if got := fixtureGitOutput(t, local, "rev-parse", ref+"^{commit}"); got != tip {
					t.Fatalf("%s after %s: got %s, want %s", ref, damage, got, tip)
				}
			}
			// A second refresh must succeed, proving the cache is no longer wedged.
			if err := w.RefreshSubmoduleRefs(t.Context(), ""); err != nil {
				t.Fatalf("second refresh after %s: %v", damage, err)
			}
		})
	}
}

func recordSubmoduleInits(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	wsWrite(t, dir, "inits", "")
	const script = `#!/bin/sh
set -eu
case " $* " in
    *" submodule update "*"--init "*) printf . >> "${0%/*}/inits";;
esac
GIT_ALLOW_PROTOCOL=file exec /usr/bin/git "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return filepath.Join(dir, "inits")
}
