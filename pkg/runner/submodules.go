package runner

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

var (
	ErrSubmodules       = errors.New("Could not verify the pinned submodules. Check the submodule URLs, commits and repository access.")
	ErrSubmoduleRemoval = errors.New("Removing or moving a submodule requires manual workspace reconciliation.")
	ErrDirtySubmodule   = errors.New("A submodule has uncommitted changes. Commit or stash them inside the submodule first.")
	ErrPinUnavailable   = errors.New("Could not fetch a changed submodule pin. Publish the submodule commit first and check repository access.")
	ErrPinConfig        = errors.New("Update existing submodule pins separately from changes to .gitmodules or new submodules.")
)

func (w Workspace) checkoutSubmodules(ctx context.Context, path, pat string) error {
	base, err := url.Parse(w.GitBase)
	if err != nil {
		return err
	}
	_, err = controllerGit(ctx, path, w.auth(pat), "-c", "protocol.allow=never", "-c", "protocol.https.allow=always",
		"-c", "url."+w.GitBase+"/.insteadOf=git@"+base.Hostname()+":", "submodule", "update", "--init", "--recursive", "--checkout")
	return err
}

type submoduleUpdate struct {
	stage string
	pins  []submodulePin
}

func (u submoduleUpdate) cleanup(err error) error {
	if u.stage == "" || errors.Is(err, ErrProcessActive) {
		return err
	}
	return errors.Join(err, os.RemoveAll(u.stage))
}

func (w Workspace) pinChanges(ctx context.Context, base, head string, outgoing bool) (bool, error) {
	diff, err := w.bareGit(ctx, "diff", "--raw", "--no-renames", "--ignore-submodules=none", base, head)
	if err != nil {
		return false, err
	}
	var changed, config bool
	for line := range strings.SplitSeq(diff, "\n") {
		config = config || strings.HasSuffix(line, "\t.gitmodules")
		oldMode, rest, _ := strings.Cut(line, " ")
		newMode, _, _ := strings.Cut(rest, " ")
		if oldMode != ":160000" && newMode != "160000" {
			continue
		}
		if outgoing && newMode != "160000" {
			return false, ErrSubmoduleRemoval
		}
		if outgoing && oldMode != ":160000" {
			return false, ErrPinConfig
		}
		changed = true
	}
	if outgoing && changed && config {
		return false, ErrPinConfig
	}
	return changed, nil
}

// Only a fresh controller checkout may use the PAT. Never trust a reused workspace's Git configuration.
func (w Workspace) stageSubmodules(ctx context.Context, pat, head string, update *submoduleUpdate) error {
	if !w.Submodules {
		return nil
	}
	changed, err := w.pinChanges(ctx, w.Expected, head, false)
	if err != nil || !changed {
		return err
	}
	if err := w.fetchPins(ctx, pat, head, update); err != nil {
		return err
	}
	update.pins, err = w.changedPins(ctx, update.stage)
	return err
}

func (w Workspace) verifyOutgoingPins(ctx context.Context, pat, base, head string) (result error) {
	changed, err := w.pinChanges(ctx, base, head, true)
	if err != nil || !changed {
		return err
	}
	var update submoduleUpdate
	defer func() {
		result = update.cleanup(result)
	}()
	if err := w.fetchPins(ctx, pat, head, &update); err != nil {
		return errors.Join(ErrPinUnavailable, err)
	}
	return nil
}

func (w Workspace) fetchPins(ctx context.Context, pat, head string, update *submoduleUpdate) error {
	stage, err := os.MkdirTemp(w.Repository, "submodules-")
	if err != nil {
		return err
	}
	update.stage = stage
	if err := setupCheckout(ctx, update.stage, [][]string{
		{"clone", "--shared", "--no-checkout", "--template=", w.Repository, "."},
		{"remote", "set-url", "origin", w.Remote},
		{"checkout", "--detach", head},
	}); err != nil {
		return err
	}
	if err := w.checkoutSubmodules(ctx, update.stage, pat); err != nil {
		return errors.Join(ErrSubmodules, err)
	}
	return nil
}

type submodulePin struct {
	path string
	sha  string
}

func parsePins(modules string) ([]submodulePin, error) {
	var pins []submodulePin
	for modules != "" {
		var path, pin string
		path, modules, _ = strings.Cut(modules, "\x00")
		pin, modules, _ = strings.Cut(modules, "\x00")
		if !filepath.IsLocal(path) || path == "." || filepath.Clean(path) != path || !shaPattern.MatchString(pin) {
			return nil, ErrSubmodules
		}
		pins = append(pins, submodulePin{
			path: path,
			sha:  pin,
		})
	}
	return pins, nil
}

func (w Workspace) changedPins(ctx context.Context, stage string) ([]submodulePin, error) {
	args := []string{"submodule", "foreach", "--quiet", "--recursive", `printf '%s\0%s\0' "$displaypath" "$sha1"`}
	local, err := w.localGit(ctx, args...)
	if err != nil {
		return nil, err
	}
	previous, err := parsePins(local)
	if err != nil {
		return nil, err
	}
	old := make(map[string]string, len(previous))
	for _, pin := range previous {
		old[pin.path] = pin.sha
	}
	incoming, err := controllerGit(ctx, stage, nil, args...)
	if err != nil {
		return nil, err
	}
	pins, err := parsePins(incoming)
	if err != nil {
		return nil, err
	}
	changed := pins[:0]
	for _, pin := range pins {
		previous := old[pin.path]
		delete(old, pin.path)
		if previous == "" {
			if _, err := os.Lstat(filepath.Join(w.Path, pin.path)); !errors.Is(err, os.ErrNotExist) {
				return nil, errors.Join(ErrUnpublishedWorkspace, err)
			}
		}
		if previous != pin.sha {
			changed = append(changed, pin)
		}
	}
	// Removing a populated submodule may strand ignored files or local history.
	if len(old) != 0 {
		return nil, ErrSubmoduleRemoval
	}
	return changed, nil
}

func (w Workspace) installSubmodules(ctx context.Context, update submoduleUpdate) error {
	if len(update.pins) == 0 {
		return nil
	}
	for _, pin := range update.pins {
		source := filepath.Join(update.stage, pin.path)
		if err := w.prepareSubmodule(ctx, source, pin.path); err != nil {
			return err
		}
		if err := w.importHead(ctx, source, pin.path, pin.sha); err != nil {
			return err
		}
		if _, err := w.localGit(ctx, "-C", pin.path, "checkout", "--detach", "--no-overwrite-ignore", "--no-recurse-submodules", pin.sha); err != nil {
			return err
		}
		if _, err := w.localGit(ctx, "-C", pin.path, "submodule", "init"); err != nil {
			return err
		}
	}
	_, err := w.localGit(ctx, "submodule", "init")
	return err
}

func (w Workspace) prepareSubmodule(ctx context.Context, source, path string) error {
	dest := filepath.Join(w.Path, path)
	if resolved, err := filepath.EvalSymlinks(dest); err != nil || resolved != dest {
		return ErrSubmodules
	}
	if _, err := os.Lstat(filepath.Join(dest, ".git")); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := w.localGit(ctx, "-C", path, "init", "--template="); err != nil {
		return err
	}
	remote, err := controllerGit(ctx, source, nil, "remote", "get-url", "origin")
	if err != nil {
		return err
	}
	_, err = w.localGit(ctx, "-C", path, "remote", "add", "origin", remote)
	return err
}

func (w Workspace) verifySubmodules(ctx context.Context) error {
	if !w.Submodules {
		return nil
	}
	status, err := w.localGit(ctx, "submodule", "status", "--recursive")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(status, "\n") {
		if line != "" && line[0] != ' ' {
			return ErrSubmodules
		}
	}
	return nil
}

// restoreSubmodulePins checks out the gitlink recorded in the superproject HEAD inside each submodule worktree.
// All required commits must be present locally already, so it never fetches from remote.
func (w Workspace) restoreSubmodulePins(ctx context.Context) error {
	if !w.Submodules {
		return nil
	}
	_, err := w.localGit(ctx, "submodule", "update", "--checkout", "--no-fetch", "--recursive")
	return err
}
