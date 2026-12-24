package mention

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestMergeRequestDirective(t *testing.T) {
	for _, issue := range []bool{true, false} {
		for _, tt := range []struct {
			body, control, message string
			merge, invalid         bool
		}{
			{"@abi Fix comments\nabi-merge: true", "", "Fix comments", true, false},
			{"@abi task-restart\nabi-merge: true", "restart", "", true, false},
			{"@abi task-restart Fix tests\nabi-merge: false", "restart", "Fix tests", false, false},
			{"@abi Fix tests\nabi-merge: main", "", "Fix tests", false, true},
			{"@abi Fix tests\nabi-merge: true\nabi-merge: true", "", "Fix tests", false, true},
		} {
			control, message, d := Parse(tt.body, "abi", issue)
			merge, err := d.MergeBase()
			if control != tt.control || message != tt.message || merge != tt.merge || (err != nil) != tt.invalid {
				t.Fatalf("%q: control=%q message=%q merge=%t err=%v", tt.body, control, message, merge, err)
			}
		}
	}
	_, text, d := Parse("@abi Fix\nabi-tag: db\nabi-merge: true", "abi", false)
	if merge, err := d.MergeBase(); err != nil || !merge || text != "Fix\nabi-tag: db" {
		t.Fatalf("PR text: %q, merge=%t (%v)", text, merge, err)
	}
	_, _, d = Parse("@abi Explain\n```\nabi-merge: true\n```\n> abi-merge: true", "abi", false)
	if merge, err := d.MergeBase(); err != nil || merge {
		t.Fatalf("example triggered merge=%t (%v)", merge, err)
	}
}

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

func TestRecurringIssue(t *testing.T) {
	const body = "Check links\n\nabi-keep-open: true\nabi-repo: team/code\nabi-effort: easy"
	message, directives, start := ParseIssueBody(body, "abi")
	keep, err := directives.KeepOpen()
	if err != nil || !keep || start || message != "Check links" || !slices.Equal(directives.Repos, []string{"team/code"}) ||
		!slices.Equal(directives.Efforts, []string{"easy"}) {
		t.Fatalf("scheduled description: %q %+v start=%t err=%v", message, directives, start, err)
	}
	if got, _ := ParseIssueStart(body, "Title", "abi"); got != "" {
		t.Fatalf("directive alone triggered opening request %q", got)
	}
	if got, d := ParseIssueStart("@abi task-start\n"+body, "Title", "abi"); got != "Check links" || len(d.KeepOpens) != 1 {
		t.Fatalf("explicit start: %q %+v", got, d)
	}
	if got := ContextText(body, "abi", true); got != "Check links" {
		t.Fatalf("directives leaked into context: %q", got)
	}
	for _, line := range []string{
		"abi-keep-open: false", "> abi-keep-open: true", "    abi-keep-open: true",
		"<!-- abi-keep-open: true -->", "```\nabi-keep-open: true\n```",
	} {
		_, d, _ := ParseIssueBody("Check links\n\n"+line, "abi")
		if keep, err := d.KeepOpen(); keep || err != nil {
			t.Errorf("%q: keep=%t err=%v", line, keep, err)
		}
	}
	for _, line := range []string{"abi-keep-open: yes", "abi-keep-open: true\nabi-keep-open: false"} {
		_, d, _ := ParseIssueBody("Check links\n"+line, "abi")
		if _, err := d.KeepOpen(); err == nil {
			t.Errorf("accepted %q", line)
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

func TestClip(t *testing.T) {
	if got := Clip(strings.Repeat("a", MaxInputBytes)); len(got) != MaxInputBytes {
		t.Errorf("input at the budget was modified: len=%d", len(got))
	}
	if got := Clip(strings.Repeat("a", MaxInputBytes-1)); len(got) != MaxInputBytes-1 {
		t.Errorf("input below the budget was modified: len=%d", len(got))
	}
	over := strings.Repeat("a", MaxInputBytes+1)
	clipped := Clip(over)
	if len(clipped) > MaxInputBytes || len(clipped) == 0 {
		t.Errorf("Clip(over-budget) len=%d, want (0, %d]", len(clipped), MaxInputBytes)
	}
	if !strings.HasPrefix(over, clipped) {
		t.Error("Clip dropped the input prefix")
	}
	// A multi-byte rune straddling the boundary must not be split.
	multi := strings.Repeat("a", MaxInputBytes-1) + "€" + "tail"
	clipped = Clip(multi)
	if strings.HasSuffix(clipped, "\xe2") {
		t.Errorf("Clip split a multi-byte rune: %q", clipped[len(clipped)-3:])
	}
	if !utf8.ValidString(clipped) {
		t.Errorf("Clip produced invalid UTF-8: %x", clipped[len(clipped)-3:])
	}
}

func TestClipRestoresOversizedContext(t *testing.T) {
	// Before Clip, over-budget bodies vanished from task context because the
	// fail-closed guard returned "". Callers that clip first must recover text.
	body := strings.Repeat("a", MaxInputBytes+2048)
	if got := PlainText(body); got != "" {
		t.Fatalf("guard still returns text for over-budget input: len=%d", len(got))
	}
	if got := ContextText(body, "abi", true); got != "" {
		t.Fatalf("guard still returns context for over-budget input: len=%d", len(got))
	}
	if got := PlainText(Clip(body)); len(got) == 0 {
		t.Fatal("Clip then PlainText returned nothing for over-budget body")
	}
	if got := ContextText(Clip(body), "abi", true); len(got) == 0 {
		t.Fatal("Clip then ContextText returned nothing for over-budget body")
	}
	// A body that exercises the parsing path (mention + hidden HTML) must also
	// survive clipping instead of being blanked.
	parsed := "@abi task-start\nFix the API\n<!-- hidden -->\n" + strings.Repeat("a", MaxInputBytes)
	if got := ContextText(parsed, "abi", true); got != "" {
		t.Fatalf("over-budget parsed body was not guarded: len=%d", len(got))
	}
	if got := ContextText(Clip(parsed), "abi", true); !strings.Contains(got, "Fix the API") {
		t.Fatalf("clipped parsed body lost the description: %q", got)
	}
}
