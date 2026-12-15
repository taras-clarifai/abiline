package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

var (
	ErrRemoteChanged = errors.New("publication destination changed")
	ErrPushRejected  = errors.New("Git rejected publication")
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
	value, err := controllerGit(ctx, w.Repository, pat, "ls-remote", "--refs", w.Remote, ref)
	if err != nil || value == "" {
		return value, err
	}
	parts := strings.Fields(value)
	if len(parts) != 2 || parts[1] != ref || !shaPattern.MatchString(parts[0]) {
		return "", ErrRemoteChanged
	}
	return parts[0], nil
}

func (w Workspace) Push(ctx context.Context, pat, execution, candidate, expected string) error {
	pinned, err := controllerGit(ctx, w.Repository, "", "rev-parse", "--verify", "refs/abiline/candidates/"+execution)
	if err != nil || pinned != candidate || !shaPattern.MatchString(candidate) {
		return errors.Join(ErrWorkspaceIdentity, err)
	}
	actual, err := w.RemoteHead(ctx, pat)
	if err != nil || actual == candidate {
		return err
	}
	if actual != expected {
		return ErrRemoteChanged
	}
	if expected != "" {
		if _, err := controllerGit(ctx, w.Repository, "", "merge-base", "--is-ancestor", expected, candidate); err != nil {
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
	cmd := controllerCommand(ctx, w.Repository, pat, "-c", "core.hooksPath="+hooks, "push", "--porcelain", "--no-follow-tags",
		"--recurse-submodules=no", w.Remote, candidate+":"+ref)
	cmd.Env = append(cmd.Env, "ABILINE_CANDIDATE="+candidate, "ABILINE_PUSH_REF="+ref, "ABILINE_EXPECTED="+expected)
	output, pushErr := gitOutput(ctx, cmd)
	if errors.Is(pushErr, ErrProcessActive) {
		return pushErr
	}
	after, err := w.RemoteHead(ctx, pat)
	if err != nil {
		return err
	}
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
			return ErrPushRejected
		}
	}
	return errGitCommand
}
