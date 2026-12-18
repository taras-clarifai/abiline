package mention

import (
	"slices"
	"strings"
	"testing"
)

func TestControlDirectives(t *testing.T) {
	for _, tt := range []struct {
		body, command, message string
	}{
		{"@abi task-restart\n\nabi-effort: high", "restart", ""},
		{"@abi task-restart\nabi-tag: db\nUse cursors\nabi-repo: a/b", "restart", "Use cursors"},
		{"\r\n@abi task-abort\r\n \t\r\nabi-tag: db\r\n", "stop", ""},
		{"@abi task-status\nabi-repo: a/b", "status", ""},
		{"abi-tag: db\n\n@abi task-finish\nabi-effort: easy", "finish", ""},
	} {
		for _, issue := range []bool{true, false} {
			command, message, _ := Parse(tt.body, "abi", issue)
			if command != tt.command || message != tt.message || Control(tt.body, "abi") != tt.command {
				t.Errorf("%q (issue=%t): got command=%q message=%q", tt.body, issue, command, message)
			}
		}
	}
	for _, extra := range []string{"more work", "abi-other: test", "> abi-tag: db", "```\nabi-tag: db\n```", "<!-- note -->"} {
		if got := Control("@abi task-finish\nabi-effort: easy\n"+extra, "abi"); got != "" {
			t.Errorf("extra text %q triggered %q", extra, got)
		}
	}
	for _, body := range []string{"@abi task-restart\nabi-tag: db\n<!-- note -->", "abi-tag: <!--\n@abi task-finish"} {
		if command, message, _ := Parse(body, "abi", true); command != "" || message != "" {
			t.Errorf("%q triggered command=%q message=%q", body, command, message)
		}
	}
}

func TestControlExamplesAreNotCommands(t *testing.T) {
	for _, example := range []string{
		"    @abi task-finish", "\t@abi task-stop", "> @abi task-stop",
		"```\n@abi task-finish\n```", "    @abi task-restart replace it", "@abi\n\n    task-finish",
	} {
		for _, prefix := range []string{"", "abi-tag: db\n", "abi-tag: db\n\n"} {
			for _, issue := range []bool{false, true} {
				command, message, _ := Parse(prefix+example, "abi", issue)
				if command != "" || message != "" {
					t.Errorf("%q (issue=%t) dispatched %q %q", prefix+example, issue, command, message)
				}
			}
		}
	}
}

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

func TestMarkdownBudgets(t *testing.T) {
	const start = "@abi task-start\n\n"
	for name, content := range map[string]string{
		"size":  strings.Repeat("a", MaxInputBytes),
		"depth": strings.Repeat("> ", maxBlockDepth) + "quoted text",
	} {
		t.Run(name, func(t *testing.T) {
			if got, _ := ParseIssueStart(start+content, "Fallback title", "abi"); got != "" {
				t.Error("over-budget description started a task")
			}
			if got := PlainText(content + " <!-- hidden -->"); got != "" {
				t.Error("over-budget input reached visible text")
			}
			if got := ContextText(start+content, "abi", true); got != "" {
				t.Error("over-budget input reached context")
			}
		})
	}
	message := strings.Repeat("a", MaxInputBytes-len(start))
	if got, _ := ParseIssueStart(start+message, "Fallback title", "abi"); got != message {
		t.Error("description at the raw limit was rejected")
	}
	quote := strings.Repeat("> ", maxBlockDepth-1) + "quoted text"
	if got := PlainText(quote + " <!-- hidden -->"); got != quote {
		t.Errorf("within-budget quote normalized to %q", got)
	}
}
