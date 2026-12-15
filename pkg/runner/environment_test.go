package runner

import (
	"slices"
	"testing"
)

func TestProcessEnvironment(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ABI_AGENT_API_KEY", "controller-only")
	t.Setenv("WRAPPER_CONFIG_DIR", "/example")
	env, err := processEnvironment(map[string]string{"TASK_VALUE": "task"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(env, []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + home, "LANG=C.UTF-8", "TASK_VALUE=task"}) {
		t.Fatal("expected only the base environment and explicit task values")
	}
}
