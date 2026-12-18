package runner

import (
	"strings"
	"testing"
)

func TestGitCredentialsScopedToInstallation(t *testing.T) {
	w := Workspace{
		Remote:  "https://git.example.test:8443/lab/group/repo.git",
		GitBase: "https://git.example.test:8443/lab",
	}
	cmd := controllerCommand(t.Context(), t.TempDir(), w.auth("private"), "fetch", w.Remote)
	env := strings.Join(cmd.Env, "\n")
	if !strings.Contains(env, "GIT_CONFIG_KEY_0=http.https://git.example.test:8443/lab/.extraHeader\n") ||
		strings.Contains(env, "github.com") || strings.Contains(cmd.String(), "private") {
		t.Fatal("git credentials not scoped to the configured installation")
	}
}
