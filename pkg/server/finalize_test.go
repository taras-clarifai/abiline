package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"gitlab.com/intmaker/abiline/pkg/common"
)

func TestMaintenanceBatchStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := runBatch(ctx, 0, []int{1, 2}, func(_ context.Context, item int, _ int64) error {
		if item != 1 {
			t.Fatal("started another maintenance item after shutdown")
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestMaintenanceBatchKeepsFailedItemLogContext(t *testing.T) {
	ctx := common.WithLogScope(t.Context())
	common.LogAttrs(ctx).Operation = "test operation"
	failure := errors.New("maintenance item failed")
	err := runBatch(ctx, 0, []string{"first", "second"}, func(ctx context.Context, taskID string, _ int64) error {
		common.LogAttrs(ctx).TaskID = taskID
		if taskID == "first" {
			common.LogAttrs(ctx).ExecutionID = "first-execution"
			return nil
		}
		return failure
	})
	if !errors.Is(err, failure) {
		t.Fatalf("expected batch failure, got %v", err)
	}

	var logs bytes.Buffer
	logger := common.NewLogger(&logs)
	logger.WarnContext(batchLogContext(ctx, err), "failed")
	logger.WarnContext(ctx, "batch")
	decoder := json.NewDecoder(&logs)
	var failed, batch map[string]any
	if err := decoder.Decode(&failed); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&batch); err != nil {
		t.Fatal(err)
	}
	if failed["operation"] != "test operation" || failed["task_id"] != "second" || failed["execution_id"] != nil {
		t.Fatalf("unexpected failure log: %v", failed)
	}
	if batch["operation"] != "test operation" || batch["task_id"] != nil || batch["execution_id"] != nil {
		t.Fatalf("unexpected batch log: %v", batch)
	}
}
