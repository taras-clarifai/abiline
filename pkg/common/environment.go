package common

import (
	"regexp"
	"strings"
)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func ValidateEnvironmentName(name string) bool {
	if !envName.MatchString(name) || len(name) > 128 {
		return false
	}
	switch name {
	case "ABI_AGENT_API_KEY", "GITHUB_PAT", "TASK_ENCRYPTION_KEY", "STATE_DIRECTORY",
		"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TERM", "LANG",
		"BASH_ENV", "ENV", "BASHOPTS", "SHELLOPTS", "CDPATH", "IFS", "GLOBIGNORE",
		"SUDO_USER", "GLIBC_TUNABLES", "LOCPATH", "GCONV_PATH":
		return false
	}
	for _, prefix := range []string{"LD_", "DYLD_", "BASH_", "GIT_", "XDG_", "OPENCODE_", "LC_"} {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	return true
}
