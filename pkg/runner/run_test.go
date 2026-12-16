package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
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

func TestAgentEventReport(t *testing.T) {
	stream := `{"type":"step_start","sessionID":"ses_test"}
{"type":"text","sessionID":"ses_test","part":{"text":"Updated pagination. "}}
{"type":"text","sessionID":"ses_test","part":{"text":"Checks: passed."}}
{"type":"step_finish","sessionID":"ses_test"}`
	report, err := readAgentEvents(strings.NewReader(stream), "ses_test")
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
	report, err := readAgentEvents(strings.NewReader(stream), "ses_test")
	if err != nil || report != "Checks: passed." {
		t.Fatalf("unexpected report %q: %v", report, err)
	}
}

func TestAgentEventRejectsReportedFailure(t *testing.T) {
	stream := `{"type":"step_start","sessionID":"ses_test"}
{"type":"error","sessionID":"ses_test","error":{"message":"provider failed"}}`
	if _, err := readAgentEvents(strings.NewReader(stream), "ses_test"); !errors.Is(err, ErrAgentFailed) {
		t.Fatalf("expected run failure, got %v", err)
	}
}

func TestAgentLimitDoesNotExposeResponse(t *testing.T) {
	stream := `{"type":"error","sessionID":"ses_test","error":{"type":"provider.free-limit","message":"secret","status":429,"response":{"body":"secret"}}}`
	if _, err := readAgentEvents(strings.NewReader(stream), "ses_test"); !errors.Is(err, ErrAgentLimit) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("expected a safe usage limit error, got %v", err)
	}
}

func TestAgentEventDiscardsOversizedReport(t *testing.T) {
	stream := `{"type":"text","sessionID":"ses_test","part":{"text":"` + strings.Repeat("x", 32<<10) + `"}}
{"type":"text","sessionID":"ses_test","part":{"text":"y"}}`
	report, err := readAgentEvents(strings.NewReader(stream), "ses_test")
	if err != nil || report != "" {
		t.Fatalf("expected an empty report, got %d bytes: %v", len(report), err)
	}
}
