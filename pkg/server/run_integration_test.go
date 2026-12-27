//go:build integration

package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

const githubRun = `{"repository":"Owner/Tracker","issue":42,"run_id":91}`
const githubAutoRun = `{"repository":"Owner/Tracker","issue":42,"run_id":91,"auto_merge":true}`

func githubRecurringIssue(w http.ResponseWriter, r *http.Request, body string) bool {
	switch r.URL.Path {
	case "/repos/owner/tracker/issues/42":
		fmt.Fprintf(w, `{"id":123,"node_id":"test","number":42,"state":"open","user":{"login":"Alice"},"body":%q}`, body)
	case "/graphql":
		fmt.Fprintf(w, `{"data":{"node":{"body":%q,"editor":null,"lastEditedAt":null}}}`, body)
	default:
		return false
	}
	return true
}

func TestIntegrationRunIssue(t *testing.T) {
	var body atomic.Value
	body.Store("Check links\nabi-keep-open: true\nabi-repo: owner/backend\nabi-effort: easy")
	var reported atomic.Bool
	var verifications atomic.Int32
	s := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if githubRecurringIssue(w, r, body.Load().(string)) {
			verifications.Add(1)
			return true
		}
		if r.URL.Path == "/repos/owner/tracker/issues/42/comments" {
			var request struct{ Body string }
			if r.Method == "POST" && json.NewDecoder(r.Body).Decode(&request) == nil && strings.Contains(request.Body, "Checks: passed") {
				reported.Store(true)
			}
			fmt.Fprint(w, `{"id":55}`)
			return true
		}
		return false
	})
	s.cfg.GitHub = &GitHubConfig{
		AllowedUsers: []string{"alice"},
	}
	s.cfg.Agent.EffortLevels["easy"] = s.cfg.Agent.EffortLevels["default"]
	h := s.routes()
	run := func(id int, want int) common.ExecutionReceipt {
		t.Helper()
		reply := post(h, "/tasks/run", "key", strings.Replace(githubRun, "91", fmt.Sprint(id), 1))
		if reply.Code != want {
			t.Fatalf("run %d: status %d, want %d: %s", id, reply.Code, want, reply.Body)
		}
		var receipt common.ExecutionReceipt
		if want == 202 && (json.Unmarshal(reply.Body.Bytes(), &receipt) != nil || receipt.ExecutionID == "") {
			t.Fatalf("missing receipt: %s", reply.Body)
		}
		return receipt
	}
	first := run(91, 202)
	verifications.Store(0)
	body.Store("Check examples\nabi-keep-open: true\nabi-repo: owner/backend")
	if run(91, 202) != first {
		t.Fatal("retry after issue edit returned a different receipt")
	}
	run(92, 204)
	if n := verifications.Load(); n != 0 {
		t.Errorf("retry and busy task made %d issue requests", n)
	}
	ctx := t.Context()
	task, err := s.store.GetTaskByID(ctx, first.TaskID)
	if err != nil || !task.KeepOpen || task.SourceRepository != "owner/backend" || task.Effort != "easy" {
		t.Fatalf("wrong reservation: %+v %v", task, err)
	}
	execution, err := s.store.GetExecutionByID(ctx, first.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	if message, context, err := s.executionInput(execution); err != nil || message != "Check links" || context != "" {
		t.Fatalf("unexpected input: %q %q %v", message, context, err)
	}
	setAgentScript(t, s, `printf '{"type":"text","sessionID":"%s","part":{"text":"Checks: passed."}}\n' "$4"`)
	claim, err := s.claim(ctx)
	if err != nil || claim.ID != execution.ID {
		t.Fatalf("claim: %s %v", claim.ID, err)
	}
	if err := s.execute(ctx, claim.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.deliverComments(ctx, time.Now().Unix()); err != nil || !reported.Load() {
		t.Fatalf("no result on issue: %v", err)
	}
	previous, err := s.store.GetTaskByID(ctx, first.TaskID)
	if err != nil || previous.SessionID == "" {
		t.Fatalf("first session: %q %v", previous.SessionID, err)
	}
	next := run(93, 202)
	if next.TaskID != first.TaskID || next.ExecutionID == first.ExecutionID {
		t.Fatalf("expected new execution on existing task: %+v", next)
	}
	execution, err = s.store.GetExecutionByID(ctx, next.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	if message, _, err := s.executionInput(execution); err != nil || message != "Check examples" {
		t.Fatalf("did not reread issue: %q %v", message, err)
	}
	setAgentScript(t, s, `[ "$4" != "`+previous.SessionID+`" ]`)
	executeNext(t, s, "succeeded")
	current, err := s.store.GetTaskByID(ctx, first.TaskID)
	if err != nil || current.SessionID == "" || current.SessionID == previous.SessionID {
		t.Fatalf("expected a fresh session: %q %v", current.SessionID, err)
	}
}

func TestIntegrationRunIssueSubmodules(t *testing.T) {
	s := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		return githubRecurringIssue(w, r, "Check dependencies\nabi-keep-open: true\nabi-repo: owner/backend")
	})
	source := buildSubmoduleSourceFixture(t)
	s.remoteURL = func(string) string { return source }
	allowFixtureSubmodules(t)
	setAgentScript(t, s, `test -f dep/dep/README`)
	for _, body := range []string{
		`{"repository":"owner/tracker","issue":42,"run_id":90,"submodules":true}`,
		githubRun,
	} {
		if r := post(s.routes(), "/tasks/run", "key", body); r.Code != 202 {
			t.Fatalf("run: %d %s", r.Code, r.Body)
		}
		run := executeNext(t, s, "succeeded")
		task, err := s.store.GetTaskByID(t.Context(), run.TaskID)
		if err != nil || !task.Submodules {
			t.Fatalf("stored submodule setting: %t %v", task.Submodules, err)
		}
	}
}

func TestIntegrationRunEnablesSubmodules(t *testing.T) {
	s := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		return githubRecurringIssue(w, r, "Check dependencies\nabi-keep-open: true\nabi-repo: owner/backend")
	})
	source := buildSubmoduleSourceFixture(t)
	s.remoteURL = func(string) string { return source }
	run := func(id int, enable bool, want string) db.Task {
		t.Helper()
		body := fmt.Sprintf(`{"repository":"owner/tracker","issue":42,"run_id":%d,"submodules":%t}`, id, enable)
		if r := post(s.routes(), "/tasks/run", "key", body); r.Code != http.StatusAccepted {
			t.Fatalf("run: %d %s", r.Code, r.Body)
		}
		execution := executeNext(t, s, want)
		task, err := s.store.GetTaskByID(t.Context(), execution.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	setAgentScript(t, s, `test ! -e dep/.git
		touch .git/reused
		git config submodule.dep.url /missing`)
	first := run(91, false, "succeeded")
	if first.Submodules {
		t.Fatal("expected a task with submodules disabled")
	}
	setAgentScript(t, s, `touch .git/ran`)
	path := s.workspace(first).Path
	checkBlocked := func(task db.Task) {
		t.Helper()
		if task.Submodules || task.SessionID != first.SessionID {
			t.Fatal("activation changed the task before checkout succeeded")
		}
		for _, file := range []string{".git/ran", "dep/.git"} {
			if _, err := os.Lstat(filepath.Join(path, file)); !os.IsNotExist(err) {
				t.Fatalf("unexpected %s: %v", file, err)
			}
		}
	}
	// Local submodule URLs are forbidden until the test Git wrapper is installed.
	checkBlocked(run(92, true, "failed"))
	allowFixtureSubmodules(t)
	for i, file := range []string{"unfinished", "dep/README"} {
		blocker := filepath.Join(path, file)
		if err := os.WriteFile(blocker, []byte("private"), 0600); err != nil {
			t.Fatal(err)
		}
		checkBlocked(run(93+i, true, "cancelled"))
		if data, err := os.ReadFile(blocker); err != nil || string(data) != "private" {
			t.Fatalf("local work lost: %q %v", data, err)
		}
		if err := os.Remove(blocker); err != nil {
			t.Fatal(err)
		}
	}
	setAgentScript(t, s, `test -f .git/reused
		test -f dep/dep/README
		test -z "${GIT_CONFIG_COUNT+x}"
		git -c protocol.allow=never submodule update --remote --no-fetch --checkout >&2
		git -C dep/dep rev-parse --verify origin/HEAD >&2`)
	for i, enable := range []bool{true, false} {
		task := run(95+i, enable, "succeeded")
		if !task.Submodules || task.ID != first.ID || task.ExpectedSha != first.ExpectedSha {
			t.Fatalf("expected enabled submodules on the same task and commit: %s %t %s", task.ID, task.Submodules, task.ExpectedSha)
		}
	}
}

func TestIntegrationRunIssueRefreshesSubmoduleRefs(t *testing.T) {
	s := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		return githubRecurringIssue(w, r, "Check dependencies\nabi-keep-open: true\nabi-repo: owner/backend")
	})
	allowFixtureSubmodules(t)
	source, module := s.remoteURL(""), localRepository(t)
	sibling, err := filepath.Rel(source, module)
	if err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, module, "branch", "release")
	fixtureGit(t, source, "submodule", "add", "-b", "release", sibling, "dep")
	fixtureGit(t, source, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Pin release")
	pin := gitCommit(t, module, "HEAD")
	run := func(id int, want string) db.GetExecutionByIDRow {
		t.Helper()
		body := fmt.Sprintf(`{"repository":"owner/tracker","issue":42,"run_id":%d,"submodules":true}`, id)
		if r := post(s.routes(), "/tasks/run", "key", body); r.Code != http.StatusAccepted {
			t.Fatalf("run: %d %s", r.Code, r.Body)
		}
		return executeNext(t, s, want)
	}
	setAgentScript(t, s, `test "$(git -C dep rev-parse origin/release)" = "`+pin+`"
		touch .git/reused`)
	first := run(91, "succeeded")

	fixtureGit(t, module, "checkout", "release")
	fixtureGit(t, module, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "Advance release")
	tip := gitCommit(t, module, "HEAD")
	fixtureGit(t, module, "checkout", "main")
	s.cfg.Hooks.BeforeRun = filepath.Join(t.TempDir(), "check-refs.sh")
	hook := `set -eu
		test -f .git/reused
		test -z "${GIT_CONFIG_COUNT+x}"
		test "$(git -C dep rev-parse origin/release)" = "` + tip + `"
		test "$(git -C dep rev-parse origin/HEAD)" = "` + pin + `"
		test "$(git -C dep rev-parse HEAD)" = "` + pin + `"
		test -z "$(git status --porcelain)"`
	if err := os.WriteFile(s.cfg.Hooks.BeforeRun, []byte(hook), 0600); err != nil {
		t.Fatal(err)
	}
	setAgentScript(t, s, `test -z "${GIT_CONFIG_COUNT+x}"
		git -c protocol.allow=never submodule update --remote --no-fetch --checkout >&2
		test "$(git -C dep rev-parse HEAD)" = "`+tip+`"`)
	next := run(92, "publishing")
	if next.TaskID != first.TaskID || next.CandidateSha == "" {
		t.Fatalf("expected a pointer update on the original task: %s %s", next.TaskID, next.CandidateSha)
	}
}

func TestIntegrationSubmoduleFetchFailureBlocksFollowup(t *testing.T) {
	s := workerFixture(t)
	allowFixtureSubmodules(t)
	module := localRepository(t)
	source := s.remoteURL("")
	fixtureGit(t, source, "submodule", "add", module, "dep")
	fixtureGit(t, source, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Pin dependency")
	id := reserveSubmoduleIssueTask(t, s)
	setAgentScript(t, s, "test -f dep/README")
	executeNext(t, s, "succeeded")
	queueFollowup(t, s, id, "101")
	executeNext(t, s, "succeeded")

	missing := filepath.Join(t.TempDir(), "unavailable")
	if err := os.Rename(module, missing); err != nil {
		t.Fatal(err)
	}
	queueFollowup(t, s, id, "103")
	setAgentScript(t, s, "touch .git/ran")
	failed := executeNext(t, s, "failed")
	if reason := executionFailure(t, s, failed.ID); !strings.Contains(reason, "refresh submodule branches") {
		t.Fatalf("unexpected failure: %s", reason)
	}
	if err := os.Rename(missing, module); err != nil {
		t.Fatal(err)
	}
	queueFollowup(t, s, id, "104")
	setAgentScript(t, s, `test ! -e .git/ran && test -z "$(git status --porcelain)"`)
	executeNext(t, s, "succeeded")
}

func TestIntegrationRunPreservesUnpublishedWork(t *testing.T) {
	s := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		return githubRecurringIssue(w, r, "Check links\nabi-keep-open: true\nabi-repo: owner/backend")
	})
	setAgentScript(t, s, "echo previous-edits > README\nexit 1")
	previous := executeIssueFixture(t, s)
	ctx := t.Context()
	task, err := s.store.GetTaskByID(ctx, previous.TaskID)
	if err != nil || previous.Status != "failed" || task.SessionID == "" {
		t.Fatalf("previous execution: %s %v", previous.Status, err)
	}
	if r := post(s.routes(), "/tasks/run", "key", githubRun); r.Code != 202 {
		t.Fatalf("run: %d %s", r.Code, r.Body)
	}
	setAgentScript(t, s, "true")
	run := executeNext(t, s, "cancelled")
	pending, err := s.store.ListPendingComments(ctx, time.Now().Unix())
	if err != nil || len(pending) != 2 || pending[1].ID != run.ID {
		t.Fatalf("expected a result on the issue: %d %v", len(pending), err)
	}
	detail, err := s.resultText(pending[1])
	if err != nil || !strings.Contains(detail, "unpublished") || run.CandidateSha != "" {
		t.Fatalf("expected skip instead of publication: %q %v", detail, err)
	}
	current, err := s.store.GetTaskByID(ctx, task.ID)
	if err != nil || current.SessionID != task.SessionID {
		t.Fatalf("previous session lost: %q %v", current.SessionID, err)
	}
	data, err := os.ReadFile(filepath.Join(s.workspace(task).Path, "README"))
	if err != nil || string(data) != "previous-edits\n" {
		t.Fatalf("previous edits lost: %q %v", data, err)
	}
}

func TestIntegrationRunIssueAdmission(t *testing.T) {
	var body atomic.Value
	var closed atomic.Bool
	body.Store("Check links\nabi-keep-open: true\nabi-repo: owner/backend")
	s, store, _ := newIssueFixture(t, []string{"bob"}, func(w http.ResponseWriter, r *http.Request) bool {
		if closed.Load() && r.URL.Path == "/repos/owner/tracker/issues/42" {
			fmt.Fprint(w, `{"id":123,"number":42,"state":"closed"}`)
			return true
		}
		return githubRecurringIssue(w, r, body.Load().(string))
	})
	h := s.routes()
	if post(h, "/tasks/run", "wrong", githubRun).Code != 401 || post(h, "/tasks/run", "key", githubRun).Code != 403 {
		t.Fatal("missing key or author verification")
	}
	s.cfg.GitHub.AllowedUsers = []string{"alice"}
	closed.Store(true)
	if r := post(h, "/tasks/run", "key", githubRun); r.Code != 204 {
		t.Fatalf("closed issue: %d %s", r.Code, r.Body)
	}
	closed.Store(false)
	for _, invalid := range []string{
		`{"repository":"owner/tracker","issue":42,"run_id":91,"message":"inject"}`,
		`{"repository":"owner/tracker","project_id":7,"issue":42,"run_id":91}`,
		`{"repository":"owner/tracker","issue":42}`,
		`{"issue":42,"run_id":91}`,
	} {
		if r := post(h, "/tasks/run", "key", invalid); r.Code != 400 {
			t.Fatalf("invalid request %s: %d %s", invalid, r.Code, r.Body)
		}
	}
	for _, invalid := range []string{
		"Check links", "Check links\nabi-keep-open: false", "abi-keep-open: true",
		"Check links\nabi-keep-open: true\nabi-keep-open: true",
		strings.Repeat("x", common.MaxMessageBytes+1) + "\nabi-keep-open: true",
	} {
		body.Store(invalid)
		if r := post(h, "/tasks/run", "key", githubRun); r.Code != 400 {
			t.Fatalf("invalid issue: %d %s", r.Code, r.Body)
		}
	}
	if count, err := store.CountQueuedExecutions(t.Context()); count != 0 || err != nil {
		t.Fatalf("unexpected queue: %d %v", count, err)
	}
}

func TestIntegrationRunAutoMergeReceipt(t *testing.T) {
	s := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		return githubRecurringIssue(w, r, "Check links\nabi-keep-open: true\nabi-repo: owner/backend")
	})
	h := s.routes()
	first := post(h, "/tasks/run", "key", githubAutoRun)
	if first.Code != 202 {
		t.Fatalf("run: %d %s", first.Code, first.Body)
	}
	reopenFixture(t, s)
	if retry := post(h, "/tasks/run", "key", githubAutoRun); retry.Code != 202 || retry.Body.String() != first.Body.String() {
		t.Fatalf("retry: %d %s", retry.Code, retry.Body)
	}
	if changed := post(h, "/tasks/run", "key", githubRun); changed.Code != 409 {
		t.Fatalf("changed auto-merge: %d %s", changed.Code, changed.Body)
	}
	setAgentScript(t, s, "true")
	executeNext(t, s, "succeeded")
	if next := post(h, "/tasks/run", "key", strings.Replace(githubRun, "91", "92", 1)); next.Code != 202 {
		t.Fatalf("next run: %d %s", next.Code, next.Body)
	}
	setAgentScript(t, s, "echo updated > README")
	executeNext(t, s, "publishing")
	pending, err := s.store.ListPendingPublications(t.Context(), time.Now().Unix())
	if err != nil || len(pending) != 1 || pending[0].AutoMerge {
		t.Fatalf("auto-merge carried to next run: %+v %v", pending, err)
	}
}

func TestIntegrationRunAfterMerge(t *testing.T) {
	var recurring, merged atomic.Bool
	s, draft := publishedDraftFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.URL.Path == "/repos/owner/backend/pulls/12" && merged.Load():
			fmt.Fprint(w, `{"number":12,"state":"closed","base":{"repo":{"full_name":"owner/backend"}}}`)
		default:
			return recurring.Load() && githubRecurringIssue(w, r, "Check links\nabi-keep-open: true\nabi-repo: owner/backend")
		}
		return true
	})
	h := s.routes()
	recurring.Store(true)
	if r := post(h, "/tasks/run", "key", githubRun); r.Code != 204 {
		t.Fatalf("open draft: %d %s", r.Code, r.Body)
	}
	merged.Store(true)
	if r := post(h, "/tasks/run", "key", strings.Replace(githubRun, "91", "92", 1)); r.Code != 202 {
		t.Fatalf("closed draft without webhook: %d %s", r.Code, r.Body)
	}
	ctx := t.Context()
	if err := s.cleanFinalizedTasks(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	// A delayed webhook can arrive after cleanup resumes the queued run.
	const closure = `{"target":{"repository":"owner/backend","type":"pull_request","number":12},"reason":"pr_closed"}`
	if r := post(h, "/tasks/finalize", "key", closure); r.Code != 202 {
		t.Fatalf("delayed closure: %d %s", r.Code, r.Body)
	}
	setAgentScript(t, s, "true")
	claim, err := s.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.execute(ctx, claim.ID); err != nil {
		t.Fatal(err)
	}
	task, err := s.store.GetTaskByID(ctx, draft.Load().ID)
	if err != nil || task.Lifecycle != lifecycleOpen || !task.KeepOpen || task.PullNumber.Valid || task.Branch == draft.Load().Branch ||
		task.SessionID == "" || task.SessionID == draft.Load().SessionID {
		t.Fatalf("expected fresh workspace after merge: %+v %v", task, err)
	}
}

func recurringDraftFixture(t *testing.T) (*Service, *db.Task, *atomic.Bool) {
	t.Helper()
	var closed atomic.Bool
	s, draft := publishedDraftFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/repos/owner/backend/pulls/12" && closed.Load() {
			fmt.Fprint(w, `{"number":12,"state":"closed","base":{"repo":{"full_name":"owner/backend"}}}`)
			return true
		}
		return githubRecurringIssue(w, r, "Check links\nabi-keep-open: true\nabi-repo: owner/backend")
	})
	return s, draft.Load(), &closed
}

func TestIntegrationRunPreservesEditsAfterMerge(t *testing.T) {
	s, draft, closed := recurringDraftFixture(t)
	queueFollowup(t, s, draft.ID, "103")
	setAgentScript(t, s, "echo previous-edits > README\nexit 1")
	executeNext(t, s, "failed")
	closed.Store(true)
	if r := post(s.routes(), "/tasks/run", "key", githubRun); r.Code != 202 {
		t.Fatalf("run: %d %s", r.Code, r.Body)
	}
	if err := s.cleanFinalizedTasks(t.Context(), time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	setAgentScript(t, s, "true")
	executeNext(t, s, "cancelled")
	data, err := os.ReadFile(filepath.Join(s.workspace(*draft).Path, "README"))
	if err != nil || string(data) != "previous-edits\n" {
		t.Fatalf("previous edits lost: %q %v", data, err)
	}
}

func TestIntegrationRunReopenedPull(t *testing.T) {
	s, draft, closed := recurringDraftFixture(t)
	closed.Store(true)
	if r := post(s.routes(), "/tasks/run", "key", githubRun); r.Code != 202 {
		t.Fatalf("run: %d %s", r.Code, r.Body)
	}
	ctx := t.Context()
	if err := s.cleanFinalizedTasks(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	closed.Store(false)
	setAgentScript(t, s, "echo scheduled > README")
	run := executeNext(t, s, "cancelled")
	task, err := s.store.GetTaskByID(ctx, draft.ID)
	if err != nil || task.PullNumber.Int64 != 12 || task.Branch != draft.Branch || run.CandidateSha != "" {
		t.Fatalf("reopened review changed: %+v %v", task, err)
	}
}

func TestIntegrationRunBusyClosure(t *testing.T) {
	s, draft, closed := recurringDraftFixture(t)
	id := draft.ID
	queueFollowup(t, s, id, "103")
	queueFollowup(t, s, id, "104")
	closed.Store(true)
	const closure = `{"target":{"repository":"owner/backend","type":"pull_request","number":12},"reason":"pr_closed"}`
	if r := post(s.routes(), "/tasks/finalize", "key", closure); r.Code != 202 {
		t.Fatalf("closure: %d %s", r.Code, r.Body)
	}
	reopenFixture(t, s)
	ctx := t.Context()
	// Both queued comments target a now-closed review. Cleanup must wait for both outcomes.
	executeNext(t, s, "cancelled")
	if err := s.cleanFinalizedTasks(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	task, err := s.store.GetTaskByID(ctx, id)
	if err != nil || task.Lifecycle != lifecycleOpen || task.SessionID != draft.SessionID {
		t.Fatalf("premature cleanup: %s %v", task.Lifecycle, err)
	}
	executeNext(t, s, "cancelled")
	if err := s.cleanFinalizedTasks(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	task, err = s.store.GetTaskByID(ctx, id)
	if err != nil || task.Lifecycle != lifecycleFinalized || task.SessionID != "" {
		t.Fatalf("missed cleanup after queue drained: %s %v", task.Lifecycle, err)
	}
}

func TestIntegrationRunEditedIssue(t *testing.T) {
	const body = "Check links\nabi-keep-open: true\nabi-repo: owner/backend"
	var editor, verifiedBody atomic.Value
	editor.Store("mallory")
	verifiedBody.Store(body)
	s, _, _ := newIssueFixture(t, []string{"alice"}, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/repos/owner/tracker/issues/42":
			fmt.Fprintf(w, `{"id":123,"node_id":"test","number":42,"state":"open","user":{"login":"alice"},"body":%q,
				"created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z"}`, body)
		case "/graphql":
			fmt.Fprintf(w, `{"data":{"node":{"body":%q,"lastEditedAt":"2026-01-03T00:00:00Z","editor":{"login":%q,"__typename":"User"}}}}`, verifiedBody.Load(), editor.Load())
		default:
			return false
		}
		return true
	})
	h := s.routes()
	if r := post(h, "/tasks/run", "key", githubRun); r.Code != 403 {
		t.Fatalf("untrusted editor: %d %s", r.Code, r.Body)
	}
	editor.Store("alice")
	verifiedBody.Store("Different request\nabi-keep-open: true")
	if r := post(h, "/tasks/run", "key", githubRun); r.Code != 409 {
		t.Fatalf("changed during verification: %d %s", r.Code, r.Body)
	}
	verifiedBody.Store(body)
	if r := post(h, "/tasks/run", "key", githubRun); r.Code != 202 {
		t.Fatalf("trusted editor: %d %s", r.Code, r.Body)
	}
}

func TestIntegrationRunGitLabIssue(t *testing.T) {
	const body = "Update docs\nabi-keep-open: true"
	var widget, verifiedBody atomic.Value
	verifiedBody.Store(body)
	widget.Store(`"edited":true,"lastEditedBy":{"id":"gid://gitlab/User/2","username":"mallory"}`)
	gh := workerFixture(t)
	fixture := workerFixture(t)
	fixture.cfg.GitLab = gitLabTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/projects/7":
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/code","namespace":{"kind":"group"},"default_branch":"main","permissions":{"project_access":{"access_level":30}}}`)
		case "/api/v4/projects/7/issues/5":
			fmt.Fprintf(w, `{"id":123,"project_id":7,"iid":5,"state":"opened","author":{"id":1,"username":"alice"},"description":%q,
				"created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z"}`, body)
		case "/api/v4/users/1":
			fmt.Fprint(w, `{"id":1,"username":"alice","bot":false}`)
		case "/api/graphql":
			fmt.Fprintf(w, `{"data":{"workItem":{"widgets":[{},{"description":%q,%s}]}}}`, verifiedBody.Load(), widget.Load())
		case "/api/v4/projects/7/repository/branches/main":
			fmt.Fprint(w, `{"name":"main","commit":{"id":"2222222222222222222222222222222222222222"}}`)
		default:
			t.Errorf("unexpected GitLab request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})
	gl, err := NewService(fixture.cfg, fixture.store, fixture.logger)
	if err != nil {
		t.Fatal(err)
	}
	NewController(gh, gl)
	h := gl.routes()
	const run = `{"project_id":7,"issue":5,"run_id":91}`
	if r := post(h, "/tasks/run", "key", run); r.Code != 403 {
		t.Fatalf("untrusted edit: %d %s", r.Code, r.Body)
	}
	widget.Store(`"edited":false`)
	verifiedBody.Store("Different request\nabi-keep-open: true")
	if r := post(h, "/tasks/run", "key", run); r.Code != 409 {
		t.Fatalf("changed during verification: %d %s", r.Code, r.Body)
	}
	verifiedBody.Store(body)
	if r := post(h, "/tasks/run", "key", run); r.Code != 202 {
		t.Fatalf("unmodified description: %d %s", r.Code, r.Body)
	}
	claim, err := gl.claim(t.Context())
	if err != nil || claim.TargetRepository != "team/code" {
		t.Fatalf("GitLab task: %+v %v", claim, err)
	}
}

func TestIntegrationRunUntrustedDescription(t *testing.T) {
	for _, tt := range []struct{ author, value string }{
		{"other", "true"}, {"other", "invalid"}, {"maintainer", "true"},
	} {
		t.Run(tt.author+" "+tt.value, func(t *testing.T) {
			body := "Check links\nabi-keep-open: " + tt.value
			s, store, _ := newIssueFixture(t, []string{"maintainer"}, func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/repos/owner/tracker/issues/42":
					fmt.Fprintf(w, `{"id":123,"node_id":"test","number":42,"state":"open","user":{"login":%q},"body":%q}`, tt.author, body)
				case "/graphql":
					fmt.Fprintf(w, `{"data":{"node":{"body":%q,"editor":{"login":"other","__typename":"User"}}}}`, body)
				default:
					return false
				}
				return true
			})
			id := reserveFixture(t, s.routes())
			task, err := store.GetTaskByID(t.Context(), id)
			if err != nil || task.KeepOpen {
				t.Fatalf("untrusted description affected comment reservation: keepOpen=%v err=%v", task.KeepOpen, err)
			}
		})
	}
}
