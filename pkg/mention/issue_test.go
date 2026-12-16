package mention

import (
	"slices"
	"testing"
)

func TestIssueStartMarkdownBoundaries(t *testing.T) {
	for _, tt := range []struct {
		body string
		want string
	}{
		{"- Fix API\n- Add tests\n@abi task-start", "- Fix API\n- Add tests"},
		{"@abi task-start\n---\nFix API", "---\nFix API"},
		{"# Fix API\n@abi task-start", "# Fix API"},
		{"- `example\n@abi task-start\n`", ""},
		{"> example\n@abi task-start", ""},
		{"- example\n\n      @abi task-start", ""},
		{"@abi task-start\n\n```\n@abi task-start\n```", "```\n@abi task-start\n```"},
	} {
		got, _ := ParseIssueStart(tt.body, "Title", "abi")
		if got != tt.want {
			t.Errorf("%q: got %q, want %q", tt.body, got, tt.want)
		}
	}
}

func TestIssueDirectivesInDescriptionsAndComments(t *testing.T) {
	for _, body := range []string{
		"- Fix API\nabi-repo: org/code\nabi-tag: db",
		"- Fix API\n\nabi-repo: org/code <!-- source -->\nabi-tag: db <!-- tag -->",
		"- Fix API\nabi-repo: org/code\nabi-tag: db <!--\nhidden\n-->",
		"- Fix API\n\n<details>\n\nabi-tag: hidden\n\n</details>\n\nabi-tag: db\nabi-repo: org/code",
	} {
		check := func(message string, directives Directives) {
			t.Helper()
			if message != "- Fix API" || !slices.Equal(directives.Repos, []string{"org/code"}) ||
				!slices.Equal(directives.Tags, []string{"db"}) {
				t.Errorf("%q: got %q, %+v", body, message, directives)
			}
		}
		check(ParseIssueStart("@abi task-start\n\n"+body, "Title", "abi"))
		_, message, directives := Parse("@abi\n\n"+body, "abi", true)
		check(message, directives)
	}
}
