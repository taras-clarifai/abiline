package common

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
)

var errSetupEnvironment = errors.New("setup environment must be a JSON object of valid environment names and string values")

func ParseSetupEnvironment(data []byte) (map[string]string, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, errSetupEnvironment
	}
	environment := make(map[string]string)
	for decoder.More() {
		key, err := decoder.Token()
		name, ok := key.(string)
		if err != nil || !ok || !ValidateEnvironmentName(name) {
			return nil, errSetupEnvironment
		}
		if _, exists := environment[name]; exists {
			return nil, errSetupEnvironment
		}
		token, err := decoder.Token()
		value, ok := token.(string)
		if err != nil || !ok || len(value) > 32<<10 || strings.ContainsRune(value, 0) {
			return nil, errSetupEnvironment
		}
		environment[name] = value
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, errSetupEnvironment
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errSetupEnvironment
	}
	return environment, nil
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func ValidateEnvironmentName(name string) bool {
	if !envName.MatchString(name) || len(name) > 128 {
		return false
	}
	switch name {
	case "ABI_AGENT_API_KEY", "GITHUB_PAT", "GITLAB_TOKEN", "TASK_ENCRYPTION_KEY", "STATE_DIRECTORY",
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
