//go:build integration

package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

func TestIntegrationActiveTaskDoesNotExpire(t *testing.T) {
	service := workerFixture(t)
	ctx := context.Background()
	id := queueIssueExecution(t, service)
	execution, err := service.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.store.StartExecution(ctx, execution.ID); err != nil {
		t.Fatal(err)
	}
	deadline := sql.NullInt64{
		Int64: time.Now().Add(49 * time.Hour).Unix(),
		Valid: true,
	}
	if err := service.expireTasks(ctx, deadline.Int64); err != nil {
		t.Fatal(err)
	}
	if err := service.requestFinalization(ctx, id, expired, deadline); err != nil {
		t.Fatal(err)
	}
	task, err := service.store.GetTaskByID(ctx, id)
	if err != nil || task.Lifecycle != lifecycleOpen {
		t.Fatalf("active task expired: %q, %v", task.Lifecycle, err)
	}
}

func TestIntegrationExpiredExecutionCannotBeClaimed(t *testing.T) {
	service := workerFixture(t)
	id := queueIssueExecution(t, service)
	ctx := context.Background()
	if err := service.store.RenewExpiry(ctx, db.RenewExpiryParams{
		ID:        id,
		ExpiresAt: sql.NullInt64{Int64: time.Now().Unix() - 10, Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.claim(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired work can be claimed: %v", err)
	}
	reopenFixture(t, service)
	if err := service.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	task, err := service.store.GetTaskByID(ctx, id)
	if err != nil || task.Lifecycle != "finalized" {
		t.Fatalf("startup did not finalize expired task: %q, %v", task.Lifecycle, err)
	}
}

func TestIntegrationFailedRunLeavesWorkspaceOnHold(t *testing.T) {
	service := workerFixture(t)
	setAgentScript(t, service, "echo incomplete > README\nexit 1")
	first := executeIssueFixture(t, service)
	if first.Status != "failed" {
		t.Fatalf("expected failed execution, got %q", first.Status)
	}
	reopenFixture(t, service)
	setAgentScript(t, service, ":")
	response := post(service.Handler(), "/tasks", "key", `{"task_id":"`+first.TaskID+`",
		"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"103"},"message":"Do not change any files"}`)
	if response.Code != 202 {
		t.Fatal(response.Body.String())
	}
	ctx := context.Background()
	claim, err := service.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.execute(ctx, claim.ID); err != nil {
		t.Fatal(err)
	}
	next, err := service.store.GetExecutionByID(ctx, claim.ID)
	if err != nil || next.Status != "failed" || next.CandidateSha != "" {
		t.Fatalf("failed run's work was reused: %q, %v", next.Status, err)
	}
	content, err := os.ReadFile(filepath.Join(service.cfg.WorktreesPath, first.TaskID, "README"))
	if err != nil || string(content) != "incomplete\n" {
		t.Fatalf("previous changes were not preserved: %q, %v", content, err)
	}
}

func TestIntegrationPassthroughCannotReplaceSavedValue(t *testing.T) {
	service := workerFixture(t)
	setAgentScript(t, service, ":")
	first := executeIssueWithEnvironment(t, service, "saved-task-value")
	if first.Status != "succeeded" {
		t.Fatalf("first run did not finish: %q", first.Status)
	}
	reopenFixture(t, service)
	service.cfg.Agent.PassthroughEnvironment = []string{"SERVICE_URL"}
	t.Setenv("SERVICE_URL", "server-value")
	response := post(service.Handler(), "/tasks", "key", `{"task_id":"`+first.TaskID+`",
		"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"103"},"message":"Follow up"}`)
	if response.Code != 202 {
		t.Fatal(response.Body.String())
	}
	ctx := context.Background()
	claim, err := service.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.execute(ctx, claim.ID); err != nil {
		t.Fatal(err)
	}
	next, err := service.store.GetExecutionByID(ctx, claim.ID)
	if err != nil || next.Status != "failed" {
		t.Fatalf("conflicting environment was used: %q, %v", next.Status, err)
	}
}

func TestIntegrationRetryWorkspaceFetch(t *testing.T) {
	service := workerFixture(t)
	ctx := context.Background()
	id := queueIssueExecution(t, service)
	validRemote := service.remoteURL
	service.remoteURL = func(string) string { return filepath.Join(t.TempDir(), "missing") }
	if _, _, err := service.prepare(ctx, id); err == nil {
		t.Fatal("expected fetch to fail")
	}
	service.remoteURL = validRemote
	if _, _, err := service.prepare(ctx, id); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationRejectRedirectedWorktree(t *testing.T) {
	service := workerFixture(t)
	setAgentScript(t, service, `mkdir alternate
cp README alternate/
git config core.worktree ../alternate`)
	execution := executeIssueFixture(t, service)
	if execution.Status != "failed" {
		t.Fatalf("redirected worktree accepted after run: %q", execution.Status)
	}
	if _, _, err := service.prepare(t.Context(), execution.TaskID); !errors.Is(err, runner.ErrWorkspaceIdentity) {
		t.Fatalf("expected worktree identity error on reuse, got %v", err)
	}
}

func TestIntegrationStagedDeletion(t *testing.T) {
	service := workerFixture(t)
	setAgentScript(t, service, "git rm -q README")
	execution := executeIssueFixture(t, service)
	if execution.Status != "publishing" {
		t.Fatalf("staged deletion did not become a candidate: %q", execution.Status)
	}
}

func TestIntegrationPreserveConflictingStagedChange(t *testing.T) {
	service := workerFixture(t)
	setAgentScript(t, service, "echo staged > README\ngit add README\necho base > README")
	execution := executeIssueFixture(t, service)
	path := filepath.Join(service.cfg.WorktreesPath, execution.TaskID)
	staged, err := exec.Command("git", "-C", path, "show", ":README").Output()
	if err != nil || execution.Status != "failed" || string(staged) != "staged\n" {
		t.Fatalf("conflicting change: status %q, staged contents %q, error %v", execution.Status, staged, err)
	}
}

func TestIntegrationPreserveStagedDeletionWithReplacement(t *testing.T) {
	service := workerFixture(t)
	setAgentScript(t, service, "git rm --cached -q README\nprintf replacement > README")
	execution := executeIssueFixture(t, service)
	path := filepath.Join(service.cfg.WorktreesPath, execution.TaskID)
	status, err := exec.Command("git", "-C", path, "status", "--short").Output()
	if err != nil || execution.Status != "failed" || string(status) != "D  README\n?? README\n" {
		t.Fatalf("staged deletion and local replacement were not preserved: status %q, workspace %q, error %v",
			execution.Status, status, err)
	}
}

func TestIntegrationAutoStageNewFiles(t *testing.T) {
	service := workerFixture(t)
	setAgentScript(t, service, `mkdir docs .abiline
echo changed > README
echo '*.tmp' > .gitignore
echo documentation > 'docs/new guide.md'
echo local > docs/output.tmp
echo scratch > .abiline/state`)
	execution := executeIssueFixture(t, service)
	if execution.Status != "publishing" {
		t.Fatalf("expected publication, got %q", execution.Status)
	}
	repo := filepath.Join(service.cfg.RepositoriesPath, execution.TaskID)
	changes, err := exec.CommandContext(t.Context(), "git", "-C", repo, "diff-tree", "--no-commit-id",
		"--name-status", "-r", execution.CandidateSha).Output()
	if err != nil || string(changes) != "A\t.gitignore\nM\tREADME\nA\tdocs/new guide.md\n" {
		t.Fatalf("unexpected candidate changes: %q, %v", changes, err)
	}
}

func TestIntegrationPublicationOfNewFiles(t *testing.T) {
	for _, test := range []struct {
		name   string
		script string
		status string
	}{
		{"untracked", "echo documentation > guide.md", "publishing"},
		{"staged", "echo documentation > guide.md\ngit add guide.md", "publishing"},
		{"untrackedSymlink", "ln -s README link", "failed"},
		{"untrackedPackageCredentials", "echo '//example.invalid/:_authToken=synthetic-fixture' > .npmrc", "failed"},
		{"packageCredentialReference", "printf '%s\\n' '//example.invalid/:_authToken=${NPM_TOKEN}' > .npmrc\ngit add .npmrc", "publishing"},
		{"credentialFilename", "echo fixture > .netrc", "failed"},
		{"committedPackageCredentials", `printf '//example.invalid/:_authToken=synthetic-fixture\n' > .npmrc
git add .npmrc
git -c user.name=Fixture -c user.email=fixture@example.invalid commit -qm settings`, "failed"},
		{"committedPrivateKey", `printf '%s\n' '-----BEGIN OPENSSH PRIVATE KEY-----' 'synthetic-fixture' '-----END OPENSSH PRIVATE KEY-----' > settings.txt
git add settings.txt
git -c user.name=Fixture -c user.email=fixture@example.invalid commit -qm settings`, "failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := workerFixture(t)
			setAgentScript(t, service, test.script)
			execution := executeIssueFixture(t, service)
			if execution.Status != test.status {
				t.Fatalf("publication status = %q, want %q", execution.Status, test.status)
			}
		})
	}
}

func TestIntegrationContinueAfterEmptyCommit(t *testing.T) {
	service := workerFixture(t)
	setAgentScript(t, service, "git -c user.name=Fixture -c user.email=fixture@example.invalid commit --allow-empty -qm empty")
	first := executeIssueFixture(t, service)
	if first.Status != "succeeded" || first.CandidateSha != "" {
		t.Fatalf("empty commit should not publish: %q, %q", first.Status, first.CandidateSha)
	}
	setAgentScript(t, service, "echo changed > README")
	response := post(service.Handler(), "/tasks", "key", `{"task_id":"`+first.TaskID+`",
		"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"103"},"message":"Update README"}`)
	if response.Code != 202 {
		t.Fatal(response.Body.String())
	}
	ctx := t.Context()
	claim, err := service.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.execute(ctx, claim.ID); err != nil {
		t.Fatal(err)
	}
	next, err := service.store.GetExecutionByID(ctx, claim.ID)
	if err != nil || next.Status != "publishing" {
		t.Fatalf("follow-up after an empty commit: %q, %v", next.Status, err)
	}
}

func TestIntegrationBranchCanBeReusedAfterFinalization(t *testing.T) {
	service := workerFixture(t)
	ctx := context.Background()
	params := db.ReserveTaskParams{
		ID:               "task_original",
		OriginType:       targetPull,
		OriginRepository: "owner/backend",
		OriginNumber:     12,
		SourceRepository: "owner/backend",
		BaseBranch:       "main",
		Branch:           "topic",
	}
	if rows, err := service.store.ReserveTask(ctx, params); err != nil || rows != 1 {
		t.Fatalf("reserve original: %d, %v", rows, err)
	}
	if err := service.store.CompleteInitialization(ctx, db.CompleteInitializationParams{
		ID: params.ID,
	}); err != nil {
		t.Fatal(err)
	}
	original := params.ID
	params.ID = "task_later"
	params.OriginNumber++
	if rows, err := service.store.ReserveTask(ctx, params); err != nil || rows != 0 {
		t.Fatalf("branch already owned: %d, %v", rows, err)
	}
	if err := service.requestFinalization(ctx, original, pullClosed, sql.NullInt64{}); err != nil {
		t.Fatal(err)
	}
	if rows, err := service.store.ReserveTask(ctx, params); err != nil || rows != 1 {
		t.Fatalf("reserve reused branch: %d, %v", rows, err)
	}
	if err := service.store.EnqueueExecution(ctx, db.EnqueueExecutionParams{
		ID:      "followup",
		TaskID:  original,
		Receipt: []byte{},
		Message: []byte{},
		Context: []byte{},
	}); err != nil {
		t.Fatal(err)
	}
	if rows, err := service.store.ResumeQueuedTask(ctx, db.ResumeQueuedTaskParams{
		ID:        original,
		ExpiresAt: service.expiry(),
	}); err != nil || rows != 0 {
		t.Fatalf("resumed with a branch owned by another task: %d, %v", rows, err)
	}
}

func queueIssueExecution(t *testing.T, service *Service) string {
	t.Helper()
	handler := service.Handler()
	id := reserveFixture(t, handler)
	response := post(handler, "/tasks", "key", `{"task_id":"`+id+`","target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"100"},"message":"Update repository"}`)
	if response.Code != 202 {
		t.Fatal(response.Body.String())
	}
	return id
}

func setAgentScript(t *testing.T, service *Service, script string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-opencode")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\ncat >/dev/null\n"+script+
		"\nprintf '{\"type\":\"step_finish\",\"sessionID\":\"%s\"}\\n' \"$4\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	service.cfg.Agent.OpenCodeCommand = []string{path}
}

func executeIssueFixture(t *testing.T, service *Service) db.GetExecutionByIDRow {
	t.Helper()
	ctx := context.Background()
	queueIssueExecution(t, service)
	claim, err := service.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.execute(ctx, claim.ID); err != nil {
		t.Fatal(err)
	}
	execution, err := service.store.GetExecutionByID(ctx, claim.ID)
	if err != nil {
		t.Fatal(err)
	}
	return execution
}

func TestIntegrationGlobalConcurrency(t *testing.T) {
	service := workerFixture(t)
	ctx := context.Background()
	for _, owner := range []string{"one", "two", "three"} {
		if _, err := service.store.ReserveTask(ctx, db.ReserveTaskParams{
			ID:               owner,
			OriginType:       targetIssue,
			OriginRepository: owner + "/tracker",
			OriginNumber:     1,
			SourceRepository: owner + "/backend",
			BaseBranch:       "main",
		}); err != nil {
			t.Fatal(err)
		}
		if err := service.store.EnqueueExecution(ctx, db.EnqueueExecutionParams{
			ID:               owner,
			TaskID:           owner,
			TargetRepository: owner + "/tracker",
			Receipt:          []byte{},
			Message:          []byte{},
			Context:          []byte{},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"one", "two"} {
		claim, err := service.claim(ctx)
		if err != nil || claim.ID != id {
			t.Fatalf("FIFO claim: %q, %v", claim.ID, err)
		}
	}
	if _, err := service.claim(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected global capacity limit, got %v", err)
	}
}

func TestIntegrationSystemdRestartReleasesWorker(t *testing.T) {
	service := workerFixture(t)
	service.cfg.MaxConcurrent = 1
	previous := testSystemdInvocation("a")
	service.systemdInvocation = previous
	queueIssueExecution(t, service)
	ctx := t.Context()
	claim, err := service.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reopenFixture(t, service)
	for _, invocation := range []string{previous, "", "/other.slice" + testSystemdInvocation("b")} {
		service.systemdInvocation = invocation
		if err := service.Recover(ctx); err != nil {
			t.Fatal(err)
		}
		execution, err := service.store.GetExecutionByID(ctx, claim.ID)
		if err != nil || execution.Status != "preparing" {
			t.Fatalf("unverified restart released execution: %q, %v", execution.Status, err)
		}
	}
	service.systemdInvocation = testSystemdInvocation("b")
	if err := service.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	execution, err := service.store.GetExecutionByID(ctx, claim.ID)
	if err != nil || execution.Status != "failed" {
		t.Fatalf("interrupted execution stayed active: %q, %v", execution.Status, err)
	}
}

func testSystemdInvocation(digit string) string {
	return "/system.slice/abiline.service\n" + strings.Repeat(digit, 32)
}

func TestIntegrationRejectedPushReleasesWorker(t *testing.T) {
	service := workerFixture(t, emptyPullList)
	service.cfg.MaxConcurrent = 1
	remote := service.remoteURL("")
	if err := os.WriteFile(filepath.Join(remote, ".git", "hooks", "pre-receive"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	setAgentScript(t, service, "echo changed > README")
	execution := executeIssueFixture(t, service)
	ctx := context.Background()
	if err := service.publishPending(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	execution, err := service.store.GetExecutionByID(ctx, execution.ID)
	if err != nil || execution.Status != "failed" {
		t.Fatalf("rejected push did not finish: %q, %v", execution.Status, err)
	}
}

func TestIntegrationInterruptedPublicationRecovers(t *testing.T) {
	for _, systemd := range []bool{false, true} {
		t.Run(fmt.Sprintf("systemd=%t", systemd), func(t *testing.T) { testInterruptedPublication(t, systemd) })
	}
}

func testInterruptedPublication(t *testing.T, systemd bool) {
	service := workerFixture(t, emptyPullList)
	if systemd {
		service.systemdInvocation = testSystemdInvocation("a")
	}
	setAgentScript(t, service, "echo changed > README")
	execution := executeIssueFixture(t, service)
	ctx := context.Background()
	now := time.Now().Unix()
	if err := service.store.BeginPublicationAttempt(ctx, db.BeginPublicationAttemptParams{
		ID:                execution.ID,
		PublishBootID:     sql.NullString{String: service.bootID, Valid: true},
		SystemdInvocation: service.systemdInvocation,
	}); err != nil {
		t.Fatal(err)
	}
	reopenFixture(t, service)
	if err := service.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := service.publishPending(ctx, now); err != nil {
		t.Fatal(err)
	}
	pending, err := service.store.GetExecutionByID(ctx, execution.ID)
	if err != nil || pending.Status != "publishing" {
		t.Fatalf("interrupted publication did not stay on hold: %q, %v", pending.Status, err)
	}
	if systemd {
		service.systemdInvocation = testSystemdInvocation("b")
	} else {
		service.bootID = "after-reboot"
	}
	if err := service.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := service.publishPending(ctx, now); err != nil {
		t.Fatal(err)
	}
	task, err := service.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	head, err := service.workspace(task).RemoteHead(ctx, "")
	if err != nil || head != execution.CandidateSha {
		t.Fatalf("publication did not resume after restart: %q, %v", head, err)
	}
}

func emptyPullList(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != "/repos/owner/backend/pulls" || r.Method != http.MethodGet {
		return false
	}
	fmt.Fprint(w, "[]")
	return true
}

func TestIntegrationExistingPRPublicationHead(t *testing.T) {
	published := strings.Repeat("a", 40)
	service, _, _ := newIssueFixture(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/repos/owner/backend":
			fmt.Fprint(w, `{"full_name":"owner/backend","default_branch":"main","permissions":{"push":true}}`)
		case "/repos/owner/backend/branches/topic":
			fmt.Fprintf(w, `{"name":"topic","commit":{"sha":%q}}`, published)
		default:
			return false
		}
		return true
	})
	task := db.Task{
		SourceRepository: "owner/backend",
		Branch:           "topic",
		BaseBranch:       "main",
		PublishedSha:     published,
	}
	pull := &pullRequest{
		number:   12,
		state:    "open",
		branch:   task.Branch,
		base:     task.BaseBranch,
		headRepo: task.SourceRepository,
		baseRepo: task.SourceRepository,
		sha:      published,
	}
	if err := service.verifyPublicationHead(context.Background(), task, pull, "candidate"); err != nil {
		t.Fatal(err)
	}
	pull.sha = "changed"
	if err := service.verifyPublicationHead(context.Background(), task, pull, "candidate"); !errors.Is(err, errPublicationInvalid) {
		t.Fatalf("changed head was not rejected: %v", err)
	}
}

func TestIntegrationFinalizationDuringPublicationValidation(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	service := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/owner/backend/pulls" {
			return false
		}
		close(entered)
		<-release
		fmt.Fprint(w, "[]")
		return true
	})
	setAgentScript(t, service, "echo complete > README")
	execution := executeIssueFixture(t, service)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- service.publishPending(ctx, time.Now().Unix()) }()
	select {
	case <-entered:
	case <-ctx.Done():
		close(release)
		t.Fatal(ctx.Err())
	}
	err := service.requestFinalization(ctx, execution.TaskID, issueClosed, sql.NullInt64{})
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	cleanTasks(t, service)
	task, err := service.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil || task.Lifecycle != "finalized" {
		t.Fatalf("task was not finalized: %q, %v", task.Lifecycle, err)
	}
	head, err := service.workspace(task).RemoteHead(ctx, "")
	if err != nil || head != "" {
		t.Fatalf("remote changed after finalization: %q, %v", head, err)
	}
}

func TestIntegrationReconcilePushBeforeFinalization(t *testing.T) {
	service := workerFixture(t, emptyPullList)
	setAgentScript(t, service, "echo complete > README")
	execution := executeIssueFixture(t, service)
	ctx := context.Background()
	task, err := service.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.store.BeginPublicationAttempt(ctx, db.BeginPublicationAttemptParams{
		ID:            execution.ID,
		PublishBootID: sql.NullString{String: service.bootID, Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	if rows, err := service.store.AuthorizePublicationWrite(ctx, db.AuthorizePublicationWriteParams{
		ID:               execution.ID,
		PublicationWrite: publicationPush,
	}); err != nil || rows != 1 {
		t.Fatalf("authorize interrupted push: %d, %v", rows, err)
	}
	if err := service.workspace(task).Push(ctx, "", execution.ID, execution.CandidateSha, ""); err != nil {
		t.Fatal(err)
	}
	if err := service.requestFinalization(ctx, task.ID, issueClosed, sql.NullInt64{}); err != nil {
		t.Fatal(err)
	}
	reopenFixture(t, service)
	service.bootID = "after-reboot"
	if err := service.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := service.publishPending(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	cleanTasks(t, service)
	task, err = service.store.GetTaskByID(ctx, task.ID)
	if err != nil || task.PublishedSha != execution.CandidateSha || task.PullNumber.Valid || task.Lifecycle != "finalized" {
		t.Fatalf("finalization lost published branch state: %+v, %v", task, err)
	}
}

func TestIntegrationHookArtifactsAreNotPublished(t *testing.T) {
	for _, test := range []struct {
		name   string
		path   string
		agent  string
		status string
	}{
		{"regular file", "runtime.local", ":", "failed"},
		{"scratch file", ".abiline/runtime.local", ":", "succeeded"},
		{"staged scratch file", ".abiline/runtime.local", "git add .abiline/runtime.local", "failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := workerFixture(t)
			hook := filepath.Join(t.TempDir(), "prepare")
			script := "mkdir -p .abiline\nprintf setup > " + test.path + "\n"
			if err := os.WriteFile(hook, []byte(script), 0600); err != nil {
				t.Fatal(err)
			}
			service.cfg.Hooks.TimeoutSeconds = 5
			service.cfg.Hooks.BeforeRun = hook
			setAgentScript(t, service, test.agent)
			execution := executeIssueFixture(t, service)
			if execution.Status != test.status || execution.CandidateSha != "" {
				t.Fatalf("unexpected artifact outcome: %q, candidate %q", execution.Status, execution.CandidateSha)
			}
			if test.path == "runtime.local" {
				reopenFixture(t, service)
				if _, _, err := service.prepare(context.Background(), execution.TaskID); !errors.Is(err, errHookUnresolved) {
					t.Fatalf("workspace with an unresolved artifact was reused: %v", err)
				}
			}
		})
	}
}

func TestIntegrationPublicationRetryLimit(t *testing.T) {
	service := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/repos/owner/backend/pulls" {
			return false
		}
		w.WriteHeader(http.StatusBadGateway)
		return true
	})
	setAgentScript(t, service, "echo changed > README")
	execution := executeIssueFixture(t, service)
	ctx := context.Background()
	now := time.Now().Unix()
	for attempt := range maxPublicationAttempts {
		if err := service.publishPending(ctx, now+int64(attempt)*600); err != nil {
			t.Fatal(err)
		}
	}
	finished, err := service.store.GetExecutionByID(ctx, execution.ID)
	if err != nil || finished.Status != "failed" {
		t.Fatalf("publication did not stop retrying: %q, %v", finished.Status, err)
	}
}

func TestIntegrationLabelDeliveryDoesNotClearNewProgress(t *testing.T) {
	service := workerFixture(t)
	id := queueIssueExecution(t, service)
	ctx := context.Background()
	params := db.ListPendingLabelsParams{
		Now:       time.Now().Unix(),
		AgentName: "abiline",
	}
	before, err := service.store.ListPendingLabels(ctx, params)
	if err != nil || len(before) != 1 || before[0].Progress != "assigned" {
		t.Fatalf("initial label work: %v, %v", before, err)
	}
	if _, err := service.claim(ctx); err != nil {
		t.Fatal(err)
	}
	if err := service.store.RecordLabelDelivery(ctx, db.RecordLabelDeliveryParams{
		ID:             id,
		LabelDelivered: before[0].Fingerprint,
		LabelRevision:  before[0].LabelRevision,
	}); err != nil {
		t.Fatal(err)
	}
	after, err := service.store.ListPendingLabels(ctx, params)
	if err != nil || len(after) != 1 || after[0].Progress != "in progress" {
		t.Fatalf("new label work was lost: %v, %v", after, err)
	}
}

func TestIntegrationAgentResultAndTaskValueRedaction(t *testing.T) {
	service := workerFixture(t)
	setAgentScript(t, service, `printf '{"type":"text","sessionID":"%s","part":{"text":"Updated pagination. Checks: passed. %s\\n"}}\n' "$4" "$(printf '%s' "$SERVICE_URL")"`)
	const value = "fixture-secret-in-service-url\n"
	execution := executeIssueWithEnvironment(t, service, value)
	pending, err := service.store.ListPendingComments(context.Background(), time.Now().Unix())
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending comments: %d, %v", len(pending), err)
	}
	if execution.Status != "succeeded" {
		t.Fatalf("expected successful no-change execution, got %q", execution.Status)
	}
	text, err := service.resultText(pending[0])
	if err != nil || !strings.Contains(text, "Checks: passed.") || !strings.Contains(text, "[redacted]") ||
		strings.Contains(text, strings.TrimSpace(value)) {
		t.Fatal("result comment lost the summary or did not redact the task value")
	}
}

func TestIntegrationResultDecryptionFailureRemainsPending(t *testing.T) {
	service := workerFixture(t)
	queueIssueExecution(t, service)
	ctx := context.Background()
	claim, err := service.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.store.FinishExecution(ctx, db.FinishExecutionParams{
		ID:     claim.ID,
		Status: "succeeded",
		Result: []byte("invalid ciphertext"),
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	for _, instant := range []int64{now, now + 600} {
		if err := service.deliverComments(ctx, instant); err != nil {
			t.Fatal(err)
		}
	}
	execution, err := service.store.GetExecutionByEvent(ctx, db.GetExecutionByEventParams{
		TargetRepository: "owner/tracker",
		EventType:        "issue_comment",
		EventID:          "100",
	})
	if err != nil || execution.CommentState != "pending" {
		t.Fatalf("corrupted result delivery state: %q, %v", execution.CommentState, err)
	}
}

func TestIntegrationRecoveryRejectsWrongEncryptionKey(t *testing.T) {
	service := workerFixture(t)
	queueIssueExecution(t, service)
	key := make([]byte, 32)
	key[0] = 1
	cipher, err := db.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	reopenFixture(t, service)
	service.cipher = cipher
	if err := service.Recover(context.Background()); !errors.Is(err, errTaskData) {
		t.Fatalf("recovery accepted wrong key: %v", err)
	}
}

func TestIntegrationAgentReportIncludesChecksFallback(t *testing.T) {
	service := workerFixture(t)
	setAgentScript(t, service, `printf '{"type":"text","sessionID":"%s","part":{"text":"Updated pagination."}}\n' "$4"`)
	execution := executeIssueFixture(t, service)
	ctx := context.Background()
	pending, err := service.store.ListPendingComments(ctx, time.Now().Unix())
	if err != nil || len(pending) != 1 || execution.Status != "succeeded" {
		t.Fatalf("expected one successful comment: %q, %d, %v", execution.Status, len(pending), err)
	}
	text, err := service.resultText(pending[0])
	if err != nil || !strings.Contains(text, "Checks: none reported.") || !strings.Contains(text, "Updated pagination.") {
		t.Fatalf("missing report or checks fallback: %q, %v", text, err)
	}
}

func TestIntegrationLongReportPreservesErrorAndChecks(t *testing.T) {
	service := workerFixture(t)
	const id = "exec_fixture"
	const failure = "GitHub refused the branch update."
	text, err := service.resultText(db.ListPendingCommentsRow{
		ID:     id,
		Status: "failed",
		Result: service.cipher.Seal("executions", id, "result", strings.Repeat("x", 9000)+"\nChecks: unit tests passed."),
		Error:  service.cipher.Seal("executions", id, "error", failure),
	})
	if err != nil || !strings.Contains(text, failure) || !strings.Contains(text, "Checks: unit tests passed.") {
		t.Fatalf("failure or checks lost from truncated report: %v", err)
	}
}

func TestIntegrationPublishableSetupValues(t *testing.T) {
	cfg, err := decodeConfig(strings.NewReader("environment: {publishable_names: [SERVICE_URL]}"))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name        string
		value       string
		passthrough string
		want        string
	}{
		{"ordinary setting", "localhost", "", "publishing"},
		{"same value as passthrough", "localhost", "localhost", "failed"},
		{"same value as controller key", "key", "", "failed"},
		{"literal credential", "_authToken=fixture", "", "failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := workerFixture(t)
			service.cfg.Environment = cfg.Environment
			service.cfg.Agent.PassthroughEnvironment = []string{"INTERNAL_HOST"}
			t.Setenv("INTERNAL_HOST", test.passthrough)
			setAgentScript(t, service, `printf '%s\n' "$SERVICE_URL" > README
printf '{"type":"text","sessionID":"%s","part":{"text":"Used %s"}}\n' "$4" "$SERVICE_URL"`)
			execution := executeIssueWithEnvironment(t, service, test.value)
			if execution.Status != test.want {
				t.Fatalf("status = %q, want %q", execution.Status, test.want)
			}
			if test.want == "publishing" {
				pending, err := service.store.ListPendingPublications(t.Context(), time.Now().Unix())
				if err != nil || len(pending) != 1 {
					t.Fatalf("pending publications: %d, %v", len(pending), err)
				}
				report, err := service.cipher.Open("executions", execution.ID, "result", pending[0].Result)
				if err != nil || !strings.Contains(report, "Used [redacted]") || strings.Contains(report, test.value) {
					t.Fatalf("setup value was not redacted in the report: %v", err)
				}
			}
		})
	}
}

func TestIntegrationCommittedTaskValueBlocksPublication(t *testing.T) {
	service := workerFixture(t)
	setAgentScript(t, service, `printf '%s' "$SERVICE_URL" > settings.txt
git add settings.txt
git -c user.name=Fixture -c user.email=fixture@example.invalid commit -qm settings
git rm -q settings.txt
git -c user.name=Fixture -c user.email=fixture@example.invalid commit -qm remove`)
	execution := executeIssueWithEnvironment(t, service, "fixture-secret-in-service-url")
	if execution.Status != "failed" || execution.CandidateSha != "" {
		t.Fatalf("outgoing history containing a task value was not rejected: %q", execution.Status)
	}
}

func executeIssueWithEnvironment(t *testing.T, service *Service, value string) db.GetExecutionByIDRow {
	t.Helper()
	ctx := context.Background()
	handler := service.Handler()
	service.cfg.TaskTags = map[string]TaskTagConfig{
		"fixture": {Setup: environmentCommand(t, map[string]string{"SERVICE_URL": value})},
	}
	id := reserveTagged(t, service, "fixture")
	response := post(handler, "/tasks", "key", `{"task_id":"`+id+`","target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"100"},"message":"Update pagination"}`)
	if response.Code != 202 {
		t.Fatal(response.Body.String())
	}
	claim, err := service.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.execute(ctx, claim.ID); err != nil {
		t.Fatal(err)
	}
	execution, err := service.store.GetExecutionByID(ctx, claim.ID)
	if err != nil {
		t.Fatal(err)
	}
	return execution
}
