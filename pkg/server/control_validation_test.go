package server

import (
	"strings"
	"testing"

	"gitlab.com/intmaker/abiline/pkg/common"
)

func TestControlPayloadValidation(t *testing.T) {
	for _, request := range []common.ControlRequest{
		{
			Command:    common.ControlSkipped,
			SkipReason: "private CI output",
		},
		{
			Command:    common.ControlStop,
			SkipReason: common.SkipDispatch,
		},
	} {
		if validateControl(request) == nil {
			t.Errorf("accepted invalid failure report: %+v", request)
		}
	}
	for _, command := range []string{"status", "stop", "finish"} {
		t.Run(command, func(t *testing.T) {
			request := common.ControlRequest{
				Command: command,
			}
			if validateControl(request) != nil {
				t.Fatal("rejected standalone control")
			}
			request.Message = "extra"
			if validateControl(request) == nil {
				t.Error("accepted unexpected message")
			}
			request.Message = ""
			request.Context = "extra"
			if validateControl(request) == nil {
				t.Error("accepted unexpected context")
			}
		})
	}

	message := strings.Repeat("m", 8<<10)
	context := strings.Repeat("c", 32<<10)
	for _, test := range []struct {
		name, command, message, context string
		valid                           bool
	}{
		{"unknown command", "delete", "", "", false},
		{"restart active request", "restart", "", "", true},
		{"restart with context only", "restart", "", "discussion", false},
		{"blank restart", "restart", " \t\n", "discussion", false},
		{"restart without context", "restart", "try again", "", true},
		{"restart at limits", "restart", message, context, true},
		{"oversized prompt", "restart", message + "m", "", false},
		{"oversized context", "restart", "try again", context + "c", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := common.ControlRequest{
				Command: test.command,
				Message: test.message,
				Context: test.context,
			}
			if got := validateControl(request) == nil; got != test.valid {
				t.Fatalf("valid = %t, want %t", got, test.valid)
			}
		})
	}
}
