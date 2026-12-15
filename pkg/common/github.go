package common

import (
	"regexp"
	"strings"
)

var (
	gitHubLogin = regexp.MustCompile(`^[a-zA-Z0-9]+(?:-[a-zA-Z0-9]+)*$`)
	gitHubRepo  = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,100}$`)
)

func ValidateGitHubLogin(login string) bool {
	return len(login) <= 39 && gitHubLogin.MatchString(login)
}

func ValidateGitHubRepository(value string) bool {
	owner, repo, found := strings.Cut(value, "/")
	return found && ValidateGitHubLogin(owner) && gitHubRepo.MatchString(repo) && repo != "." && repo != ".."
}
