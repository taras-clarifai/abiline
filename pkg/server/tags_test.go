//go:build integration

package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

func environmentCommand(t *testing.T, variables map[string]string) []string {
	t.Helper()
	data, err := json.Marshal(variables)
	if err != nil {
		t.Fatal(err)
	}
	return []string{"/bin/sh", "-c", `printf '%s' "$1"`, "setup", string(data)}
}

func reserveTagged(t *testing.T, s *Service, tag string) string {
	t.Helper()
	body := strings.Replace(initIssue, "{", fmt.Sprintf(`{"tag":%q,`, tag), 1)
	response := post(s.Handler(), "/tasks/init", "key", body)
	var reply common.InitResponse
	if err := json.Unmarshal(response.Body.Bytes(), &reply); err != nil || response.Code != http.StatusOK || reply.Tag != tag {
		t.Fatalf("init: %d %s (%v)", response.Code, response.Body, err)
	}
	return reply.TaskID
}

func TestIntegrationReserveTaskTag(t *testing.T) {
	s, _, _ := newIssueFixture(t, nil)
	s.cfg.TaskTags = map[string]TaskTagConfig{
		"db":    {Setup: []string{"/bin/true"}},
		"cache": {Cleanup: []string{"/bin/true"}},
	}
	for _, invalid := range []string{
		`"unknown"`, `"db,cache"`, `["db","cache"]`, `null`, `"db","tag":"cache"`, `"","Tag":"db"`, `"unknown","tag":"db"`,
	} {
		body := strings.Replace(initIssue, "{", `{"tag":`+invalid+`,`, 1)
		if reply := post(s.Handler(), "/tasks/init", "key", body); reply.Code != http.StatusBadRequest {
			t.Fatalf("init with %s: %d", invalid, reply.Code)
		}
	}
	id := reserveTagged(t, s, "db")
	body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"100"},"message":"first"}`, id)
	if reply := post(s.Handler(), "/tasks", "key", body); reply.Code != http.StatusAccepted {
		t.Fatal(reply.Body.String())
	}
	store := reopenFixture(t, s)
	for _, tag := range []string{"", "cache"} {
		followup := strings.Replace(initIssue, "{", fmt.Sprintf(`{"tag":%q,`, tag), 1)
		reply := post(s.Handler(), "/tasks/init", "key", followup)
		var receipt common.InitResponse
		if err := json.Unmarshal(reply.Body.Bytes(), &receipt); err != nil || receipt.TaskID != id || receipt.Tag != "db" {
			t.Fatalf("follow-up with tag %q lost the saved task or tag: %s (%v)", tag, reply.Body, err)
		}
	}
	task, err := store.GetTaskByID(t.Context(), id)
	if err != nil || task.Tag != "db" {
		t.Fatalf("saved tag changed on follow-up: %s, %v", task.Tag, err)
	}
}

func TestIntegrationRejectWorkflowSetup(t *testing.T) {
	for _, tag := range []string{"", "db"} {
		s, _, _ := newIssueFixture(t, nil)
		s.cfg.TaskTags = map[string]TaskTagConfig{"db": {Setup: []string{"/bin/true"}}}
		id := reserveTagged(t, s, tag)
		submit := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
			"event":{"type":"issue_comment","id":"100"},"message":"first"}`, id)
		for _, field := range []string{
			`"setup":{"environment":{"URL":"client"}}`, `"setup":{"cleanup":"exit 0"}`, `"setup":null`,
			`"environment":{"URL":"client"}`, `"cleanup":"exit 0"`,
		} {
			body := strings.Replace(submit, "{", "{"+field+",", 1)
			if reply := post(s.Handler(), "/tasks", "key", body); reply.Code != http.StatusBadRequest {
				t.Errorf("tag %q, submitted %s: %d", tag, field, reply.Code)
			}
		}
	}
}

func TestIntegrationTagSourceRepository(t *testing.T) {
	s, _, _ := newIssueFixture(t, nil)
	s.cfg.TaskTags = map[string]TaskTagConfig{
		"restricted": {
			Repositories: []string{"Owner/Tracker"},
			Setup:        []string{"/bin/true"},
		},
		"allowed": {
			Repositories: []string{"Owner/Other", "Owner/Backend"},
			Setup:        []string{"/bin/true"},
		},
	}
	for _, field := range []string{"source", "new_issue_source"} {
		body := strings.Replace(initIssue, `"source"`, `"tag":"restricted","`+field+`"`, 1)
		if reply := post(s.Handler(), "/tasks/init", "key", body); reply.Code != http.StatusForbidden {
			t.Fatalf("allowed tag for tracker instead of %s: %d %s", field, reply.Code, reply.Body)
		}
	}
	reserveTagged(t, s, "allowed")
}

func runTaggedExecution(t *testing.T, s *Service, id, event, want string) {
	t.Helper()
	body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":%q},"message":"work"}`, id, event)
	handler := s.Handler()
	queued := post(handler, "/tasks", "key", body)
	if queued.Code != http.StatusAccepted || post(handler, "/tasks", "key", body).Body.String() != queued.Body.String() {
		t.Fatalf("submit or replay failed: %d %s", queued.Code, queued.Body)
	}
	ctx := t.Context()
	claim, err := s.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.execute(ctx, claim.ID); err != nil {
		t.Fatal(err)
	}
	execution, err := s.store.GetExecutionByEvent(ctx, db.GetExecutionByEventParams{
		TargetRepository: "owner/tracker",
		EventType:        eventIssueComment,
		EventID:          event,
	})
	if err != nil || execution.Status != want {
		t.Fatalf("event %s: got %q, want %q (%v)", event, execution.Status, want, err)
	}
}

func TestIntegrationTaskTagLifecycle(t *testing.T) {
	s := workerFixture(t)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PG_ADMIN_PASSWORD", "controller-only")
	s.cfg.Hooks.TimeoutSeconds = 3
	s.cfg.Hooks.AfterCreate = filepath.Join(dir, "after-create.sh")
	if err := os.WriteFile(s.cfg.Hooks.AfterCreate, []byte(`test "$DSN" = protected-value && echo hook >> "$HOME/order"`), 0600); err != nil {
		t.Fatal(err)
	}
	s.cfg.TaskTags = map[string]TaskTagConfig{
		"pg": {
			Setup: []string{"/bin/sh", "-euc", `
				test "$PWD" = /
				test -z "${PG_ADMIN_PASSWORD+x}"
				echo "pg $1" >> "$HOME/order"
				echo '{"DSN":"protected-value"}'`, "setup"},
			Cleanup: []string{"/bin/sh", "-euc", `
				test "$DSN" = protected-value
				echo "drop-pg $1" >> "$HOME/order"
				if [ ! -e "$HOME/retry" ]; then touch "$HOME/retry"; exit 1; fi`, "cleanup"},
		},
		"unused": {Setup: []string{"/bin/false"}},
	}
	s.cfg.Agent.OpenCodeCommand = []string{"/bin/sh", "-euc", `
		test "$DSN" = protected-value
		test -z "${PG_ADMIN_PASSWORD+x}"
		echo agent >> "$HOME/order"
		printf '{"type":"step_finish","sessionID":"%s"}\n' "$4"`, "agent"}
	id := reserveTagged(t, s, "pg")
	reopenFixture(t, s)
	runTaggedExecution(t, s, id, "100", "succeeded")
	store := reopenFixture(t, s)
	runTaggedExecution(t, s, id, "103", "succeeded")
	ctx := t.Context()
	task, err := store.GetTaskByID(ctx, id)
	if err != nil || len(task.SetupEnvironment) == 0 || bytes.Contains(task.SetupEnvironment, []byte("protected-value")) {
		t.Fatalf("environment was not protected: %v", err)
	}
	now := time.Now().Unix() + s.cfg.Environment.TTLSeconds + 1
	if err := s.expireTasks(ctx, now); err != nil {
		t.Fatal(err)
	}
	tag := s.cfg.TaskTags["pg"]
	s.cfg.TaskTags["pg"] = TaskTagConfig{Setup: tag.Setup}
	store = reopenFixture(t, s)
	if err := s.cleanFinalizedTasks(ctx, now); err != nil {
		t.Fatal(err)
	}
	pending, err := store.GetTaskByID(ctx, id)
	if err != nil || pending.Lifecycle != "finalizing" || !bytes.Equal(pending.SetupEnvironment, task.SetupEnvironment) {
		t.Fatalf("missing cleanup command lost saved state: %s (%v)", pending.Lifecycle, err)
	}
	s.cfg.TaskTags["pg"] = tag
	if err := s.cleanFinalizedTasks(ctx, now+600); err != nil {
		t.Fatal(err)
	}
	store = reopenFixture(t, s)
	if err := s.cleanFinalizedTasks(ctx, now+3600); err != nil {
		t.Fatal(err)
	}
	task, err = store.GetTaskByID(ctx, id)
	if err != nil || task.Lifecycle != "finalized" || task.SetupEnvironment != nil {
		t.Fatalf("cleanup: %s (%v)", task.Lifecycle, err)
	}
	order, err := os.ReadFile(filepath.Join(dir, "order"))
	want := fmt.Sprintf("pg %s\nhook\nagent\nagent\ndrop-pg %s\ndrop-pg %s\n", id, id, id)
	if err != nil || string(order) != want {
		t.Fatalf("execution order %q, want %q (%v)", order, want, err)
	}
	runTaggedExecution(t, s, id, "104", "succeeded")
	order, err = os.ReadFile(filepath.Join(dir, "order"))
	if err != nil || string(order) != want+"pg "+id+"\nhook\nagent\n" {
		t.Fatalf("setup after cleanup: %q (%v)", order, err)
	}
}

func TestIntegrationFailedTagSetup(t *testing.T) {
	for name, script := range map[string]string{
		"reserved":    `echo '{"BOX_CONFIG":"unsafe"}'`,
		"passthrough": `echo '{"AGENT_TOKEN":"unsafe"}'`,
		"duplicate":   `echo '{"MODE":"first","M\u004fDE":"second"}'`,
		"invalid":     `echo '{'`,
		"trailing":    `echo '{} {}'`,
		"null":        `echo '{"MODE":null}'`,
		"oversized":   `printf '{}%262143s' ''`,
		"failed":      `echo '{"MODE":"first"}'; exit 1`,
	} {
		t.Run(name, func(t *testing.T) { testFailedTagSetup(t, script) })
	}
}

func testFailedTagSetup(t *testing.T, script string) {
	t.Helper()
	s := workerFixture(t)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	s.cfg.Environment.ReservedPrefixes = []string{"BOX_"}
	s.cfg.Agent.PassthroughEnvironment = []string{"AGENT_TOKEN"}
	s.cfg.Hooks.TimeoutSeconds = 3
	s.cfg.Agent.OpenCodeCommand = []string{"/bin/sh", "-c", `touch "$HOME/agent"`}
	s.cfg.TaskTags = map[string]TaskTagConfig{
		"db": {
			Setup:   []string{"/bin/sh", "-ec", `echo start >> "$HOME/order"; ` + script},
			Cleanup: []string{"/bin/sh", "-ec", `test -z "${MODE+x}"; echo cleanup >> "$HOME/order"`},
		},
	}
	id := reserveTagged(t, s, "db")
	runTaggedExecution(t, s, id, "100", "failed")
	reopenFixture(t, s)
	runTaggedExecution(t, s, id, "103", "failed")
	if _, err := os.Stat(filepath.Join(dir, "agent")); !os.IsNotExist(err) {
		t.Fatal("agent started despite incomplete setup")
	}
	now := time.Now().Unix() + s.cfg.Environment.TTLSeconds + 1
	if err := s.expireTasks(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if err := s.cleanFinalizedTasks(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if order, err := os.ReadFile(filepath.Join(dir, "order")); err != nil || string(order) != "start\ncleanup\n" {
		t.Fatalf("failed setup must not repeat and must be cleaned up: %q, %v", order, err)
	}
}

func TestIntegrationTaggedClosureBeforeExecution(t *testing.T) {
	for _, withSetup := range []bool{false, true} {
		s, store, closed := newIssueFixture(t, nil)
		s.cfg.Hooks.TimeoutSeconds = 3
		dir := t.TempDir()
		t.Setenv("HOME", dir)
		tag := TaskTagConfig{
			Cleanup: []string{"/bin/sh", "-ec", `echo "$1" > "$HOME/cleaned"; head -c 300000 /dev/zero`, "cleanup"},
		}
		if withSetup {
			tag.Setup = []string{"/bin/false"}
		}
		s.cfg.TaskTags = map[string]TaskTagConfig{"db": tag}
		id := reserveTagged(t, s, "db")
		body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
			"event":{"type":"issue_comment","id":"100"},"message":"first"}`, id)
		if reply := post(s.Handler(), "/tasks", "key", body); reply.Code != http.StatusAccepted {
			t.Fatal(reply.Body.String())
		}
		closed.Store(true)
		finalize := `{"target":{"repository":"owner/tracker","type":"issue","number":42},"reason":"issue_closed"}`
		if reply := post(s.Handler(), "/tasks/finalize", "key", finalize); reply.Code != http.StatusAccepted {
			t.Fatal(reply.Body.String())
		}
		ctx := t.Context()
		now := time.Now().Unix()
		delete(s.cfg.TaskTags, "db")
		if err := s.cleanFinalizedTasks(ctx, now); err != nil {
			t.Fatal(err)
		}
		task, err := store.GetTaskByID(ctx, id)
		if err != nil || withSetup && task.Lifecycle != "finalized" || !withSetup && task.Lifecycle != "finalizing" {
			t.Fatalf("missing tag, setup configured=%t: %s (%v)", withSetup, task.Lifecycle, err)
		}
		s.cfg.TaskTags["db"] = tag
		if err := s.cleanFinalizedTasks(ctx, now+3600); err != nil {
			t.Fatal(err)
		}
		task, err = store.GetTaskByID(ctx, id)
		if err != nil || task.Lifecycle != "finalized" {
			t.Fatalf("closure did not complete: %s (%v)", task.Lifecycle, err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "cleaned"))
		if withSetup && !os.IsNotExist(err) || !withSetup && (err != nil || string(data) != id+"\n") {
			t.Fatalf("cleanup for unstarted setup=%t: %q (%v)", withSetup, data, err)
		}
	}
}
