package runner

import (
	"bufio"
	"cmp"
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

var (
	ErrUnsafeChanges       = errors.New("publication blocked by an unsafe path, secret, or oversized change")
	ErrConflictingIndex    = errors.New("publication blocked by conflicting staged and unstaged changes")
	ErrUnexpectedDirectory = errors.New("An unexpected directory or embedded repository requires manual workspace reconciliation.")
	errBundle              = errors.New("could not transfer the exact workspace commit")
	privateKeyHeader       = regexp.MustCompile(`-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY-----`)
	npmCredential          = regexp.MustCompile(`(?i)\b(?:_authToken|_auth|_password)[ \t]*=[ \t]*([^\r\n]*)`)
	environmentRef         = regexp.MustCompile(`^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)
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

func (w Workspace) commitChanges(ctx context.Context, secrets []string) error {
	status, err := w.localGit(ctx, "status", "--porcelain=v2", "-z", "--no-renames", "--untracked-files=all", "--ignore-submodules=none")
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
			return nil, ErrUnsafeChanges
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
	fields := strings.SplitN(line, " ", 9)
	if len(fields) != 9 || fields[0] != "1" || len(fields[1]) != 2 {
		return "", false, false, ErrUnsafeChanges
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
		err = ErrUnsafeChanges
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
	if err != nil || pin || !info.Mode().IsRegular() {
		return ErrUnsafeChanges
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ErrUnsafeChanges
	}
	defer file.Close()
	const maxFileSize = 1 << 20
	content, err := io.ReadAll(io.LimitReader(file, maxFileSize+1))
	if err != nil || len(content) > maxFileSize || containsCredential(string(content), secrets) {
		return ErrUnsafeChanges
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
	cmd.Stdout = &boundedBundle{writer: bundle, remaining: 64 << 20}
	superviseProcess(cmd)
	writeErr := cmd.Run()
	if err := errors.Join(writeErr, bundle.Close()); err != nil {
		return errors.Join(errBundle, verifyInactive(ctx, cmd))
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
	base := cmp.Or(w.Published, "refs/abiline/base")
	revision := base + ".." + head
	names, err := w.bareGit(ctx, "log", "-m", "--format=", "--name-only", "-z", revision)
	if err != nil {
		return err
	}
	workflowChanges := false
	for name := range strings.SplitSeq(names, "\x00") {
		if name != "" && (unsafePath(name) || containsSecret(name, secrets)) {
			return ErrUnsafeChanges
		}
		workflowChanges = workflowChanges || strings.HasPrefix(name, ".github/workflows/")
	}
	w.debug(ctx, "scanning outgoing Git objects", "workflow_changes", workflowChanges, "candidate_sha", head)
	objects, err := w.bareGit(ctx, "rev-list", "--objects", "--no-object-names", revision)
	if err != nil {
		return err
	}
	if err := w.scanOutgoingObjects(ctx, objects, secrets); err != nil {
		return err
	}
	return w.verifyOutgoingPins(ctx, pat, base, head)
}

func (w Workspace) scanOutgoingObjects(ctx context.Context, objects string, secrets []string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := controllerCommand(ctx, w.Repository, nil, "cat-file", "--batch")
	cmd.Stdin = strings.NewReader(objects + "\n")
	superviseProcess(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ErrUnsafeChanges
	}
	if err := cmd.Start(); err != nil {
		return ErrUnsafeChanges
	}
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
	const maxObjectSize = 1 << 20
	remaining := int64(64 << 20)
	for _, object := range objects {
		header, err := output.ReadSlice('\n')
		fields := strings.Fields(string(header))
		if err != nil || len(fields) != 3 || fields[0] != object || !shaPattern.MatchString(object) {
			return ErrUnsafeChanges
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 || size > maxObjectSize || size > remaining {
			return ErrUnsafeChanges
		}
		remaining -= size
		content := make([]byte, size+1)
		if _, err := io.ReadFull(output, content); err != nil || content[size] != '\n' ||
			containsCredential(string(content[:size]), secrets) {
			return ErrUnsafeChanges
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

func untrackedScratch(status string) bool {
	return len(status) > 3 && (status[:3] == "?? " || status[:3] == "!! ") && scratchPath(status[3:])
}

func containsSecret(content string, secrets []string) bool {
	for _, secret := range secrets {
		if secret != "" && strings.Contains(content, secret) {
			return true
		}
	}
	return false
}

func containsCredential(content string, secrets []string) bool {
	return containsSecret(content, secrets) || ContainsLiteralCredential(content)
}

func ContainsLiteralCredential(content string) bool {
	if privateKeyHeader.MatchString(content) {
		return true
	}
	for _, entry := range npmCredential.FindAllStringSubmatch(content, -1) {
		value := strings.Trim(strings.TrimSpace(entry[1]), "\"'`")
		if value != "" && !environmentRef.MatchString(value) {
			return true
		}
	}
	return false
}

type boundedBundle struct {
	writer    io.Writer
	remaining int
}

func (b *boundedBundle) Write(p []byte) (int, error) {
	if len(p) > b.remaining {
		return 0, ErrUnsafeChanges
	}
	b.remaining -= len(p)
	return b.writer.Write(p)
}
