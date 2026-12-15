package runner

import (
	"errors"
	"strings"
	"testing"
)

func TestPushRejectionReportsOnlyKnownReasons(t *testing.T) {
	for _, test := range []struct{ status, reason string }{
		{"[remote rejected] (refusing to allow a Personal Access Token to create or update workflow `.github/workflows/private.yml` without `workflows` permission)", "Workflows write permission"},
		{"[remote rejected] (private message)", "remote refused"},
		{"[rejected] (non-fast-forward)", "non-fast-forward"},
	} {
		err := pushRejection(test.status, "remote: private data")
		if !errors.Is(err, ErrPushRejected) || !strings.Contains(err.Error(), test.reason) || strings.Contains(err.Error(), "private") {
			t.Errorf("unexpected rejection: %v", err)
		}
	}
}
