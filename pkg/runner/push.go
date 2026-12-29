package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var (
	ErrRemoteChanged = errors.New("publication destination changed")
	ErrPushRejected  = errors.New("Git push rejected")
)

const guardPush = `#!/bin/sh
set -eu
IFS=' ' read -r local source ref old || exit 1
[ "$source" = "$ABILINE_CANDIDATE" ] &&
[ "$ref" = "$ABILINE_PUSH_REF" ] &&
[ "$old" = "$ABILINE_EXPECTED" ] &&
! IFS=' ' read -r extra
`

func (w Workspace) RemoteHead(ctx context.Context, pat string) (string, error) {
	ref := "refs/heads/" + w.Branch
	value, err := w.remoteGit(ctx, "/", pat, "ls-remote", "--refs", w.Remote, ref)
	if err != nil || value == "" {
		return value, err
	}
	parts := strings.Fields(value)
	if len(parts) != 2 || parts[1] != ref || !shaPattern.MatchString(parts[0]) {
		return "", ErrRemoteChanged
	}
	return parts[0], nil
}

func (w Workspace) verifyCandidate(ctx context.Context, execution, candidate string) error {
	pinned, err := w.bareGit(ctx, "rev-parse", "--verify", "refs/abiline/candidates/"+execution)
	if err != nil || pinned != candidate || !shaPattern.MatchString(candidate) {
		return errors.Join(ErrWorkspaceIdentity, err)
	}
	return nil
}

func (w Workspace) conflictRef(ctx context.Context, execution string) (string, string, error) {
	ref := "refs/abiline/unpublished/" + execution
	saved, err := w.localGit(ctx, "for-each-ref", "--format=%(refname) %(symref)%(objectname)", ref)
	// A symbolic ref or a child ref must not match the candidate.
	return ref, strings.TrimPrefix(saved, ref+" "), err
}

// SavedConflict only offers the original candidate after a fast-forward from the same baseline.
func (w Workspace) SavedConflict(ctx context.Context, execution, candidate, baseline, head string) (string, error) {
	ref, saved, err := w.conflictRef(ctx, execution)
	if err != nil || saved != candidate {
		return "", err
	}
	if err := w.verifyCandidate(ctx, execution, candidate); err != nil {
		return "", err
	}
	base, err := w.bareGit(ctx, "merge-base", "--all", candidate, head)
	if err != nil || base != baseline {
		return "", err
	}
	return ref, nil
}

// SaveConflict keeps the exact validated candidate available to the next run. Never move a dirty checkout.
func (w Workspace) SaveConflict(ctx context.Context, execution, candidate string) (string, error) {
	if err := w.verifyCandidate(ctx, execution, candidate); err != nil {
		return "", err
	}
	head, err := w.verifiedHead(ctx)
	if err != nil {
		return "", err
	}
	if err := w.verifyPublishedTree(ctx); err != nil {
		return "", err
	}
	ref, saved, err := w.conflictRef(ctx, execution)
	if err != nil || saved != "" && saved != candidate {
		return "", errors.Join(ErrWorkspaceIdentity, err)
	}
	// A previous attempt may have restored the checkout before the outcome was recorded.
	if saved == candidate && head == w.Expected {
		if err := w.restoreConflictPins(ctx, candidate); err != nil {
			return ref, err
		}
		_, err = w.ReuseHead(ctx)
		return ref, err
	}
	changed, err := w.hasFileChanges(ctx)
	if err != nil || changed || head != candidate {
		return "", errors.Join(ErrUnpublishedWorkspace, err)
	}
	if saved == "" {
		if _, err := w.localGit(ctx, "update-ref", "--no-deref", ref, candidate, strings.Repeat("0", 40)); err != nil {
			return "", err
		}
	}
	if _, err := w.checkIgnoredDiff(ctx, candidate); err != nil {
		return ref, err
	}
	if err := w.checkoutBranchAt(ctx, w.Expected); err != nil {
		return "", err
	}
	if err := w.restoreConflictPins(ctx, candidate); err != nil {
		return "", err
	}
	_, err = w.ReuseHead(ctx)
	return ref, err
}

func (w Workspace) restoreConflictPins(ctx context.Context, candidate string) error {
	cause := w.restoreSubmodulePins(ctx)
	if cause == nil {
		return nil
	}
	// If the original pins cannot be restored, return to the clean candidate checkout.
	fallbackErr := w.checkoutBranchAt(ctx, candidate)
	if fallbackErr == nil {
		fallbackErr = w.restoreSubmodulePins(ctx)
	}
	return errors.Join(ErrSubmodules, cause, fallbackErr)
}

func (w Workspace) Push(ctx context.Context, pat, execution, candidate, expected string) error {
	if err := w.verifyCandidate(ctx, execution, candidate); err != nil {
		return err
	}
	return w.push(ctx, pat, candidate, expected)
}

func (w Workspace) push(ctx context.Context, pat, candidate, expected string) error {
	actual, err := w.RemoteHead(ctx, pat)
	if err != nil {
		return err
	}
	w.debug(ctx, "checked remote before push", "remote_sha", actual, "expected_sha", expected, "candidate_sha", candidate)
	if actual == candidate {
		return nil
	}
	if actual != expected {
		return ErrRemoteChanged
	}
	if expected != "" {
		if _, err := w.bareGit(ctx, "merge-base", "--is-ancestor", expected, candidate); err != nil {
			return errors.Join(ErrRemoteChanged, err)
		}
	} else {
		expected = strings.Repeat("0", 40)
	}
	hooks, err := os.MkdirTemp(w.Repository, "push-hooks-")
	if err != nil {
		return err
	}
	hook := filepath.Join(hooks, "pre-push")
	defer os.Remove(hooks)
	defer os.Remove(hook)
	if err := os.WriteFile(hook, []byte(guardPush), 0700); err != nil {
		return err
	}
	ref := "refs/heads/" + w.Branch
	auth, err := w.auth(ctx, pat)
	if err != nil {
		return err
	}
	cmd := controllerCommand(ctx, w.Repository, auth, "-c", "core.hooksPath="+hooks, "push", "--porcelain", "--no-follow-tags",
		"--recurse-submodules=no", w.Remote, candidate+":"+ref)
	cmd.Env = append(cmd.Env, "ABILINE_CANDIDATE="+candidate, "ABILINE_PUSH_REF="+ref, "ABILINE_EXPECTED="+expected)
	diagnostics := &boundedOutput{limit: 32 << 10}
	cmd.Stderr = diagnostics
	output, pushErr := gitOutput(ctx, cmd, "push")
	if errors.Is(pushErr, ErrProcessActive) {
		return pushErr
	}
	after, err := w.RemoteHead(ctx, pat)
	if err != nil {
		return err
	}
	w.debug(ctx, "checked remote after push", "remote_sha", after, "candidate_sha", candidate, "exit_code", cmd.ProcessState.ExitCode())
	if after == candidate {
		return nil
	}
	if after != actual {
		return ErrRemoteChanged
	}
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) == 3 && fields[0] == "!" &&
			(strings.HasPrefix(fields[2], "[rejected]") || strings.HasPrefix(fields[2], "[remote rejected]")) {
			return pushRejection(fields[2], string(diagnostics.data))
		}
	}
	if pushErr != nil {
		return pushErr
	}
	return errGitCommand
}

// Remote hooks can echo credentials, paths and source text. Only report known reasons.
func pushRejection(status, stderr string) error {
	detail := strings.ToLower(status + "\n" + stderr)
	for _, reason := range []struct{ match, message string }{
		{"create or update workflow", "updating GitHub Actions workflows requires Workflows write permission"},
		{"gh001:", "GitHub file size limit exceeded (GH001)"},
		{"gh006:", "protected branch update failed (GH006)"},
		{"gh007:", "commit exposes a private email address (GH007)"},
		{"push cannot contain secrets", "GitHub push protection detected a secret"},
		{"commits must have verified signatures", "verified commit signatures required"},
		{"gh013:", "repository rule violation (GH013)"},
		{"non-fast-forward", "non-fast-forward update"},
		{"fetch first", "remote changes must be fetched first"},
		{"pre-receive hook declined", "remote pre-receive hook declined"},
		{"[remote rejected]", "remote refused the branch update"},
	} {
		if strings.Contains(detail, reason.match) {
			return fmt.Errorf("%w: %s", ErrPushRejected, reason.message)
		}
	}
	return ErrPushRejected
}
