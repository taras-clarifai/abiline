package common

import "regexp"

var taskTag = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func ValidateTaskTag(tag string) bool {
	return taskTag.MatchString(tag)
}
