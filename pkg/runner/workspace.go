package runner

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	ErrWorkspaceIdentity    = errors.New("workspace identity changed")
	ErrUnpublishedWorkspace = errors.New("The workspace has unpublished changes that require reconciliation.")
	ErrGitOutputLimit       = errors.New("Git output exceeded 1 MiB. Check for generated files or unusually large lists of changes before retrying.")
	errDirtyWorkspace       = errors.New("interrupted workspace is still dirty")
	errGitCommand           = errors.New("Git command failed")
	shaPattern              = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

type Workspace struct {
	TaskID     string
	Path       string
	Repository string
	Remote     string
	GitBase    string
	Branch     string
	BaseBranch string
	// UpstreamBranch is the actual base branch name (e.g. "main"). BaseBranch is
	// overloaded: for unpublished tasks it is the base branch, for published tasks
	// it is the task branch. UpstreamBranch lets the runner fetch the base branch
	// to detect an agent-initiated merge of a newer base tip. When empty,
	// upstreamBranch falls back to BaseBranch (the historical test-fixture behavior).
	UpstreamBranch string
	Expected       string
	Published      string
	Submodules     bool
	GitCommand     []string
	Logger         *slog.Logger

	// TokenSource replaces the static token for each controller Git network operation.
	TokenSource func(context.Context) (string, error)
}

// upstreamBranch returns the actual base branch name. For unpublished tasks,
// BaseBranch is already the base branch. For published (PR) tasks, BaseBranch
// is the task branch, so UpstreamBranch must be set by the server.
func (w Workspace) upstreamBranch() string {
	if w.UpstreamBranch != "" {
		return w.UpstreamBranch
	}
	return w.BaseBranch
}

func (w Workspace) debug(ctx context.Context, message string, attrs ...any) {
	if w.Logger != nil {
		w.Logger.DebugContext(ctx, message, attrs...)
	}
}

type gitAuth struct {
	base, token string
}

func (w Workspace) auth(ctx context.Context, token string) (*gitAuth, error) {
	if w.TokenSource != nil {
		var err error
		token, err = w.TokenSource(ctx)
		if err != nil {
			return nil, err
		}
	}
	return &gitAuth{
		base:  w.GitBase,
		token: token,
	}, nil
}

func (w Workspace) remoteGit(ctx context.Context, directory, token string, args ...string) (string, error) {
	auth, err := w.auth(ctx, token)
	if err != nil {
		return "", err
	}
	return controllerGit(ctx, directory, auth, args...)
}

func (w Workspace) Create(ctx context.Context, pat string) (_ string, returnErr error) {
	destinations := [...]string{w.Repository, w.Path}
	staging := make([]string, 0, len(destinations))
	defer func() {
		if returnErr == nil || errors.Is(returnErr, ErrProcessActive) {
			return
		}
		for _, path := range slices.Backward(staging) {
			returnErr = errors.Join(returnErr, os.RemoveAll(path))
		}
	}()
	for _, directory := range destinations {
		if _, err := os.Lstat(directory); err == nil {
			return "", ErrWorkspaceIdentity
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(directory)
		if err := os.MkdirAll(parent, 0700); err != nil {
			return "", err
		}
		path, err := os.MkdirTemp(parent, ".prepare-")
		if err != nil {
			return "", err
		}
		staging = append(staging, path)
	}
	w.Repository, w.Path = staging[0], staging[1]
	sha, err := w.create(ctx, pat)
	if err != nil {
		return "", err
	}
	for i, directory := range destinations {
		if err := os.Rename(staging[i], directory); err != nil {
			return "", err
		}
		staging[i] = directory
	}
	return sha, nil
}

func (w Workspace) baseCommit(ctx context.Context) (string, error) {
	return w.bareGit(ctx, "rev-parse", "--verify", "refs/abiline/base^{commit}")
}

func (w Workspace) create(ctx context.Context, pat string) (string, error) {
	if _, err := w.bareGit(ctx, "init", "--bare", "--template="); err != nil {
		return "", err
	}
	base := "refs/heads/" + w.BaseBranch
	w.debug(ctx, "fetching workspace base", "fetch_branch", w.BaseBranch)
	if _, err := w.remoteGit(ctx, w.Repository, pat, "fetch", "--no-tags", "--no-recurse-submodules",
		w.Remote, base+":refs/abiline/base"); err != nil {
		return "", err
	}
	sha, err := w.baseCommit(ctx)
	if err != nil || !shaPattern.MatchString(sha) || w.Expected != "" && sha != w.Expected {
		return "", errors.Join(ErrWorkspaceIdentity, err)
	}
	// Without a linked review, a resumed issue branch must still descend from our last push.
	if w.Published != "" && sha != w.Published {
		if _, err := w.bareGit(ctx, "merge-base", "--is-ancestor", w.Published, sha); err != nil {
			return "", errors.Join(ErrBranchReplaced, err)
		}
	}
	w.debug(ctx, "checking out workspace", "branch", w.Branch, "base_sha", sha)
	if err := setupCheckout(ctx, w.Path, [][]string{
		{"init", "--template="},
		{"fetch", "--no-tags", "--no-recurse-submodules", w.Repository, "refs/abiline/base:refs/abiline/base"},
		{"checkout", "-b", w.Branch, sha},
		{"remote", "add", "origin", w.Remote},
	}); err != nil {
		return "", err
	}
	if w.Submodules {
		w.debug(ctx, "checking out submodules")
		if err := w.checkoutSubmodules(ctx, w.Path, pat); err != nil {
			return "", err
		}
	}
	return sha, nil
}

func setupCheckout(ctx context.Context, path string, commands [][]string) error {
	for _, args := range commands {
		if _, err := controllerGit(ctx, path, nil, args...); err != nil {
			return err
		}
	}
	return nil
}

func (w Workspace) checkoutBranchAt(ctx context.Context, sha string) error {
	_, err := w.localGit(ctx, "checkout", "--no-overwrite-ignore", "--no-recurse-submodules", "-B", w.Branch, sha, "--")
	return err
}

func (w Workspace) Verify(ctx context.Context) error {
	_, err := w.verifiedHead(ctx)
	return err
}

func (w Workspace) verifiedHead(ctx context.Context) (string, error) {
	head, err := w.identityHead(ctx)
	if err != nil {
		return "", err
	}
	return head, w.verifyAncestry(ctx, head)
}

func (w Workspace) verifyAncestry(ctx context.Context, head string) error {
	if head == w.Expected {
		return nil
	}
	if _, err := w.localGit(ctx, "merge-base", "--is-ancestor", w.Expected, head); err != nil {
		return errors.Join(ErrWorkspaceIdentity, err)
	}
	return nil
}

func (w Workspace) identityHead(ctx context.Context) (string, error) {
	path, err := filepath.EvalSymlinks(w.Path)
	if err != nil || path != w.Path {
		return "", ErrWorkspaceIdentity
	}
	// Read both roots, the commit and the full branch ref in one workspace Git invocation.
	identity, err := w.localGit(ctx, "rev-parse", "--absolute-git-dir", "--show-toplevel", "HEAD^{commit}", "--symbolic-full-name", "HEAD")
	revs, ok := strings.CutPrefix(identity, filepath.Join(w.Path, ".git")+"\n"+w.Path+"\n")
	head, branch, _ := strings.Cut(revs, "\n")
	if err != nil || !ok || !shaPattern.MatchString(head) {
		return "", errors.Join(ErrWorkspaceIdentity, err)
	}
	if branch != "refs/heads/"+w.Branch {
		// A rebase stops on conflicts with a detached HEAD.
		return "", errors.Join(ErrWorkspaceIdentity, w.checkUnmerged(ctx))
	}
	for _, direction := range [][]string{{}, {"--push"}} {
		args := append([]string{"remote", "get-url", "--all"}, direction...)
		remote, err := w.localGit(ctx, append(args, "origin")...)
		if err != nil || remote != w.Remote {
			return "", errors.Join(ErrWorkspaceIdentity, err)
		}
	}
	return head, nil
}

func (w Workspace) HasChanges(ctx context.Context) (bool, error) {
	head, err := w.verifiedHead(ctx)
	if err != nil {
		return false, err
	}
	if head != w.Expected {
		return true, nil
	}
	return w.hasFileChanges(ctx)
}

func (w Workspace) hasFileChanges(ctx context.Context) (bool, error) {
	changed, untracked, err := w.fileChanges(ctx)
	return changed != 0 || untracked != 0, err
}

// hasFileChangesExcludingScratch is like hasFileChanges but also ignores staged
// .abiline scratch entries. The stash pathspec (:(exclude).abiline) leaves any
// staged scratch entry in the index, so it is not a real change relative to the
// stash; the reset --keep that immediately follows removes it from the index.
func (w Workspace) hasFileChangesExcludingScratch(ctx context.Context) (bool, error) {
	changed, untracked, err := w.fileChangesExcludingScratch(ctx)
	return changed != 0 || untracked != 0, err
}

func (w Workspace) fileChanges(ctx context.Context) (changed, untracked int, err error) {
	return w.countChanges(ctx, untrackedScratch)
}

func (w Workspace) fileChangesExcludingScratch(ctx context.Context) (changed, untracked int, err error) {
	return w.countChanges(ctx, scratchLine)
}

func (w Workspace) countChanges(ctx context.Context, skip func(string) bool) (changed, untracked int, err error) {
	files, err := w.status(ctx, "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil {
		return 0, 0, err
	}
	for _, line := range files {
		switch {
		case line == "" || skip(line):
			continue
		case strings.HasPrefix(line, "?? "):
			untracked++
		default:
			changed++
		}
	}
	return changed, untracked, nil
}

// ShelveChanges keeps interrupted work local and restores the head expected by the next execution.
func (w Workspace) ShelveChanges(ctx context.Context, executionID string) error {
	changed, err := w.HasChanges(ctx)
	if err != nil || !changed {
		return err
	}
	if _, err := w.localGit(ctx, "update-ref", "refs/abiline/cancelled/"+executionID, "HEAD"); err != nil {
		return err
	}
	if err := w.stageIntentToAdd(ctx); err != nil {
		return err
	}
	if w.Submodules {
		if _, err := w.localGit(ctx, "-c", "user.name=Abiline", "-c", "user.email=abiline@localhost",
			"--no-literal-pathspecs", "submodule", "foreach", "--recursive", "git", "stash", "push",
			"--include-untracked", "-m", "Cancelled "+executionID, "--", "."); err != nil {
			return err
		}
	}
	if err := w.stash(ctx, executionID); err != nil {
		return err
	}
	if _, err := w.localGit(ctx, "reset", "--keep", w.Expected); err != nil {
		return err
	}
	// Restoring .gitignore can expose previously ignored files.
	changed, err = w.HasChanges(ctx)
	if err != nil || !changed {
		return err
	}
	if err := w.stash(ctx, executionID); err != nil {
		return err
	}
	changed, err = w.HasChanges(ctx)
	if err != nil {
		return err
	}
	if changed {
		return errDirtyWorkspace
	}
	return nil
}

// Git stash cannot write a tree containing intent-to-add entries.
func (w Workspace) stageIntentToAdd(ctx context.Context) error {
	files, err := w.status(ctx, "--untracked-files=no")
	if err != nil {
		return err
	}
	var paths []string
	for _, file := range files {
		if name, ok := strings.CutPrefix(file, " A "); ok {
			paths = append(paths, name)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	_, err = w.localGit(ctx, append([]string{"add", "--"}, paths...)...)
	return err
}

func (w Workspace) stash(ctx context.Context, executionID string) error {
	_, err := w.localGit(ctx, "-c", "user.name=Abiline", "-c", "user.email=abiline@localhost",
		"--no-literal-pathspecs", "stash", "push", "--include-untracked", "-m", "Cancelled "+executionID,
		"--", ".", ":(exclude).abiline")
	if err == nil {
		return nil
	}
	// Git stash can exit 1 after successfully creating the stash and resetting the
	// worktree, e.g. when the only change is a staged deletion of a file that still
	// exists on disk unmodified (the state left by `git rm --cached` on an untouched
	// file): git reports "No valid patches in input" but saves the stash and leaves no
	// file changes relative to HEAD. Treat a non-zero exit as spurious only when no file
	// changes remain, so the reset that follows can still restore the expected head.
	// The check ignores .abiline scratch entries: the stash pathspec (:(exclude).abiline)
	// leaves any staged scratch entry in the index, and reset --keep clears it next.
	if changed, verifyErr := w.hasFileChangesExcludingScratch(ctx); verifyErr == nil && !changed {
		return nil
	}
	return err
}

func (w Workspace) status(ctx context.Context, options ...string) ([]string, error) {
	args := append([]string{"status", "--porcelain=v1", "-z"}, options...)
	status, err := w.localGit(ctx, append(args, "--no-renames")...)
	if err != nil || status == "" {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(status, "\x00"), "\x00"), nil
}

func (w Workspace) localGit(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd, err := w.localCommand(ctx, args...)
	if err != nil {
		return "", err
	}
	for len(args) > 2 && args[0] == "-c" {
		args = args[2:]
	}
	return gitOutput(ctx, cmd, args[0])
}

func (w Workspace) localCommand(ctx context.Context, args ...string) (*exec.Cmd, error) {
	options := []string{"--no-replace-objects", "--literal-pathspecs", "-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false"}
	cmd, err := w.command(ctx, nil, w.GitCommand, append(options, args...)...)
	if err != nil {
		return nil, err
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
	return cmd, nil
}

func (w Workspace) bareGit(ctx context.Context, args ...string) (string, error) {
	return controllerGit(ctx, w.Repository, nil, args...)
}

func controllerGit(ctx context.Context, directory string, auth *gitAuth, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return gitOutput(ctx, controllerCommand(ctx, directory, auth, args...), args[0])
}

func controllerCommand(ctx context.Context, directory string, auth *gitAuth, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-replace-objects", "-c", "core.hooksPath=/dev/null",
		"-c", "credential.helper=", "-c", "http.followRedirects=false"}, args...)...)
	cmd.Dir = directory
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0"}
	if auth != nil && auth.token != "" && auth.base != "" {
		token := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + auth.token))
		cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http."+auth.base+"/.extraHeader",
			"GIT_CONFIG_VALUE_0=Authorization: Basic "+token)
	}
	return cmd
}

func gitOutput(ctx context.Context, cmd *exec.Cmd, operation string) (string, error) {
	superviseProcess(cmd)
	output := &boundedOutput{limit: 1 << 20}
	cmd.Stdout = output
	err := RunWithWatchdog(cmd)
	if output.truncated {
		return "", errors.Join(fmt.Errorf("%w: %s: %w", errGitCommand, operation, ErrGitOutputLimit), verifyInactive(ctx, cmd))
	}
	if err := verifyInactive(ctx, cmd); err != nil {
		return "", err
	}
	value := strings.TrimSuffix(string(output.data), "\n")
	if err != nil {
		return value, errors.Join(fmt.Errorf("%w: %s: %w", errGitCommand, operation, err), ctx.Err())
	}
	return value, nil
}

type boundedOutput struct {
	data      []byte
	limit     int
	truncated bool
}

func (b *boundedOutput) Write(value []byte) (int, error) {
	size := min(len(value), b.limit-len(b.data))
	b.data = append(b.data, value[:size]...)
	b.truncated = b.truncated || size != len(value)
	return len(value), nil
}
