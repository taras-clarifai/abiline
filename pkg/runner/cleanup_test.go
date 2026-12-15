package runner

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"
)

func TestVerifyInactiveAllowsProcessGroupToFinish(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "/bin/cat")
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	superviseProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := verifyInactive(ctx, cmd); !errors.Is(err, context.Canceled) || !errors.Is(err, ErrProcessActive) {
		t.Errorf("cancelled check must preserve the active process state, got %v", err)
	}

	finished := make(chan error, 1)
	time.AfterFunc(50*time.Millisecond, func() {
		finished <- errors.Join(input.Close(), cmd.Wait())
	})
	inactiveErr := verifyInactive(ctx, cmd)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if inactiveErr != nil {
		t.Fatal(inactiveErr)
	}
}
