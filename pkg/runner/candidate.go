package runner

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// PublicationError contains only fixed guidance, safe to copy into comments and follow-up prompts.
type PublicationError struct {
	message string
}

func (e *PublicationError) Error() string { return e.message }
func (e *PublicationError) Unwrap() error { return ErrUnsafeChanges }

func blocked(reason string) *PublicationError {
	return &PublicationError{
		message: "Publication blocked: " + reason,
	}
}

const (
	maxObjectSize = 1 << 20
	maxTotalSize  = 64 << 20
	repairHistory = " Fix the affected unpublished commits while preserving other edits. A later commit alone will not remove the change from history."

	// Each historical lookup starts a separate Git process and walks the commit graph.
	// Even a small bundle can contain thousands of merges and exhaust the publication timeout.
	maxHistoricalMergeChecks = 64
)

type credentialMatch struct {
	pending *PublicationError
	history *PublicationError
}

var (
	ErrUnsafeChanges       = errors.New("publication blocked by unsafe changes")
	ErrConflictingIndex    = errors.New("Publication blocked: staged and unstaged changes conflict. Check `git status`, `git diff --cached` and `git diff` before staging the intended result.")
	ErrUnexpectedDirectory = errors.New("An unexpected directory or embedded repository was found. Preserve its contents and exclude it from the change.")

	errUnmerged        = blocked("the index has unresolved Git conflicts. Resolve them and stage the intended result.")
	errRestrictedPath  = blocked("a pending change touches a restricted path. Check for credential filenames, reserved scratch paths and line breaks in names.")
	errUnsupportedFile = blocked("a pending change includes a symlink or special file. Keep only regular files in the change.")
	errFileTooLarge    = blocked("a pending file exceeds 1 MiB. Reduce its size or exclude generated files from the change.")
	errHistoryPath     = blocked("an unpublished commit changes a restricted path. Check for credential filenames, reserved scratch paths and line breaks in names." + repairHistory)
	errMergeLimit      = blocked("more than " + strconv.Itoa(maxHistoricalMergeChecks) + " earlier base merges require verification. Preserve the edits and simplify the unpublished history before retrying.")
	errObjectTooLarge  = blocked("an outgoing Git object exceeds 1 MiB." + repairHistory)
	errObjectsTooLarge = blocked("outgoing Git objects exceed 64 MiB in total. Reduce the amount of data in unpublished history.")
	errBundleTooLarge  = blocked("the outgoing Git bundle exceeds 64 MiB. Reduce the amount of data in unpublished history.")

	protectedValue = &credentialMatch{
		pending: blocked("a pending file matches a protected value. Replace copied credentials or environment values with references."),
		history: blocked("an unpublished commit matches a protected value. Check filenames, file contents and commit metadata for credentials or environment values." + repairHistory),
	}
	privateKey = &credentialMatch{
		pending: blocked("a pending file contains a private key header. Keep private keys out of Git and use placeholders in examples."),
		history: blocked("an unpublished commit contains a private key header." + repairHistory),
	}
	literalNPMCredential = &credentialMatch{
		pending: blocked("a pending file contains a literal npm credential. Use an environment reference such as `${NPM_TOKEN}` instead."),
		history: blocked("an unpublished commit contains a literal npm credential. Use an environment reference instead." + repairHistory),
	}

	errCandidateStatus = errors.New("unexpected workspace status during publication")
	errCandidateFile   = errors.New("could not inspect a pending file")
	errObjectScan      = errors.New("could not inspect outgoing Git objects")
	errBundle          = errors.New("could not transfer the exact workspace commit")
	privateKeyHeader   = regexp.MustCompile(`-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY-----`)
	npmCredential      = regexp.MustCompile(`(?i)\b(?:_authToken|_auth|_password)[ \t]*=[ \t]*([^\r\n]*)`)
	environmentRef     = regexp.MustCompile(`^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)
)

func (w Workspace) Candidate(ctx context.Context, execution, pat string, secrets []string) (head string, changed bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := w.Verify(ctx); err != nil {
		return "", false, err
	}
	if err := w.commitChanges(ctx, secrets); err != nil {
		return "", false, err
	}
	head, err = w.localGit(ctx, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || !shaPattern.MatchString(head) {
		return "", false, errors.Join(ErrWorkspaceIdentity, err)
	}
	if head == w.Expected {
		return head, false, nil
	}
	w.debug(ctx, "importing workspace bundle", "candidate_sha", head)
	if err := w.importBundle(ctx, head); err != nil {
		return "", false, err
	}
	if err := w.checkOutgoing(ctx, head, pat, secrets); err != nil {
		return "", false, err
	}
	same, err := w.sameTree(ctx, w.Expected, head)
	if err != nil {
		return "", false, err
	}
	if _, err := w.bareGit(ctx, "update-ref", "refs/abiline/candidates/"+execution, head); err != nil {
		return "", false, err
	}
	return head, !same, nil
}

// DiscardHead abandons a tree-unchanged candidate commit (e.g. an agent's empty
// commit) by moving the workspace branch back to the expected head. Because the
// candidate tree is identical to the expected tree, no working-tree content is lost
// and untracked files are preserved. Leaving both expected_sha and published_sha
// unchanged keeps them aligned so that future branch synchronization is not rejected.
func (w Workspace) DiscardHead(ctx context.Context) error {
	_, err := w.localGit(ctx, "reset", "--keep", w.Expected)
	return err
}

func (w Workspace) candidateStatus(ctx context.Context, prefix ...string) (string, error) {
	args := append(prefix, "status", "--porcelain=v2", "-z", "--no-renames", "--untracked-files=all", "--ignore-submodules=none")
	return w.localGit(ctx, args...)
}

func (w Workspace) commitChanges(ctx context.Context, secrets []string) error {
	status, err := w.candidateStatus(ctx)
	if err != nil || status == "" {
		return err
	}
	root, err := os.OpenRoot(w.Path)
	if err != nil {
		return ErrWorkspaceIdentity
	}
	defer root.Close()
	paths, err := pathsToStage(ctx, root, status, secrets)
	if err != nil {
		return err
	}
	if len(paths) > 0 {
		w.debug(ctx, "staging workspace changes", "path_count", len(paths))
		if _, err := w.localGit(ctx, append([]string{"add", "-A", "--"}, paths...)...); err != nil {
			return err
		}
	}
	staged, err := w.localGit(ctx, "diff", "--cached", "--name-only", "-z", "--no-ext-diff", "--ignore-submodules=none")
	if err != nil || staged == "" {
		return err
	}
	w.debug(ctx, "committing staged changes")
	_, err = w.localGit(ctx, "-c", "user.name=Abiline", "-c", "user.email=abiline@localhost",
		"-c", "commit.gpgSign=false", "commit", "-m", "Apply task changes")
	return err
}

func pathsToStage(ctx context.Context, root *os.Root, status string, secrets []string) ([]string, error) {
	var unstaged []string
	seen := make(map[string]bool)
	for line := range strings.SplitSeq(strings.TrimSuffix(status, "\x00"), "\x00") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name, stage, pin, err := candidatePath(line)
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(line, "? ") && scratchPath(name) {
			continue
		}
		if unsafePath(name) {
			return nil, errRestrictedPath
		}
		if seen[name] {
			return nil, ErrConflictingIndex
		}
		seen[name] = true
		if err := checkLocalFile(root, name, pin, secrets); err != nil {
			return nil, err
		}
		if stage {
			unstaged = append(unstaged, name)
		}
	}
	return unstaged, nil
}

// Porcelain v2 reports HEAD/index/worktree modes and recursive submodule dirtiness.
func candidatePath(line string) (name string, stage, pin bool, err error) {
	if name, ok := strings.CutPrefix(line, "? "); ok {
		return name, true, false, nil
	}
	if strings.HasPrefix(line, "u ") {
		return "", false, false, errUnmerged
	}
	fields := strings.SplitN(line, " ", 9)
	if len(fields) != 9 || fields[0] != "1" || len(fields[1]) != 2 {
		return "", false, false, errCandidateStatus
	}
	xy, sub := fields[1], fields[2]
	stage = xy[1] != '.'
	pin = fields[3] == "160000"
	switch {
	case pin && (fields[4] != "160000" || fields[5] != "160000"):
		err = ErrSubmoduleRemoval
	case pin && sub != "SC.." && sub != "S...":
		err = ErrDirtySubmodule
	case stage && xy[0] != '.':
		err = ErrConflictingIndex
	case pin && xy != ".M" && xy != "M.":
		err = errCandidateStatus
	}
	return fields[8], stage, pin, err
}

func checkLocalFile(root *os.Root, name string, pin bool, secrets []string) error {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) && !pin {
		return nil
	}
	if err == nil && info.IsDir() {
		if !pin {
			return ErrUnexpectedDirectory
		}
		return nil
	}
	if err != nil || pin {
		return errCandidateFile
	}
	if !info.Mode().IsRegular() {
		return errUnsupportedFile
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errCandidateFile
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, maxObjectSize+1))
	if err != nil {
		return errCandidateFile
	}
	if len(content) > maxObjectSize {
		return errFileTooLarge
	}
	if match := matchCredential(string(content), secrets); match != nil {
		return match.pending
	}
	return nil
}

func (w Workspace) importBundle(ctx context.Context, head string) error {
	bundle, err := os.CreateTemp(w.Repository, "candidate-*.bundle")
	if err != nil {
		return errBundle
	}
	defer os.Remove(bundle.Name())
	cmd, err := w.localCommand(ctx, "bundle", "create", "-", "refs/heads/"+w.Branch, "^"+w.Expected)
	if err != nil {
		bundle.Close()
		return err
	}
	output := &boundedBundle{
		writer:    bundle,
		remaining: maxTotalSize,
	}
	cmd.Stdout = output
	superviseProcess(cmd)
	writeErr := RunWithWatchdog(cmd)
	if err := errors.Join(writeErr, bundle.Close()); err != nil {
		// A broken pipe can hide the writer's limit error behind Git's exit status.
		cause := errBundle
		if output.exceeded {
			cause = errBundleTooLarge
		}
		return errors.Join(cause, verifyInactive(ctx, cmd))
	}
	if err := verifyInactive(ctx, cmd); err != nil {
		return err
	}
	// Reduce peak memory before checkOutgoing can enforce object size limits.
	imported, err := w.bareGit(ctx, "-c", "core.bigFileThreshold=1m", "-c", "pack.threads=1",
		"bundle", "unbundle", bundle.Name())
	if err != nil || strings.Join(strings.Fields(imported), " ") != head+" refs/heads/"+w.Branch {
		return errors.Join(errBundle, err)
	}
	return nil
}

func (w Workspace) checkOutgoing(ctx context.Context, head, pat string, secrets []string) error {
	if _, err := w.bareGit(ctx, "merge-base", "--is-ancestor", w.Expected, head); err != nil {
		return err
	}
	base := w.Published
	recorded := base
	if base == "" {
		var err error
		base, err = w.baseCommit(ctx)
		if err != nil {
			return err
		}
		recorded = base
	}
	// An agent can merge a newer tip of the base branch (e.g. git fetch origin &&
	// git merge origin/main) without going through the server-mediated OfferHead flow.
	// That leaves the scan baseline stale, so the upstream commits land inside
	// base..head and are falsely attributed to the agent. Detect and verify the
	// merged tip the same way the mediated flow does before scanning.
	advanced, err := w.mergedBaseTip(ctx, head, pat, base)
	if err != nil {
		return err
	}
	base = advanced
	if base == head {
		return nil
	}
	// Outgoing commits are reachable from head but not from the verified merged
	// tip. For published (PR) tasks the recorded base is the published tip, which
	// diverges from upstream once the agent merges a newer base tip; excluding
	// both keeps already-published task commits out of the scan while still
	// excluding the upstream commits the agent merged. For unpublished tasks the
	// recorded base is an ancestor of the merged tip: excluding it too is
	// redundant, and doing so would let an "ours" merge drop upstream restricted
	// content undetected (the merge tree matches the feature parent, so a combined
	// diff omits the removed path). Keep the recorded base only when it still
	// contributes independent history, i.e. it is not an ancestor of the verified
	// tip.
	excludes := []string{base}
	if recorded != "" && recorded != base {
		if _, err := w.bareGit(ctx, "merge-base", "--is-ancestor", recorded, base); err != nil {
			excludes = append(excludes, recorded)
		}
	}
	names, err := w.outgoingPathsWithExcludes(ctx, head, excludes)
	if err != nil {
		return err
	}
	workflowChanges := false
	for name := range strings.SplitSeq(names, "\x00") {
		if name == "" {
			continue
		}
		if unsafePath(name) {
			return errHistoryPath
		}
		if containsSecret(name, secrets) {
			return protectedValue.history
		}
		workflowChanges = workflowChanges || strings.HasPrefix(name, ".github/workflows/")
	}
	w.debug(ctx, "scanning outgoing Git objects", "workflow_changes", workflowChanges, "candidate_sha", head)
	objectArgs := []string{"rev-list", "--objects", "--no-object-names", head}
	for _, exclude := range excludes {
		objectArgs = append(objectArgs, "^"+exclude)
	}
	objects, err := w.bareGit(ctx, objectArgs...)
	if err != nil {
		return err
	}
	if err := w.scanOutgoingObjects(ctx, objects, secrets); err != nil {
		return err
	}
	return w.verifyOutgoingPins(ctx, pat, base, head)
}

// mergedBaseTip detects when the agent merged a newer tip of the base branch
// that the server has not yet recorded. It fetches the current base branch head,
// computes the merge base of that tip and the candidate head (the tip the agent
// actually merged, even if upstream has since advanced), and verifies it is a
// downstream advance of the recorded base. For published (PR) tasks whose
// Expected commits are absent from the upstream branch, the divergence point of
// the recorded base and the upstream tip is used instead of a direct ancestry
// check against Expected. It returns the verified tip as the scan base, mirroring
// the server-mediated OfferHead flow. If the remote cannot be reached, the
// verification fails, or the agent did not merge a newer base tip, it returns the
// recorded base unchanged.
func (w Workspace) mergedBaseTip(ctx context.Context, head, pat, base string) (string, error) {
	branch := w.upstreamBranch()
	ref := "refs/abiline/base-remote"
	// Bound only the optional upstream fetch so a stalled remote still leaves the
	// recorded-base scan time to run within the Candidate deadline. The remaining
	// verification uses the parent context. A fetch that exceeds the bound falls
	// back to the recorded base, which can add upstream commits to the scan but
	// still fails closed.
	fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := w.remoteGit(fetchCtx, w.Repository, pat, "fetch", "--no-tags", "--no-recurse-submodules",
		w.Remote, "+refs/heads/"+branch+":"+ref); err != nil {
		return base, nil
	}
	remoteBase, err := w.bareGit(ctx, "rev-parse", "--verify", ref+"^{commit}")
	_, _ = w.bareGit(ctx, "update-ref", "-d", ref)
	if err != nil || !shaPattern.MatchString(remoteBase) {
		return base, nil
	}
	if remoteBase == base || remoteBase == w.Expected {
		return base, nil
	}
	// Use the merge base of the remote tip and head rather than remoteBase
	// directly: if upstream advanced after the agent merged it, remoteBase is no
	// longer an ancestor of head, but the merge base is the tip the agent
	// actually merged. Multiple merge bases print several lines, which
	// shaPattern rejects.
	mergeBase, err := w.bareGit(ctx, "merge-base", "--all", remoteBase, head)
	if err != nil || !shaPattern.MatchString(mergeBase) {
		return base, nil
	}
	if mergeBase == base || mergeBase == w.Expected {
		return base, nil
	}
	// Verify mergeBase is a legitimate downstream advance of the recorded base.
	// For unpublished tasks, base (refs/abiline/base) is on the upstream branch.
	// For published (PR) tasks, base is the published task tip whose own commits
	// are absent from the upstream branch, so w.Expected cannot be tested against
	// the upstream tip directly. The divergence point merge-base(base, remoteBase)
	// is the common ancestor of the recorded base and the upstream tip; mergeBase
	// must be strictly downstream of it, confirming the agent merged a newer
	// upstream tip rather than sharing only the branch point.
	divergence, err := w.bareGit(ctx, "merge-base", "--all", base, remoteBase)
	if err != nil || !shaPattern.MatchString(divergence) {
		return base, nil
	}
	if mergeBase == divergence {
		return base, nil
	}
	if _, err := w.bareGit(ctx, "merge-base", "--is-ancestor", divergence, mergeBase); err != nil {
		return base, nil
	}
	w.debug(ctx, "agent merged an unrecorded base tip", "merge_base", mergeBase, "recorded_base", base)
	return mergeBase, nil
}

func (w Workspace) outgoingPaths(ctx context.Context, revision, base string) (string, error) {
	input, err := historyDiffInput(ctx, w.bareGit, revision, base)
	if err != nil {
		return "", err
	}
	return w.diffTreeStdin(ctx, historyDiffArgs(), input)
}

// outgoingPathsWithExcludes scans commits reachable from head but not from any of
// bases. It is the multi-base form of outgoingPaths used by checkOutgoing when the
// agent merged a newer base tip on a published (PR) task: the recorded published tip
// and the verified upstream tip are both excluded so neither side's content is
// attributed to the agent. A merge that combines two already-verified histories is
// diffed against every verified parent with --cc so only paths differing from all of
// them (genuine merge edits) are reported.
func (w Workspace) outgoingPathsWithExcludes(ctx context.Context, head string, bases []string) (string, error) {
	revArgs := []string{head}
	for _, b := range bases {
		revArgs = append(revArgs, "^"+b)
	}
	input, cc, err := historyDiffInputCore(ctx, w.bareGit, revArgs, bases)
	if err != nil {
		return "", err
	}
	paths, err := w.diffTreeStdin(ctx, historyDiffArgs(), input)
	if err != nil {
		return "", err
	}
	if cc != "" {
		ccPaths, err := w.diffTreeStdin(ctx, historyDiffArgsCC(), cc)
		if err != nil {
			return "", err
		}
		// --cc omits paths matching any verified parent, which hides restricted
		// content a merge dropped or left stale relative to a verified parent.
		// Compare each such merge against the verified parents' common ancestor so
		// a clean upstream deletion is not blamed on the agent, while a deletion of
		// shared content, a discarded upstream addition, or a stale -s ours rollback
		// of a restricted file is still reported.
		mergePaths, err := w.ccMergeAgentPaths(ctx, cc)
		if err != nil {
			return "", err
		}
		for _, extra := range []string{mergePaths, ccPaths} {
			switch {
			case paths == "":
				paths = extra
			case extra != "":
				paths += "\x00" + extra
			}
		}
	}
	return paths, nil
}

func (w Workspace) diffTreeStdin(ctx context.Context, args []string, input string) (string, error) {
	cmd := controllerCommand(ctx, w.Repository, nil, args...)
	cmd.Stdin = strings.NewReader(input)
	return gitOutput(ctx, cmd, "diff-tree")
}

func historyDiffArgs() []string {
	return []string{"diff-tree", "--stdin", "--root", "-r", "-m", "--no-commit-id", "--no-renames", "--no-ext-diff",
		"--ignore-submodules=none", "--name-only", "-z"}
}

func historyDiffArgsCC() []string {
	return []string{"diff-tree", "--stdin", "--root", "-r", "--cc", "--no-commit-id", "--no-renames", "--no-ext-diff",
		"--ignore-submodules=none", "--name-only", "-z"}
}

// ccMergeAgentPaths reports restricted-path changes an agent can hide inside a
// merge of two or more verified histories. --cc omits any path matching a verified
// parent, so it misses paths the merge dropped from one parent when another parent
// never had it, and paths the merge left at an older version while a verified parent
// advanced it. Comparing the merge against the verified parents' common ancestor
// distinguishes a clean upstream deletion (which must not block publication) from
// content the agent deleted, an upstream addition the agent discarded, and a stale
// -s ours rollback of a restricted file (which must).
func (w Workspace) ccMergeAgentPaths(ctx context.Context, cc string) (string, error) {
	var reported []string
	for line := range strings.SplitSeq(cc, "\n") {
		ids := strings.Fields(line)
		if len(ids) < 3 { // merge commit and at least two verified parents
			continue
		}
		merge, parents := ids[0], ids[1:]
		mb, err := w.bareGit(ctx, append([]string{"merge-base"}, parents...)...)
		if err != nil || !shaPattern.MatchString(mb) {
			return "", errObjectScan
		}
		mergeNS, err := w.ccAncestorNameStatus(ctx, mb, merge)
		if err != nil {
			return "", err
		}
		parentDeleted := make(map[string]bool)
		parentModified := make(map[string]bool)
		parentAdded := make(map[string]bool)
		for _, parent := range parents {
			ns, err := w.ccAncestorNameStatus(ctx, mb, parent)
			if err != nil {
				return "", err
			}
			for p := range ns.deleted {
				parentDeleted[p] = true
			}
			for p := range ns.modified {
				parentModified[p] = true
			}
			for p := range ns.added {
				parentAdded[p] = true
			}
		}
		// A path the merge deleted from the common ancestor is a clean upstream
		// deletion when a verified parent also deleted it; otherwise the agent
		// removed shared content.
		for path := range mergeNS.deleted {
			if !parentDeleted[path] {
				reported = append(reported, path)
			}
		}
		// A path a verified parent added but the merge lacks was discarded by the
		// agent (e.g. a -s ours merge dropping upstream content).
		for path := range parentAdded {
			if !mergeNS.changed[path] {
				reported = append(reported, path)
			}
		}
		// A restricted path a verified parent modified but the merge left at the
		// ancestor version is a stale -s ours rollback.
		for path := range parentModified {
			if !mergeNS.changed[path] && unsafePath(path) {
				reported = append(reported, path)
			}
		}
	}
	return strings.Join(reported, "\x00"), nil
}

func (w Workspace) ccAncestorNameStatus(ctx context.Context, base, commit string) (nameStatus, error) {
	output, err := w.bareGit(ctx, "diff-tree", "-r", "--no-commit-id", "--no-renames", "--no-ext-diff",
		"--ignore-submodules=none", "--name-status", "-z", base, commit)
	if err != nil {
		return nameStatus{}, err
	}
	return parseNameStatus(output), nil
}

type nameStatus struct {
	changed, deleted, modified, added map[string]bool
}

func parseNameStatus(output string) nameStatus {
	ns := nameStatus{
		changed:  make(map[string]bool),
		deleted:  make(map[string]bool),
		modified: make(map[string]bool),
		added:    make(map[string]bool),
	}
	fields := strings.Split(strings.TrimSuffix(output, "\x00"), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		status, path := fields[i], fields[i+1]
		if path == "" || status == "" {
			continue
		}
		ns.changed[path] = true
		switch status[0] {
		case 'D':
			ns.deleted[path] = true
		case 'M':
			ns.modified[path] = true
		case 'A':
			ns.added[path] = true
		}
	}
	return ns
}

// A commit inherits the verified base if any parent has it. Only parents with different
// older tips require a Git lookup. A root commit has no upstream tip.
func inheritedTip(parents []string, upstream map[string]string, verified map[string]bool) (string, bool) {
	var first string
	allSame := true
	for i, parent := range parents {
		tip := upstream[parent]
		if tip != "" && verified[tip] {
			return tip, true
		}
		if i == 0 {
			first = tip
		} else if tip != first {
			allSame = false
		}
	}
	return first, allSame
}

// Publication reads the imported bundle in controller Git. Repair inspects the unpublished checkout in its jail.
func historyDiffInput(ctx context.Context, git func(context.Context, ...string) (string, error), revision, base string) (string, error) {
	input, _, err := historyDiffInputCore(ctx, git, []string{revision}, []string{base})
	return input, err
}

// historyDiffInputCore walks commits reachable from the positive revArgs but not from
// the "^"+exclude tails, and builds diff-tree --stdin input. bases is the set of
// verified tips; a parent carrying one of them is a verified boundary. The second
// return value is --cc input for merges that combine two or more distinct verified
// histories: such a merge must not attribute either verified side's content to the
// agent, so it is diffed against every verified parent and only paths differing from
// all of them are reported. With a single base the second value is always empty and
// the behavior matches historyDiffInput exactly.
//
// A merge can inherit a verified history through an earlier merge even when none of
// its direct parents map to that tip (for example a later merge of two branches that
// both descend from a published tip, one of which had already absorbed upstream). To
// avoid losing that history, each walked commit records the full set of verified
// bases it inherits, and a merge is diffed with --cc whenever its parents carry
// different sets, not only when their single inherited tips differ.
func historyDiffInputCore(ctx context.Context, git func(context.Context, ...string) (string, error), revArgs, bases []string) (string, string, error) {
	args := append([]string{"rev-list", "--parents", "--topo-order", "--reverse"}, revArgs...)
	history, err := git(ctx, args...)
	if err != nil {
		return "", "", err
	}
	var input, cc strings.Builder
	remainingChecks := maxHistoricalMergeChecks
	upstream := make(map[string]string)
	carries := make(map[string]map[string]bool)
	verified := make(map[string]bool, len(bases))
	for _, b := range bases {
		verified[b] = true
	}
	for line := range strings.SplitSeq(history, "\n") {
		ids := strings.Fields(line)
		if len(ids) == 0 || !shaPattern.MatchString(ids[0]) {
			return "", "", errObjectScan
		}
		commit, parents := ids[0], ids[1:]
		// Parents come first. A missing parent belongs to the verified base history.
		for _, parent := range parents {
			if _, seen := upstream[parent]; !seen {
				upstream[parent] = parent
			}
		}
		tip, known := inheritedTip(parents, upstream, verified)
		if !known {
			if remainingChecks == 0 {
				return "", "", errMergeLimit
			}
			remainingChecks--
			tip, err = git(ctx, "merge-base", "--all", commit, bases[0])
			if err != nil {
				return "", "", err
			}
			if !shaPattern.MatchString(tip) {
				// Multiple merge bases leave diff-tree comparing against every parent.
				tip = ""
			}
		}
		upstream[commit] = tip
		carries[commit] = inheritedBases(parents, carries, verified)
		// A merge that combines two or more distinct verified histories (a published
		// PR task tip and the upstream base tip, or a later merge of branches that
		// inherited different subsets of them) must not attribute either side's
		// content to the agent. Diff it against every verified parent with --cc so
		// only paths differing from all of them (genuine merge edits) are reported.
		// This can only trigger when more than one base is supplied.
		if len(parents) > 1 && len(bases) > 1 {
			distinct := make(map[string]bool)
			var verifiedParents []string
			for _, parent := range parents {
				if ps := carries[parent]; len(ps) > 0 {
					for b := range ps {
						distinct[b] = true
					}
					verifiedParents = append(verifiedParents, parent)
				} else if verified[parent] {
					distinct[parent] = true
					verifiedParents = append(verifiedParents, parent)
				}
			}
			if len(distinct) > 1 {
				cc.WriteString(commit)
				for _, p := range verifiedParents {
					cc.WriteString(" " + p)
				}
				cc.WriteByte('\n')
				continue
			}
		}
		input.WriteString(commit)
		// Compare the resolution against every parent carrying the newest base so a stale version counts as a local edit.
		if len(parents) > 1 && tip != "" {
			for _, parent := range parents {
				if upstream[parent] == tip {
					input.WriteString(" " + parent)
				}
			}
		}
		input.WriteByte('\n')
	}
	return input.String(), cc.String(), nil
}

// inheritedBases returns the set of verified bases a commit inherits from its
// parents: the union of what each walked parent carries, plus any parent that is
// itself a verified boundary tip (excluded commits are not walked, so a verified
// base appears here only as a missing parent).
func inheritedBases(parents []string, carries map[string]map[string]bool, verified map[string]bool) map[string]bool {
	set := make(map[string]bool)
	for _, parent := range parents {
		if ps := carries[parent]; len(ps) > 0 {
			for b := range ps {
				set[b] = true
			}
		} else if verified[parent] {
			set[parent] = true
		}
	}
	return set
}

func (w Workspace) scanOutgoingObjects(ctx context.Context, objects string, secrets []string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := controllerCommand(ctx, w.Repository, nil, "cat-file", "--batch")
	cmd.Stdin = strings.NewReader(objects + "\n")
	superviseProcess(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return errObjectScan
	}
	if err := cmd.Start(); err != nil {
		return errObjectScan
	}
	defer armParentDeathWatchdog(cmd)()
	stop := context.AfterFunc(ctx, func() { stdout.Close() })
	defer stop()
	inspectErr := scanGitObjects(bufio.NewReader(stdout), strings.Fields(objects), secrets)
	if inspectErr != nil {
		cancel()
	}
	waitErr := cmd.Wait()
	if waitErr != nil {
		waitErr = errGitCommand
	}
	return errors.Join(inspectErr, waitErr, verifyInactive(ctx, cmd))
}

func scanGitObjects(output *bufio.Reader, objects, secrets []string) error {
	remaining := int64(maxTotalSize)
	for _, object := range objects {
		header, err := output.ReadSlice('\n')
		fields := strings.Fields(string(header))
		if err != nil || len(fields) != 3 || fields[0] != object || !shaPattern.MatchString(object) {
			return errObjectScan
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 {
			return errObjectScan
		}
		if size > maxObjectSize {
			return errObjectTooLarge
		}
		if size > remaining {
			return errObjectsTooLarge
		}
		remaining -= size
		content := make([]byte, size+1)
		if _, err := io.ReadFull(output, content); err != nil || content[size] != '\n' {
			return errObjectScan
		}
		if match := matchCredential(string(content[:size]), secrets); match != nil {
			return match.history
		}
	}
	return nil
}

func unsafePath(name string) bool {
	if !filepath.IsLocal(name) || strings.ContainsAny(name, "\r\n") || scratchPath(name) {
		return true
	}
	base := strings.ToLower(filepath.Base(name))
	switch base {
	case ".netrc", "_netrc", ".git-credentials", ".pgpass", ".pypirc", "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519":
		return true
	}
	return base == ".env" || strings.HasPrefix(base, ".env.") && base != ".env.example" ||
		strings.HasSuffix(base, ".pem") || strings.HasSuffix(base, ".key")
}

func scratchPath(name string) bool {
	return name == ".abiline" || strings.HasPrefix(name, ".abiline/")
}

// scratchLine reports whether a porcelain v1 status line describes any
// .abiline scratch entry, regardless of its status code (staged, untracked
// or ignored).
func scratchLine(status string) bool {
	return len(status) > 3 && scratchPath(status[3:])
}

func untrackedScratch(status string) bool {
	return scratchLine(status) && (status[:3] == "?? " || status[:3] == "!! ")
}

func containsSecret(content string, secrets []string) bool {
	for _, secret := range secrets {
		if secret != "" && strings.Contains(content, secret) {
			return true
		}
	}
	return false
}

func ContainsLiteralCredential(content string) bool {
	return matchCredential(content, nil) != nil
}

func matchCredential(content string, secrets []string) *credentialMatch {
	if containsSecret(content, secrets) {
		return protectedValue
	}
	if privateKeyHeader.MatchString(content) {
		return privateKey
	}
	for _, entry := range npmCredential.FindAllStringSubmatch(content, -1) {
		value := strings.Trim(strings.TrimSpace(entry[1]), "\"'`")
		if value != "" && !environmentRef.MatchString(value) {
			return literalNPMCredential
		}
	}
	return nil
}

type boundedBundle struct {
	writer    io.Writer
	remaining int
	exceeded  bool
}

func (b *boundedBundle) Write(p []byte) (int, error) {
	if len(p) > b.remaining {
		b.exceeded = true
		return 0, errBundleTooLarge
	}
	b.remaining -= len(p)
	return b.writer.Write(p)
}
