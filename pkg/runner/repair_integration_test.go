//go:build integration

package runner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIntegrationEmptyRepairAfterPartialSync(t *testing.T) {
	w := publishedWorkspaceFixture(t)
	baseline := w.Expected
	// A failed repair already incorporated an intermediate tip without updating the recorded baseline.
	wsWrite(t, w.Path, "README", "intermediate\n")
	commitInWorktree(t, w, "Intermediate base")
	clean, err := w.CheckpointRepair(t.Context(), "clean")
	if err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, w.Path, "restore", "--source="+baseline, "--staged", "--worktree", "README")
	reverted, err := w.CheckpointRepair(t.Context(), "reverted")
	if err != nil {
		t.Fatal(err)
	}
	wsWrite(t, w.Path, "README", "latest\n")
	w.Expected = commitInWorktree(t, w, "Advance base again")
	if err := w.VerifyEmptyRepair(t.Context(), baseline, clean.SHA); err != nil {
		t.Errorf("upstream-only change treated as lost work: %v", err)
	}
	if err := w.VerifyEmptyRepair(t.Context(), baseline, reverted.SHA); err == nil {
		t.Error("discarded local reversion went undetected")
	}
}

func TestIntegrationOfferHeadIgnoredFile(t *testing.T) {
	for _, change := range []string{"removeRule", "customRule", "trackIgnored", "replaceWithDirectory", "unrelated", "retryRule", "retryFile"} {
		t.Run(change, func(t *testing.T) {
			w := publishedWorkspaceFixture(t)
			w.Published = ""
			remote := Workspace{Path: w.Remote}
			rule := ".gitignore"
			if change == "customRule" {
				rule = "ignore.rules"
				fixtureGit(t, w.Path, "config", "core.excludesFile", rule)
			}
			wsWrite(t, w.Remote, rule, "local.txt\n")
			if change == "retryFile" {
				wsWrite(t, w.Remote, "local.txt", "upstream\n")
				fixtureGit(t, w.Remote, "add", "-f", "local.txt")
				w.Expected = commitInWorktree(t, remote, "Track local file")
				fixtureGit(t, w.Remote, "rm", "local.txt")
			}
			checkout := commitInWorktree(t, remote, "Ignore local file")
			// A failed repair can leave HEAD ahead of the recorded base.
			if change != "retryRule" && change != "retryFile" {
				w.Expected = checkout
			}
			fixtureGit(t, w.Path, "pull", "--ff-only", "origin", w.BaseBranch)

			wsWrite(t, w.Path, "README", "unpublished\n")
			wsWrite(t, w.Path, "local.txt", "private\n")
			fixtureGit(t, w.Path, "check-ignore", "local.txt")
			switch change {
			case "retryRule", "retryFile":
				fixtureGit(t, w.Remote, "restore", "--source="+w.Expected, "--staged", "--worktree", ".")
			case "customRule":
				wsWrite(t, w.Remote, rule, "")
			case "removeRule":
				wsWrite(t, w.Remote, ".gitignore", "")
				// An unrelated local history failure must not mask a known incoming conflict.
				w.GitCommand = []string{"/bin/sh", "-ec", `
for arg do
  case "$arg" in diff|log) exit 1 ;; esac
done
exec /usr/bin/git "$@"`, "git"}
			case "trackIgnored":
				wsWrite(t, w.Remote, "local.txt", "upstream\n")
				fixtureGit(t, w.Remote, "add", "-f", "local.txt")
			case "replaceWithDirectory":
				if err := os.Mkdir(filepath.Join(w.Remote, "local.txt"), 0700); err != nil {
					t.Fatal(err)
				}
				wsWrite(t, w.Remote, "local.txt/content", "upstream\n")
				fixtureGit(t, w.Remote, "add", "-f", "local.txt/content")
			case "unrelated":
				wsWrite(t, w.Remote, "feature.txt", "upstream\n")
			}
			tip := commitInWorktree(t, remote, "Advance branch")

			err := w.OfferHead(t.Context(), "controller-only", tip)
			wantRef := ""
			if change == "unrelated" {
				if err != nil {
					t.Fatal(err)
				}
				wantRef = tip
			} else if err != ErrIgnoredFiles {
				t.Errorf("OfferHead = %v, want an ignored file error", err)
			}
			if got := fixtureGitOutput(t, w.Path, "for-each-ref", "--format=%(objectname)", IncomingRef); got != wantRef {
				t.Errorf("incoming ref = %q, want %q", got, wantRef)
			}
			if got := fixtureGitOutput(t, w.Path, "rev-parse", "HEAD"); got != checkout {
				t.Errorf("HEAD = %s, want %s", got, checkout)
			}
			if got := fixtureGitOutput(t, w.Path, "status", "--porcelain", "--ignored"); got != " M README\n!! local.txt" {
				t.Errorf("unexpected checkout status: %q", got)
			}
			if got, err := os.ReadFile(filepath.Join(w.Path, "local.txt")); err != nil || string(got) != "private\n" {
				t.Errorf("local.txt = %q, %v", got, err)
			}
		})
	}
}

func TestIntegrationOfferHeadIgnoredReplacement(t *testing.T) {
	for _, mode := range []string{"directory", "file", "--assume-unchanged", "--skip-worktree"} {
		t.Run(mode, func(t *testing.T) {
			w := publishedWorkspaceFixture(t)
			w.Published = ""
			remote := Workspace{Path: w.Remote}
			tracked, ignored := "settings", "settings/test.local"
			if mode == "file" {
				tracked, ignored = "settings/file", "settings"
			}
			if err := os.MkdirAll(filepath.Dir(filepath.Join(w.Remote, tracked)), 0700); err != nil {
				t.Fatal(err)
			}
			wsWrite(t, w.Remote, tracked, "tracked\n")
			fixtureGit(t, w.Remote, "add", tracked)
			wsWrite(t, w.Remote, ".gitignore", "settings\n")
			w.Expected = commitInWorktree(t, remote, "Track settings")
			fixtureGit(t, w.Path, "pull", "--ff-only", "origin", w.BaseBranch)

			// A stash restores the tracked path, overwriting its ignored replacement.
			if mode == "--assume-unchanged" || mode == "--skip-worktree" {
				fixtureGit(t, w.Path, "update-index", mode, tracked)
				ignored = "settings/nested/test.local"
			}
			if err := os.RemoveAll(filepath.Join(w.Path, "settings")); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(filepath.Join(w.Path, ignored)), 0700); err != nil {
				t.Fatal(err)
			}
			wsWrite(t, w.Path, ignored, "private\n")
			fixtureGit(t, w.Path, "check-ignore", "--no-index", ignored)
			wsWrite(t, w.Path, "feature", "unpublished\n")
			wsWrite(t, w.Remote, "README", "upstream\n")
			tip := commitInWorktree(t, remote, "Update README")
			if err := w.OfferHead(t.Context(), "", tip); err != ErrIgnoredFiles {
				t.Fatalf("OfferHead = %v, want an ignored file error", err)
			}
			if got := fixtureGitOutput(t, w.Path, "for-each-ref", "--format=%(objectname)", IncomingRef); got != "" {
				t.Fatalf("offered unsafe incoming ref %s", got)
			}
			if data, err := os.ReadFile(filepath.Join(w.Path, ignored)); err != nil || string(data) != "private\n" {
				t.Fatalf("ignored replacement = %q, %v", data, err)
			}
		})
	}
}

func TestIntegrationOfferHeadDirectoryRename(t *testing.T) {
	for _, mode := range []string{"local", "incoming", "staged", "ignoreRule", "replay", "unrelated"} {
		t.Run(mode, func(t *testing.T) {
			w := publishedWorkspaceFixture(t)
			w.Published = ""
			remote := Workspace{Path: w.Remote}
			if err := os.Mkdir(filepath.Join(w.Remote, "old"), 0700); err != nil {
				t.Fatal(err)
			}
			wsWrite(t, w.Remote, "old/file", "tracked\n")
			wsWrite(t, w.Remote, ".gitignore", "new/config\n")
			w.Expected = commitInWorktree(t, remote, "Initial directory")
			fixtureGit(t, w.Path, "pull", "--ff-only", "origin", w.BaseBranch)

			// Git can relocate old/config to new/config even if the merge stops with a conflict.
			move, add := w.Path, w.Remote
			if mode == "incoming" || mode == "replay" {
				move, add = add, move
			}
			fixtureGit(t, move, "mv", "old", "new")
			switch mode {
			case "unrelated":
				wsWrite(t, add, "old/notes", "unrelated\n")
			case "ignoreRule":
				wsWrite(t, add, "old/.gitignore", "!config\n")
			default:
				wsWrite(t, add, "old/config", "tracked config\n")
			}
			if mode != "staged" {
				commitInWorktree(t, w, "Local change")
			}
			tip := commitInWorktree(t, remote, "Advance base")
			if mode == "replay" {
				// A later rebase can replay old/config across a rename from an earlier merge.
				fixtureGit(t, w.Path, "fetch", "origin", w.BaseBranch)
				fixtureGit(t, w.Path, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid",
					"-c", "merge.directoryRenames=false", "merge", "--no-edit", tip)
				w.Expected = tip
				wsWrite(t, w.Remote, "README", "unrelated\n")
				tip = commitInWorktree(t, remote, "Advance again")
			}
			if err := os.MkdirAll(filepath.Join(w.Path, "new"), 0700); err != nil {
				t.Fatal(err)
			}
			wsWrite(t, w.Path, "new/config", "private\n")
			fixtureGit(t, w.Path, "check-ignore", "new/config")

			err := w.OfferHead(t.Context(), "", tip)
			if mode == "unrelated" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err != ErrIgnoredFiles {
				t.Fatalf("OfferHead = %v, want an ignored file error", err)
			}
			if got := fixtureGitOutput(t, w.Path, "for-each-ref", "--format=%(objectname)", IncomingRef); got != "" {
				t.Fatalf("offered unsafe incoming ref %s", got)
			}
			if data, err := os.ReadFile(filepath.Join(w.Path, "new/config")); err != nil || string(data) != "private\n" {
				t.Fatalf("new/config = %q, %v", data, err)
			}
		})
	}
}

func TestIntegrationOfferHeadPendingIgnoreRules(t *testing.T) {
	for _, mode := range []string{"staged", "unstaged", "untracked", "nested", "unrelated", "--assume-unchanged", "--skip-worktree"} {
		t.Run(mode, func(t *testing.T) {
			w := publishedWorkspaceFixture(t)
			w.Published = ""
			remote := Workspace{Path: w.Remote}
			if mode != "untracked" && mode != "nested" {
				wsWrite(t, w.Remote, ".gitignore", "other.txt\n")
				w.Expected = commitInWorktree(t, remote, "Initial rules")
				fixtureGit(t, w.Path, "pull", "--ff-only", "origin", w.BaseBranch)
			}
			rule, file := ".gitignore", "local.txt"
			if mode == "nested" || mode == "unrelated" {
				if err := os.Mkdir(filepath.Join(w.Path, "dir"), 0700); err != nil {
					t.Fatal(err)
				}
				rule, file = "dir/.gitignore", "dir/local.txt"
				if mode == "unrelated" {
					file = "other.txt"
				}
			}
			wsWrite(t, w.Path, rule, "local.txt\n")
			if mode == "staged" {
				fixtureGit(t, w.Path, "add", rule)
			} else if mode == "--assume-unchanged" || mode == "--skip-worktree" {
				fixtureGit(t, w.Path, "update-index", mode, rule)
			}
			wsWrite(t, w.Path, file, "private\n")
			fixtureGit(t, w.Path, "check-ignore", file)
			wsWrite(t, w.Remote, "README", "upstream\n")
			tip := commitInWorktree(t, remote, "Advance base")

			err := w.OfferHead(t.Context(), "", tip)
			if mode == "unrelated" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err != ErrIgnoredFiles {
				t.Fatalf("OfferHead = %v, want an ignored file error", err)
			}
			if got := fixtureGitOutput(t, w.Path, "for-each-ref", "--format=%(objectname)", IncomingRef); got != "" {
				t.Fatalf("offered unsafe incoming ref %s", got)
			}
		})
	}
}

func TestIntegrationSaveConflictPreservesIgnoredFiles(t *testing.T) {
	w := publishedWorkspaceFixture(t)
	wsWrite(t, w.Path, ".gitignore", "local.txt\n")
	wsWrite(t, w.Path, "local.txt", "private\n")
	candidate, _, err := w.Candidate(t.Context(), "late", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// The remote can advance after the concurrent push check.
	if _, err := w.SaveConflict(t.Context(), "late", candidate); err != ErrIgnoredFiles {
		t.Fatalf("SaveConflict = %v, want an ignored file error", err)
	}
	if got := fixtureGitOutput(t, w.Path, "rev-parse", "HEAD"); got != candidate {
		t.Fatalf("checkout moved to %s", got)
	}
	fixtureGit(t, w.Path, "check-ignore", "local.txt")
}

func TestIntegrationOfferHeadIgnoredLocalChanges(t *testing.T) {
	for _, mode := range []string{"staged removal", "committed removal", "intermediate commit", "merge resolution", "unrelated"} {
		t.Run(mode, func(t *testing.T) {
			w := publishedWorkspaceFixture(t)
			w.Published = ""
			remote := Workspace{Path: w.Remote}
			wsWrite(t, w.Remote, ".gitignore", "local.txt\n")
			if mode == "staged removal" || mode == "committed removal" {
				wsWrite(t, w.Remote, "local.txt", "template\n")
				fixtureGit(t, w.Remote, "add", "-f", "local.txt")
			}
			w.Expected = commitInWorktree(t, remote, "Configure local file")
			if mode == "merge resolution" {
				fixtureGit(t, w.Path, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid",
					"pull", "--no-ff", "--no-commit", "origin", w.BaseBranch)
				wsWrite(t, w.Path, ".gitignore", "local.txt\nextra.txt\n")
			} else {
				fixtureGit(t, w.Path, "pull", "--ff-only", "origin", w.BaseBranch)
			}

			if mode == "intermediate commit" {
				wsWrite(t, w.Path, "local.txt", "temporary\n")
				fixtureGit(t, w.Path, "add", "-f", "local.txt")
				commitInWorktree(t, w, "Temporarily track local file")
			}
			if mode != "unrelated" && mode != "merge resolution" {
				fixtureGit(t, w.Path, "rm", "--cached", "local.txt")
			}
			wsWrite(t, w.Path, "local.txt", "private\n")
			fixtureGit(t, w.Path, "check-ignore", "local.txt")
			if mode != "staged removal" {
				wsWrite(t, w.Path, "feature", "local\n")
				commitInWorktree(t, w, "Keep settings local")
			}
			wsWrite(t, w.Remote, "README", "upstream\n")
			tip := commitInWorktree(t, remote, "Update README")

			err := w.OfferHead(t.Context(), "controller-only", tip)
			if mode == "unrelated" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err != ErrIgnoredFiles {
				t.Fatalf("OfferHead = %v, want an ignored file error", err)
			}
			if got := fixtureGitOutput(t, w.Path, "for-each-ref", "--format=%(objectname)", IncomingRef); got != "" {
				t.Fatalf("offered unsafe incoming ref %s", got)
			}
			if got, err := os.ReadFile(filepath.Join(w.Path, "local.txt")); err != nil || string(got) != "private\n" {
				t.Fatalf("local.txt = %q, %v", got, err)
			}
		})
	}
}
