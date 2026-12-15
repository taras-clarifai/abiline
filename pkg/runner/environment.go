package runner

import (
	"encoding/base64"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"

	"gitlab.com/intmaker/abiline/pkg/common"
)

var (
	ErrInvalidEnvironment = errors.New("invalid or reserved environment variable")
	errInvalidINI         = errors.New("invalid saved task environment")
)

func EncodeEnvironment(environment map[string]string) string {
	var text strings.Builder
	text.WriteString("[environment]\n")
	for _, key := range slices.Sorted(maps.Keys(environment)) {
		text.WriteString(key)
		text.WriteByte('=')
		text.WriteString(base64.StdEncoding.EncodeToString([]byte(environment[key])))
		text.WriteByte('\n')
	}
	return text.String()
}

func DecodeEnvironment(text string) (map[string]string, error) {
	environment := make(map[string]string)
	if text == "" {
		return environment, nil
	}
	content, ok := strings.CutPrefix(text, "[environment]\n")
	if !ok {
		return nil, errInvalidINI
	}
	for line := range strings.Lines(content) {
		key, encoded, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		value, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if !ok || !common.ValidateEnvironmentName(key) || err != nil || strings.ContainsRune(string(value), 0) {
			return nil, errInvalidINI
		}
		if _, exists := environment[key]; exists {
			return nil, errInvalidINI
		}
		environment[key] = string(value)
	}
	return environment, nil
}

func processEnvironment(variables map[string]string) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	environment := []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + home, "LANG=C.UTF-8"}
	for _, key := range slices.Sorted(maps.Keys(variables)) {
		if !common.ValidateEnvironmentName(key) || strings.ContainsRune(variables[key], 0) {
			return nil, ErrInvalidEnvironment
		}
		environment = append(environment, key+"="+variables[key])
	}
	return environment, nil
}
