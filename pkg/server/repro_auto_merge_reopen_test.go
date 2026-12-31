//go:build integration

package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestIntegrationRunAutoMergeReopenBounce reproduces the close->reopen bounce during an
// auto-merge publication. While the provider processes the enablePullRequestAutoMerge
// mutation, the linked PR is closed (latching pr_closed through the closure webhook) and
// immediately reopened before the mutation responds.
//
// The pr_closed latch is set while the execution is still publishing, so
// FinalizeClosedPullIfIdle is a no-op at webhook time. When publication then observes the
// PR open again, the stale latch must be cleared so the subsequent FinalizeClosedPullIfIdle
// (run by recordOutcome once the execution finishes) cannot tear down the keep-open task
// and its preserved session while the PR is open.
//
// Before the fix, recordPublicationResult skipped ClearLinkedPullClosed whenever
// execution.AutoMerge was set, so the stale latch survived and finalized the task.
func TestIntegrationRunAutoMergeReopenBounce(t *testing.T) {
	const body = "Check links\nabi-keep-open: true\nabi-repo: owner/backend"
	var head, branch, pull atomic.Value
	var creates, requests atomic.Int32
	var handler http.Handler
	s := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if b, ok := strings.CutPrefix(r.URL.Path, "/repos/owner/backend/branches/"); ok {
			fmt.Fprintf(w, `{"name":%q,"commit":{"sha":%q}}`, b, head.Load())
			return true
		}
		switch r.URL.Path {
		case "/repos/owner/backend":
			fmt.Fprint(w, `{"full_name":"owner/backend","default_branch":"main","permissions":{"push":true},
				"allow_squash_merge":true,"allow_rebase_merge":true}`)
		case "/graphql":
			var req struct {
				Query     string
				Variables struct{ Input map[string]string }
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			if strings.Contains(req.Query, "isInMergeQueue") && !strings.Contains(req.Query, "mutation") {
				githubQueueStatus(w, branch.Load().(string), head.Load().(string), true)
				return true
			}
			if !strings.Contains(req.Query, "enablePullRequestAutoMerge") {
				return githubRecurringIssue(w, r, body)
			}
			requests.Add(1)
			input := req.Variables.Input
			if input["pullRequestId"] != "pr12" || input["expectedHeadOid"] != head.Load() || input["mergeMethod"] != "SQUASH" ||
				!strings.Contains(req.Query, "baseRefName") || !strings.Contains(req.Query, "headRefOid") {
				t.Errorf("wrong auto-merge target: %+v", input)
			}
			// Close the linked PR, latch pr_closed via the closure webhook, then reopen.
			pull.Store(strings.Replace(pull.Load().(string), `"open"`, `"closed"`, 1))
			const closure = `{"target":{"repository":"owner/backend","type":"pull_request","number":12},"reason":"pr_closed"}`
			if got := post(handler, "/tasks/finalize", "key", closure); got.Code != 202 {
				t.Errorf("closure: %d %s", got.Code, got.Body)
			}
			pull.Store(strings.Replace(pull.Load().(string), `"closed"`, `"open"`, 1))
			fmt.Fprintf(w, `{"data":{"enablePullRequestAutoMerge":{"pullRequest":{
				"id":"pr12","baseRefName":"main","headRefName":%q,"headRefOid":%q,"isInMergeQueue":true}}}}`,
				branch.Load(), head.Load())
		case "/repos/owner/backend/pulls":
			if r.Method == http.MethodGet {
				existing, _ := pull.Load().(string)
				fmt.Fprint(w, "["+existing+"]")
				return true
			}
			creates.Add(1)
			var req struct {
				Body, Head, Base string
				Draft            bool
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Draft ||
				!strings.HasPrefix(req.Body, "Related to owner/tracker#42\n") {
				t.Errorf("unexpected PR: %+v %v", req, err)
			}
			branch.Store(req.Head)
			pull.Store(fmt.Sprintf(`{"node_id":"pr12","number":12,"state":"open","draft":false,"body":%q,
				"base":{"ref":%q,"repo":{"full_name":"owner/backend"}},
				"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`,
				req.Body, req.Base, req.Head, head.Load()))
			fmt.Fprint(w, pull.Load())
		case "/repos/owner/backend/pulls/12":
			fmt.Fprint(w, pull.Load())
		default:
			return githubRecurringIssue(w, r, body)
		}
		return true
	})
	handler = s.routes()
	if r := post(handler, "/tasks/run", "key", githubAutoRun); r.Code != 202 {
		t.Fatalf("run: %d %s", r.Code, r.Body)
	}
	setAgentScript(t, s, "echo updated > README")
	execution := executeNext(t, s, "publishing")
	head.Store(execution.CandidateSha)
	ctx := t.Context()
	before, err := s.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	if err := s.publishPending(ctx, now); err != nil {
		t.Fatal(err)
	}
	result, err := s.store.GetExecutionByID(ctx, execution.ID)
	if err != nil || result.Status != "succeeded" || result.PullNumber.Int64 != 12 {
		t.Fatalf("publication did not succeed: status=%s pull=%v err=%v", result.Status, result.PullNumber, err)
	}
	task, err := s.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil || task.Lifecycle != lifecycleOpen || task.SessionID != before.SessionID || task.SessionID == "" {
		t.Fatalf("expected open task with preserved session after close->reopen bounce: lifecycle=%s reason=%v session=%q before=%q err=%v",
			task.Lifecycle, task.FinalizationReason, task.SessionID, before.SessionID, err)
	}
	if task.FinalizationReason.Valid {
		t.Fatalf("stale pr_closed marker survived auto-merge reopen bounce: %v", task.FinalizationReason)
	}
	if task.PullNumber.Int64 != 12 || !task.KeepOpen {
		t.Fatalf("linked PR or keep-open changed: pull=%v keep_open=%v", task.PullNumber, task.KeepOpen)
	}
	if requests.Load() != 1 || creates.Load() != 1 {
		t.Fatalf("created %d PRs, requested auto-merge %d times", creates.Load(), requests.Load())
	}
}
