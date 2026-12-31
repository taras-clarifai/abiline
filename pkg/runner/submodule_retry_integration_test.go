//go:build integration

package runner

import (
	"os"
	"path/filepath"
	"testing"
)

// TestIntegrationInitializeSubmodulesHealsInterruptedInstall reproduces the
// wedge from the bug report: InitializeSubmodules interrupted after
// prepareSubmodule created a submodule's .git and checked out the pin, but
// before the final top-level `git submodule init`. On retry, changedPins
// reports the half-installed pin as unchanged (foreach yields the index
// gitlink SHA), so installSubmodules previously skipped the healing top-level
// registration and verifySubmodules failed deterministically on every retry.
// The fix runs `git submodule init` unconditionally at the start of
// installSubmodules, healing the half-installed state. With a single submodule
// pin (the common case) the interrupted state always wedges because every pin
// had already been prepared before the interruption.
func TestIntegrationInitializeSubmodulesHealsInterruptedInstall(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	remote := buildWorkspaceWithSubmoduleFixture(t)
	allowLocalFileProtocol(t)
	w := Workspace{
		Path:       filepath.Join(root, "checkout"),
		Repository: filepath.Join(root, "controller"),
		Remote:     remote,
		GitBase:    "https://github.com",
		Branch:     "topic",
		BaseBranch: "topic",
		Submodules: false,
		GitCommand: []string{"/usr/bin/git"},
	}
	fixtureGit(t, remote, "branch", w.Branch)
	head, err := w.Create(ctx, "controller-only")
	if err != nil {
		t.Fatal(err)
	}
	w.Expected = head

	// Simulate an interrupted first install: stage the pins and prepare each
	// one (creating .git and checking out the pin) exactly as installSubmodules
	// does, but stop before the final top-level `git submodule init`.
	var interrupted submoduleUpdate
	if err := w.fetchPins(ctx, "controller-only", head, &interrupted); err != nil {
		t.Fatal(err)
	}
	pins, err := w.changedPins(ctx, interrupted.stage, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(pins) == 0 {
		t.Fatal("expected at least one submodule pin after staging")
	}
	for _, pin := range pins {
		source := filepath.Join(interrupted.stage, pin.path)
		if err := w.prepareSubmodule(ctx, source, pin.path); err != nil {
			t.Fatal(err)
		}
		if err := w.importHead(ctx, source, pin.path, pin.sha); err != nil {
			t.Fatal(err)
		}
		if _, err := w.localGit(ctx, "-C", pin.path, "checkout", "--detach", "--no-overwrite-ignore", "--no-recurse-submodules", pin.sha); err != nil {
			t.Fatal(err)
		}
		if _, err := w.localGit(ctx, "-C", pin.path, "submodule", "init"); err != nil {
			t.Fatal(err)
		}
	}
	// The half-installed submodule has .git and is checked out at the pin, but
	// the superproject config has no submodule.<name>.* entries.
	if _, err := os.Lstat(filepath.Join(w.Path, pins[0].path, ".git")); err != nil {
		t.Fatalf("half-installed submodule missing .git: %v", err)
	}
	if _, err := w.localGit(ctx, "config", "submodule."+pins[0].path+".url"); err == nil {
		t.Fatal("submodule registered in superproject config before the retry")
	}
	// foreach still reports the index gitlink SHA for the half-installed pin, so
	// changedPins sees nothing changed and would previously skip installSubmodules.
	retryPins, err := w.changedPins(ctx, interrupted.stage, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(retryPins) != 0 {
		t.Fatalf("half-installed pin should look unchanged on retry, got %d changed pins", len(retryPins))
	}
	// The workspace is clean, so requireCleanCheckout does not block the retry.
	if changed, err := w.HasChanges(ctx); err != nil || changed {
		t.Fatalf("half-installed workspace is dirty: changed=%t err=%v", changed, err)
	}
	if err := os.RemoveAll(interrupted.stage); err != nil {
		t.Fatal(err)
	}
	// The retry must heal the half-installed registration instead of failing
	// with ErrSubmodules on every attempt.
	if err := w.InitializeSubmodules(ctx, "controller-only"); err != nil {
		t.Fatalf("retry did not heal the half-installed workspace: %v", err)
	}
	w.Submodules = true
	if err := w.verifySubmodules(ctx); err != nil {
		t.Fatalf("verification failed after healing retry: %v", err)
	}
	for _, pin := range pins {
		if url, err := w.localGit(ctx, "config", "submodule."+pin.path+".url"); err != nil || url == "" {
			t.Fatalf("submodule %s not registered after retry: url=%q err=%v", pin.path, url, err)
		}
		if got, err := w.localGit(ctx, "-C", pin.path, "rev-parse", "HEAD"); err != nil || got != pin.sha {
			t.Fatalf("submodule %s checked out at %s, want pin %s: err=%v", pin.path, got, pin.sha, err)
		}
	}
}

// TestIntegrationInitializeSubmodulesHealsInterruptedBeforeCheckout covers the
// case where the first install stopped after importHead imported a pin's
// objects but before the checkout. The submodule then has a .git directory and
// the pin's objects, but an unborn HEAD and an empty worktree. foreach still
// reports the index gitlink SHA, so changedPins would otherwise see nothing
// changed and the pin loop would skip the checkout, leaving verifySubmodules to
// fail on the unborn HEAD on every retry. changedPins must detect the stale
// HEAD and include the pin so the retry completes the checkout.
func TestIntegrationInitializeSubmodulesHealsInterruptedBeforeCheckout(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	remote := buildWorkspaceWithSubmoduleFixture(t)
	allowLocalFileProtocol(t)
	w := Workspace{
		Path:       filepath.Join(root, "checkout"),
		Repository: filepath.Join(root, "controller"),
		Remote:     remote,
		GitBase:    "https://github.com",
		Branch:     "topic",
		BaseBranch: "topic",
		Submodules: false,
		GitCommand: []string{"/usr/bin/git"},
	}
	fixtureGit(t, remote, "branch", w.Branch)
	head, err := w.Create(ctx, "controller-only")
	if err != nil {
		t.Fatal(err)
	}
	w.Expected = head

	// Simulate an interrupted first install that stops after importHead, before
	// the checkout. The submodule gets a .git directory and the pin's objects,
	// but its HEAD stays unborn and its worktree stays empty.
	var interrupted submoduleUpdate
	if err := w.fetchPins(ctx, "controller-only", head, &interrupted); err != nil {
		t.Fatal(err)
	}
	pins, err := w.changedPins(ctx, interrupted.stage, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(pins) == 0 {
		t.Fatal("expected at least one submodule pin after staging")
	}
	for _, pin := range pins {
		source := filepath.Join(interrupted.stage, pin.path)
		if err := w.prepareSubmodule(ctx, source, pin.path); err != nil {
			t.Fatal(err)
		}
		if err := w.importHead(ctx, source, pin.path, pin.sha); err != nil {
			t.Fatal(err)
		}
	}
	// The half-installed submodule has .git and the pin's objects, but no commit
	// checked out and no superproject config entry.
	if _, err := os.Lstat(filepath.Join(w.Path, pins[0].path, ".git")); err != nil {
		t.Fatalf("half-installed submodule missing .git: %v", err)
	}
	if head, err := w.localGit(ctx, "-C", pins[0].path, "rev-parse", "-q", "--verify", "HEAD"); err == nil {
		t.Fatalf("submodule HEAD should be unborn, got %q", head)
	}
	if _, err := w.localGit(ctx, "config", "submodule."+pins[0].path+".url"); err == nil {
		t.Fatal("submodule registered in superproject config before the retry")
	}
	// changedPins must report the pin as changed despite the matching gitlink,
	// because the submodule's HEAD has not reached the pin.
	retryPins, err := w.changedPins(ctx, interrupted.stage, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(retryPins) != len(pins) {
		t.Fatalf("half-installed pin with unborn HEAD should be changed on retry, got %d want %d", len(retryPins), len(pins))
	}
	if changed, err := w.HasChanges(ctx); err != nil || changed {
		t.Fatalf("half-installed workspace is dirty: changed=%t err=%v", changed, err)
	}
	if err := os.RemoveAll(interrupted.stage); err != nil {
		t.Fatal(err)
	}
	// The retry must complete the checkout instead of failing with ErrSubmodules
	// on every attempt.
	if err := w.InitializeSubmodules(ctx, "controller-only"); err != nil {
		t.Fatalf("retry did not heal the half-installed workspace: %v", err)
	}
	w.Submodules = true
	if err := w.verifySubmodules(ctx); err != nil {
		t.Fatalf("verification failed after healing retry: %v", err)
	}
	for _, pin := range pins {
		if url, err := w.localGit(ctx, "config", "submodule."+pin.path+".url"); err != nil || url == "" {
			t.Fatalf("submodule %s not registered after retry: url=%q err=%v", pin.path, url, err)
		}
		if got, err := w.localGit(ctx, "-C", pin.path, "rev-parse", "HEAD"); err != nil || got != pin.sha {
			t.Fatalf("submodule %s checked out at %s, want pin %s: err=%v", pin.path, got, pin.sha, err)
		}
	}
}
