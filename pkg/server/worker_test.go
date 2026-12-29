package server

import (
	"errors"
	"testing"

	"gitlab.com/intmaker/abiline/pkg/runner"
)

func TestSafePhaseError(t *testing.T) {
	rejection := &runner.PublicationError{}
	private := errors.New("private Git diagnostic")
	for _, test := range []struct {
		name  string
		cause error
		want  error
	}{
		{
			name:  "active process takes precedence over publication rejection",
			cause: errors.Join(rejection, runner.ErrProcessActive),
			want:  runner.ErrProcessActive,
		},
		{
			name:  "active process takes precedence over Git output limit",
			cause: errors.Join(runner.ErrGitOutputLimit, runner.ErrProcessActive),
			want:  runner.ErrProcessActive,
		},
		{
			name:  "only the publication rejection is safe",
			cause: errors.Join(private, rejection),
			want:  rejection,
		},
		{
			name:  "only the recognized sentinel is safe",
			cause: errors.Join(private, runner.ErrConflictingIndex),
			want:  runner.ErrConflictingIndex,
		},
		{
			name:  "ignored files require operator intervention",
			cause: errors.Join(private, runner.ErrIgnoredFiles),
			want:  runner.ErrIgnoredFiles,
		},
		{
			name:  "unknown error uses the summary",
			cause: private,
			want:  errCandidate,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := safePhaseError(test.cause, errCandidate); got != test.want {
				t.Fatalf("safePhaseError returned %T %q, want %T %q", got, got, test.want, test.want)
			}
		})
	}
}
