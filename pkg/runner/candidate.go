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

var (
	ErrUnsafeChanges    = errors.New("publication blocked by an unsafe path, secret, or oversized change")
	ErrConflictingIndex = errors.New("publication blocked by conflicting staged and unstaged changes")
	errBundle           = errors.New("could not transfer the exact workspace commit")
	privateKeyHeader    = regexp.MustCompile(`-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY-----`)
	npmCredential       = regexp.MustCompile(`(?i)\b(?:_authToken|_auth|_password)[ \t]*=[ \t]*([^\r\n]*)`)
	environmentRef      = regexp.MustCompile(`^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)
)

func (w Workspace) Candidate(ctx context.Context, execution string, secrets []string) (head string, changed bool, err error) {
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
	if err := w.checkOutgoing(ctx, head, secrets); err != nil {
		return "", false, err
	}
	baseTree, err := w.bareGit(ctx, "rev-parse", w.Expected+"^{tree}")
	if err != nil {
		return "", false, err
	}
	tree, err := w.bareGit(ctx, "rev-parse", head+"^{tree}")
	if err != nil {
		return "", false, err
	}
	if _, err := w.bareGit(ctx, "update-ref", "refs/abiline/candidates/"+execution, head); err != nil {
		return "", false, err
	}
	return head, baseTree != tree, nil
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
	files, err := w.status(ctx, "--untracked-files=all")
	if err != nil || len(files) == 0 {
		return err
	}
	root, err := os.OpenRoot(w.Path)
	if err != nil {
		return ErrWorkspaceIdentity
	}
	defer root.Close()
	paths, err := pathsToStage(ctx, w, root, files, secrets)
	if err != nil {
		return err
	}
	if len(paths) > 0 {
		w.debug(ctx, "staging workspace changes", "path_count", len(paths))
		if _, err := w.localGit(ctx, append([]string{"add", "-A", "--"}, paths...)...); err != nil {
			return err
		}
	}
	staged, err := w.localGit(ctx, "diff", "--cached", "--name-only", "-z", "--no-ext-diff")
	if err != nil || staged == "" {
		return err
	}
	w.debug(ctx, "committing staged changes")
	_, err = w.localGit(ctx, "-c", "user.name=Abiline", "-c", "user.email=abiline@localhost",
		"-c", "commit.gpgSign=false", "commit", "-m", "Apply task changes")
	return err
}

func pathsToStage(ctx context.Context, w Workspace, root *os.Root, files, secrets []string) ([]string, error) {
	unstaged := make([]string, 0, len(files))
	seen := make(map[string]bool, len(files))
	for _, line := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if untrackedScratch(line) {
			continue
		}
		if len(line) < 4 || line[2] != ' ' || unsafePath(line[3:]) {
			return nil, ErrUnsafeChanges
		}
		name := line[3:]
		if seen[name] {
			return nil, ErrConflictingIndex
		}
		seen[name] = true
		if line[:2] != "??" && line[0] != ' ' && line[1] != ' ' {
			return nil, ErrConflictingIndex
		}
		if err := checkLocalFile(ctx, w, root, name, secrets); err != nil {
			return nil, err
		}
		if line[1] != ' ' {
			unstaged = append(unstaged, name)
		}
	}
	return unstaged, nil
}

func checkLocalFile(ctx context.Context, w Workspace, root *os.Root, name string, secrets []string) error {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		// A deleted gitlink (submodule removal) is absent from the worktree but remains in the index as a 160000 entry.
		entry, lsErr := w.localGit(ctx, "ls-files", "-s", "--", name)
		if lsErr != nil {
			return ErrUnsafeChanges
		}
		for line := range strings.SplitSeq(entry, "\n") {
			if strings.HasPrefix(line, "160000 ") {
				return ErrUnsafeChanges
			}
		}
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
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

func (w Workspace) checkOutgoing(ctx context.Context, head string, secrets []string) error {
	if _, err := w.bareGit(ctx, "merge-base", "--is-ancestor", w.Expected, head); err != nil {
		return err
	}
	base := w.Published
	if base == "" {
		base = "refs/abiline/base"
	}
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
	return w.scanOutgoingObjects(ctx, objects, secrets)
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
