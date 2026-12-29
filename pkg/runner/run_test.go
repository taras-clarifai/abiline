package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
)

func TestRunOpenCodeCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	space := Workspace{Path: t.TempDir()}
	_, err := space.RunOpenCode(ctx, []string{"/bin/false"}, "", "ses_test", "", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestOpenCodeHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		space := Workspace{
			Logger: common.NewLoggerAtLevel(&logs, slog.LevelDebug),
		}
		ctx := common.WithLogScope(t.Context())
		common.LogAttrs(ctx).ExecutionID = "execution1"
		reader, writer := io.Pipe()
		defer reader.Close()
		go func() {
			defer writer.Close()
			time.Sleep(40 * time.Second)
			if _, err := io.WriteString(writer, `{"type":"step_start","sessionID":"ses_test"}
{"type":"tool_use","sessionID":"ses_test","part":{"tool":"shell","state":{"input":"private command"}}}
{"type":"step_finish","sessionID":"ses_test"}
{"type":"step_start","sessionID":"ses_test"}
{"type":"text","sessionID":"ses_test","part":{"text":"private reply"}}
`); err != nil {
				t.Error(err)
				return
			}
			time.Sleep(60 * time.Second)
			if _, err := io.WriteString(writer, `{"type":"tool_use","sessionID":"ses_test","part":{"tool":"private tool"}}
{"type":"private event","sessionID":"ses_test"}
{"type":"retry","attempt":1}
`); err != nil {
				t.Error(err)
				return
			}
			time.Sleep(25 * time.Second)
		}()
		report, err := space.readAgentEvents(ctx, reader, "ses_test")
		if err != nil || report != "private reply" {
			t.Fatalf("unexpected report %q: %v", report, err)
		}
		time.Sleep(time.Minute)
		if strings.Contains(logs.String(), "private") {
			t.Fatal("logged OpenCode content")
		}
		decoder := json.NewDecoder(&logs)
		check := func(elapsed, quiet, steps, tools float64, lastEvent, lastTool string) {
			t.Helper()
			var event map[string]any
			if err := decoder.Decode(&event); err != nil {
				t.Fatalf("missing heartbeat at %vs: %v", elapsed, err)
			}
			if event["msg"] != "OpenCode heartbeat" || event["level"] != "DEBUG" || event["execution_id"] != "execution1" ||
				event["session_id"] != "ses_test" || event["elapsed_seconds"] != elapsed || event["quiet_seconds"] != quiet ||
				event["steps"] != steps || event["tool_calls"] != tools || event["last_event"] != lastEvent || event["last_tool"] != lastTool {
				t.Fatalf("unexpected heartbeat at %vs: %v", elapsed, event)
			}
		}
		check(30, 30, 0, 0, "none", "none")
		check(60, 20, 2, 1, "text", "shell")
		check(90, 50, 2, 1, "text", "shell")
		check(120, 20, 2, 2, "other", "other")
		if decoder.More() {
			t.Fatal("unexpected logs after OpenCode finished")
		}
	})
}

func TestAgentEventReport(t *testing.T) {
	stream := `{"type":"step_start","sessionID":"ses_test"}
{"type":"text","sessionID":"ses_test","part":{"text":"Updated pagination. "}}
{"type":"text","sessionID":"ses_test","part":{"text":"Checks: passed."}}
{"type":"step_finish","sessionID":"ses_test"}`
	report, err := (Workspace{}).readAgentEvents(t.Context(), strings.NewReader(stream), "ses_test")
	if err != nil || report != "Updated pagination. Checks: passed." {
		t.Fatalf("unexpected report %q: %v", report, err)
	}
}

func TestAgentReportAfterBackgroundTask(t *testing.T) {
	stream := `{"type":"step_start","sessionID":"ses_test"}
{"type":"text","sessionID":"ses_test","part":{"text":"Checks: pending."}}
{"type":"step_finish","sessionID":"ses_test","part":{"reason":"stop"}}
{"type":"step_start","sessionID":"ses_test"}
{"type":"text","sessionID":"ses_test","part":{"text":"Checks: passed."}}
{"type":"step_finish","sessionID":"ses_test","part":{"reason":"stop"}}`
	report, err := (Workspace{}).readAgentEvents(t.Context(), strings.NewReader(stream), "ses_test")
	if err != nil || report != "Checks: passed." {
		t.Fatalf("unexpected report %q: %v", report, err)
	}
}

func TestAgentEventRejectsReportedFailure(t *testing.T) {
	stream := `{"type":"step_start","sessionID":"ses_test"}
{"type":"error","sessionID":"ses_test","error":{"message":"provider failed"}}`
	if _, err := (Workspace{}).readAgentEvents(t.Context(), strings.NewReader(stream), "ses_test"); !errors.Is(err, ErrAgentFailed) {
		t.Fatalf("expected run failure, got %v", err)
	}
}

func TestAgentAuthenticationFailure(t *testing.T) {
	for _, detail := range []string{
		`{"type":"provider.auth","message":"private response"}`,
		`{"type":"provider.auth","status":401,"message":"private response"}`,
		`{"type":"unknown","status":401}`,
		`{"type":"unknown","message":"Request failed: 401"}`,
	} {
		stream := `{"type":"error","sessionID":"ses_test","error":` + detail + `}`
		_, err := (Workspace{}).readAgentEvents(t.Context(), strings.NewReader(stream), "ses_test")
		if err == nil || !strings.Contains(err.Error(), "provider authentication failed") || strings.Contains(err.Error(), "private") {
			t.Errorf("expected a safe authentication error for %s, got %v", detail, err)
		}
	}
	for _, detail := range []string{
		`{"type":"tool.execution","message":"Request failed: 401"}`,
		`{"type":"unknown","message":"Request failed: 401 private response"}`,
		`{"status":500,"message":"Request failed: 401"}`,
		`{"type":"unknown","response":{"body":"Request failed: 401"}}`,
	} {
		stream := `{"type":"error","sessionID":"ses_test","error":` + detail + `}`
		if _, err := (Workspace{}).readAgentEvents(t.Context(), strings.NewReader(stream), "ses_test"); !errors.Is(err, ErrAgentFailed) {
			t.Errorf("expected generic failure for %s, got %v", detail, err)
		}
	}
}

func TestAgentLimitDoesNotExposeResponse(t *testing.T) {
	stream := `{"type":"error","sessionID":"ses_test","error":{"type":"provider.free-limit","message":"secret","status":429,"response":{"body":"secret"}}}`
	if _, err := (Workspace{}).readAgentEvents(t.Context(), strings.NewReader(stream), "ses_test"); !errors.Is(err, ErrAgentLimit) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("expected a safe usage limit error, got %v", err)
	}
}

func TestAgentEventDiscardsOversizedReport(t *testing.T) {
	stream := `{"type":"text","sessionID":"ses_test","part":{"text":"` + strings.Repeat("x", 32<<10) + `"}}
{"type":"text","sessionID":"ses_test","part":{"text":"y"}}`
	report, err := (Workspace{}).readAgentEvents(t.Context(), strings.NewReader(stream), "ses_test")
	if err != nil || report != "" {
		t.Fatalf("expected an empty report, got %d bytes: %v", len(report), err)
	}
}

func TestOpenCodeSessionSupervisesForegroundChild(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(t.TempDir(), "opencode")
	const script = `#!/bin/sh
if [ "$1" = api ]; then
    printf '{"data":{"id":"%s","location":{"directory":"%s"}}}\n' "${4##*/}" "$PWD"
    exit 0
fi
exec sleep 300
`
	if err := os.WriteFile(launcher, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	space := Workspace{Path: dir}
	cmd, err := space.OpenCodeSession(t.Context(), []string{launcher}, "ses_test")
	if err != nil {
		t.Fatal(err)
	}
	if cmd.SysProcAttr == nil ||
		cmd.SysProcAttr.Pdeathsig != syscall.SIGKILL ||
		cmd.SysProcAttr.Setpgid {
		t.Fatalf("OpenCodeSession must set Pdeathsig=SIGKILL without Setpgid on the TUI command, got %+v", cmd.SysProcAttr)
	}
}
