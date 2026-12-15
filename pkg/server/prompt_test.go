package server

import (
	"testing"
	"text/template"

	"gitlab.com/intmaker/abiline/pkg/db"
)

func TestRenderPromptUsesExecutionTarget(t *testing.T) {
	cipher, err := db.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{
		cfg: &Config{
			IssueTemplate: template.Must(template.New("issue").Parse("issue\n" + defaultPrompt)),
			PRTemplate:    template.Must(template.New("pr").Parse("review\n" + defaultPrompt)),
		},
		cipher: cipher,
	}
	const (
		id      = "exec_fixture"
		message = "Keep {{ .UserRequest }} literal."
	)
	for _, test := range []struct {
		name       string
		targetType string
		context    string
		want       string
	}{
		{
			name:       "issue",
			targetType: targetIssue,
			context:    "Context: {{ .TaskContext }}",
			want:       "issue\n" + message + "\n\nContext: {{ .TaskContext }}",
		},
		{
			name:       "pullRequest",
			targetType: targetPull,
			want:       "review\n" + message + "\n\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			prompt, err := service.renderPrompt(db.GetExecutionByIDRow{
				ID:         id,
				TargetType: test.targetType,
				Message:    cipher.Seal("executions", id, "message", message),
				Context:    cipher.Seal("executions", id, "context", test.context),
			})
			if err != nil || prompt != test.want {
				t.Fatalf("prompt = %q, want %q (%v)", prompt, test.want, err)
			}
		})
	}
}
