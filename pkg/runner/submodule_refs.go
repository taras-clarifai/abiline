package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// RefreshSubmoduleRefs imports remote branches without moving any checkout or changing the index.
func (w Workspace) RefreshSubmoduleRefs(ctx context.Context, pat string) error {
	if !w.Submodules {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	modules, err := w.bareGit(ctx, "ls-tree", "--name-only", w.Expected, "--", ".gitmodules")
	if err != nil || modules == "" {
		return err
	}
	w.debug(ctx, "refreshing submodule branches")
	cache := w.submoduleCache()
	if err := w.fetchSubmoduleRefs(ctx, cache, pat); err != nil {
		return err
	}
	return w.importSubmoduleBranches(ctx, cache)
}

func (w Workspace) importSubmoduleBranches(ctx context.Context, cache string) error {
	pins, err := controllerPins(ctx, cache)
	if err != nil {
		return err
	}
	for _, pin := range pins {
		if err := w.importSubmoduleRefs(ctx, cache, pin); err != nil {
			return err
		}
	}
	return nil
}

func (w Workspace) submoduleCache() string {
	return filepath.Join(w.Repository, "submodule-refs")
}

// Keep the verified checkout from synchronization or publication for the next refresh.
func (w Workspace) cacheSubmoduleRefs(stage string) error {
	if stage == "" {
		return nil
	}
	cache := w.submoduleCache()
	// Move the existing cache aside before replacing it so a crash leaves either the
	// old or the new cache, not a partially deleted directory.
	stale := cache + ".old"
	_ = os.RemoveAll(stale)
	if _, err := os.Lstat(cache); err == nil {
		if err := os.Rename(cache, stale); err != nil {
			return err
		}
	}
	if err := os.Rename(stage, cache); err != nil {
		_ = os.Rename(stale, cache)
		return err
	}
	return os.RemoveAll(stale)
}

// Keep authenticated Git in a private checkout of the verified commit. Never use remotes from the writable workspace.
func (w Workspace) fetchSubmoduleRefs(ctx context.Context, cache, pat string) error {
	info, err := os.Lstat(cache)
	if errors.Is(err, os.ErrNotExist) {
		return w.buildSubmoduleCache(ctx, pat)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return w.buildSubmoduleCache(ctx, pat)
	}
	head, err := controllerGit(ctx, cache, nil, "rev-parse", "HEAD")
	if err != nil {
		if errors.Is(err, ErrProcessActive) {
			return err
		}
		return w.buildSubmoduleCache(ctx, pat)
	}
	pinsChanged, configChanged, err := w.submoduleChanges(ctx, head, w.Expected, false)
	if err != nil {
		if errors.Is(err, ErrProcessActive) {
			return err
		}
		return w.buildSubmoduleCache(ctx, pat)
	}
	if pinsChanged || configChanged {
		return w.buildSubmoduleCache(ctx, pat)
	}
	return w.remoteSubmodules(ctx, cache, pat, "foreach", "--quiet", "--recursive",
		`git fetch --prune --no-tags --no-recurse-submodules origin && git remote set-head origin --auto`)
}

func (w Workspace) buildSubmoduleCache(ctx context.Context, pat string) (result error) {
	var update submoduleUpdate
	defer func() { result = update.cleanup(result) }()
	if err := w.stageParent(ctx, w.Expected, &update); err != nil {
		return err
	}
	if err := w.cloneSubmoduleRefs(ctx, update.stage, pat); err != nil {
		return errors.Join(ErrSubmodules, err)
	}
	return w.cacheSubmoduleRefs(update.stage)
}

// Clone advertised branches without asking the server for historical pins. A missing pin may
// still be needed to discover nested repositories at the verified revision.
func (w Workspace) cloneSubmoduleRefs(ctx context.Context, stage, pat string) error {
	for {
		err := w.checkoutSubmodules(ctx, stage, pat, "--no-fetch")
		if err == nil || ctx.Err() != nil || errors.Is(err, ErrProcessActive) {
			return err
		}
		missing, listErr := controllerGit(ctx, stage, nil, "submodule", "foreach", "--quiet", "--recursive", `
			type=$(printf '%s\n' "$sha1" | git cat-file --batch-check='%(objecttype)') || exit 1
			if test "$type" = "$sha1 missing"; then printf '%s\0%s\0' "$displaypath" "$sha1"; fi`)
		if listErr != nil || missing == "" {
			return errors.Join(err, listErr)
		}
		pins, parseErr := parsePins(missing)
		if parseErr != nil {
			return parseErr
		}
		for _, pin := range pins {
			if err := w.recoverSubmodulePin(ctx, stage, pin); err != nil {
				return err
			}
		}
	}
}

// Accept only the snapshot named by the controller's gitlink. Never use this fallback
// to verify an incoming or outgoing change, which must be fetchable upstream.
func (w Workspace) recoverSubmodulePin(ctx context.Context, stage string, pin submodulePin) error {
	export, err := w.localCommand(ctx, "-C", pin.path, "pack-objects", "--stdout", "--revs")
	if err != nil {
		return err
	}
	export.Stdin = strings.NewReader("--shallow " + pin.sha + "\n" + pin.sha + "\n")
	source := filepath.Join(stage, pin.path)
	importer := controllerCommand(ctx, source, nil, "index-pack", "--fsck-objects", "--max-input-size="+strconv.Itoa(64<<20), "--stdin")
	if err := transferPack(ctx, export, importer); err != nil {
		return err
	}
	dir, err := controllerGit(ctx, source, nil, "rev-parse", "--absolute-git-dir", "--verify", pin.sha+"^{commit}")
	if err != nil {
		return err
	}
	gitDir, sha, _ := strings.Cut(dir, "\n")
	if sha != pin.sha || !strings.HasPrefix(gitDir, stage+"/") {
		return ErrSubmodules
	}
	return os.WriteFile(filepath.Join(gitDir, "shallow"), []byte(pin.sha+"\n"), 0600)
}

const (
	originPrefix = "refs/remotes/origin/"
	originHead   = originPrefix + "HEAD"
)

func originRefs(output string) (map[string]string, error) {
	refs := make(map[string]string)
	for line := range strings.Lines(output) {
		name, value, ok := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		if !ok || !strings.HasPrefix(name, originPrefix) || strings.ContainsRune(name, 0) {
			return nil, ErrSubmodules
		}
		refs[name] = value
	}
	return refs, nil
}

type originChanges struct {
	tips, previous       []string
	prune, updates, head string
}

func compareOriginRefs(local, remote string) (originChanges, error) {
	var changes originChanges
	want, err := originRefs(remote)
	if err != nil {
		return changes, err
	}
	have, err := originRefs(local)
	if err != nil {
		return changes, err
	}
	target := want[originHead]
	if target != "" && (!strings.HasPrefix(target, originPrefix) || !shaPattern.MatchString(want[target])) {
		return changes, ErrSubmodules
	}
	if target != have[originHead] {
		changes.head = target
	}
	var prune, updates strings.Builder
	for name, sha := range want {
		if name == originHead {
			continue
		}
		if !shaPattern.MatchString(sha) {
			return changes, ErrSubmodules
		}
		if have[name] != sha {
			changes.tips = append(changes.tips, sha)
			updates.WriteString("update " + name + " " + sha + "\n")
		}
	}
	for name, sha := range have {
		if shaPattern.MatchString(sha) {
			changes.previous = append(changes.previous, sha)
		}
		if _, ok := want[name]; !ok {
			prune.WriteString("delete " + name + "\n")
		}
	}
	changes.prune, changes.updates = prune.String(), updates.String()
	return changes, nil
}

func (changes originChanges) packRevisions(ctx context.Context, source, pin string, shallow bool) (string, error) {
	// Only exclude commits still available after a force push or cache rebuild.
	previous := append(changes.previous, pin)
	cmd := controllerCommand(ctx, source, nil, "cat-file", "--batch-check=%(objectname) %(objecttype)")
	cmd.Stdin = strings.NewReader(strings.Join(previous, "\n") + "\n")
	objects, err := gitOutput(ctx, cmd, "cat-file")
	if err != nil {
		return "", err
	}
	var revisions strings.Builder
	for line := range strings.SplitSeq(objects, "\n") {
		sha, commit := strings.CutSuffix(line, " commit")
		if !commit || !shaPattern.MatchString(sha) {
			continue
		}
		// A shallow checkout has each tip's tree but may lack its ancestors.
		if shallow {
			revisions.WriteString("--shallow " + sha + "\n")
		}
		revisions.WriteString("^" + sha + "\n")
	}
	revisions.WriteString(strings.Join(changes.tips, "\n"))
	return revisions.String(), nil
}

func (w Workspace) importSubmoduleRefs(ctx context.Context, cache string, pin submodulePin) error {
	source := filepath.Join(cache, pin.path)
	identity, err := w.localGit(ctx, "-C", pin.path, "rev-parse", "--is-shallow-repository", "--show-toplevel")
	shallow, root, _ := strings.Cut(identity, "\n")
	if err != nil || root != filepath.Join(w.Path, pin.path) {
		return errors.Join(ErrSubmodules, err)
	}
	args := []string{"for-each-ref", "--format=%(refname) %(if)%(symref)%(then)%(symref)%(else)%(objectname)%(end)", originPrefix}
	remote, err := controllerGit(ctx, source, nil, args...)
	if err != nil {
		return err
	}
	local, err := w.localGit(ctx, append([]string{"-C", pin.path}, args...)...)
	if err != nil || local == remote {
		return err
	}
	changes, err := compareOriginRefs(local, remote)
	if err != nil {
		return err
	}
	if len(changes.tips) != 0 {
		revisions, err := changes.packRevisions(ctx, source, pin.sha, shallow == "true")
		if err != nil {
			return err
		}
		if err := w.importHead(ctx, source, pin.path, revisions); err != nil {
			return err
		}
	}
	return w.updateOriginRefs(ctx, pin.path, changes)
}

func (w Workspace) updateOriginRefs(ctx context.Context, path string, changes originChanges) error {
	// Prune first so a branch can be replaced by a directory of branches (or vice versa).
	for _, batch := range []string{changes.prune, changes.updates} {
		if batch == "" {
			continue
		}
		cmd, err := w.localCommand(ctx, "-C", path, "update-ref", "--no-deref", "--stdin")
		if err != nil {
			return err
		}
		cmd.Stdin = strings.NewReader(batch)
		if err := runSupervised(ctx, cmd); err != nil {
			return err
		}
	}
	if changes.head == "" {
		return nil
	}
	_, err := w.localGit(ctx, "-C", path, "symbolic-ref", originHead, changes.head)
	return err
}
