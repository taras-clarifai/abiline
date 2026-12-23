package mention

import (
	"errors"
	"iter"
	"regexp"
	"strings"
	"unicode"

	"gitlab.com/intmaker/abiline/pkg/common"
)

const DefaultBot = "abi"

type Directives struct {
	Repos     []string
	Tags      []string
	Efforts   []string
	Merges    []string
	KeepOpens []string
}

var (
	errIssueDirective  = errors.New("use a single abi-repo: owner/repo line to select the issue source")
	errTagDirective    = errors.New("use a single abi-tag: name line to select the task tag")
	errEffortDirective = errors.New("use a single abi-effort: line with easy, default or hard")
	errMergeDirective  = errors.New("use a single abi-merge: line with true or false")
	errKeepOpen        = errors.New("use a single abi-keep-open: line with true or false")
)

func (d Directives) MergeBase() (bool, error) {
	return boolDirective(d.Merges, errMergeDirective)
}

func (d Directives) KeepOpen() (bool, error) {
	return boolDirective(d.KeepOpens, errKeepOpen)
}

func boolDirective(values []string, invalid error) (bool, error) {
	if len(values) == 0 {
		return false, nil
	}
	if len(values) != 1 || values[0] != "true" && values[0] != "false" {
		return false, invalid
	}
	return values[0] == "true", nil
}

func (d Directives) Repository(validRepo func(string) bool) (string, error) {
	if len(d.Repos) == 0 {
		return "", nil
	}
	if len(d.Repos) != 1 || !validRepo(d.Repos[0]) {
		return "", errIssueDirective
	}
	return d.Repos[0], nil
}

func (d Directives) Apply(request *common.InitRequest, source common.IssueSource, validRepo func(string) bool) error {
	repo, err := d.Repository(validRepo)
	if err != nil {
		return err
	}
	if repo != "" {
		source.Repository = repo
	} else if source.Repository == "" {
		source.Repository = request.Target.Repository
	} else if !validRepo(source.Repository) {
		return errIssueDirective
	}
	if len(d.Tags) != 0 {
		if len(d.Tags) != 1 || !common.ValidateTaskTag(d.Tags[0]) {
			return errTagDirective
		}
		request.Tag = d.Tags[0]
	}
	if len(d.Efforts) != 0 {
		effort, ok := common.ParseEffort(d.Efforts[0])
		if len(d.Efforts) != 1 || !ok {
			return errEffortDirective
		}
		request.Effort = effort
	}
	request.NewIssueSource = &source
	return nil
}

type issueMode int

const (
	issueDescription issueMode = iota
	issueComment
	pullComment
)

var botPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,38}$`)

func ValidBot(name string) bool {
	return botPattern.MatchString(name)
}

// Contains recognizes a mention for feedback without making it a work request.
func Contains(body, bot string) bool {
	if len(body) > MaxInputBytes || !strings.Contains(body, "@") {
		return false
	}
	for _, word := range strings.FieldsFunc(PlainText(body), func(r rune) bool {
		return r != '@' && r != '-' && r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if strings.EqualFold(word, "@"+bot) {
			return true
		}
	}
	return false
}

func splitWord(text string) (word, rest string) {
	if end := strings.IndexFunc(text, unicode.IsSpace); end >= 0 {
		return text[:end], strings.TrimSpace(text[end:])
	}
	return text, ""
}

func afterMention(body, bot string) string {
	name, message := splitWord(body)
	if !strings.EqualFold(name, "@"+bot) {
		return ""
	}
	return message
}

func taskCommand(body, bot string) (string, string) {
	word, rest := splitWord(afterMention(strings.TrimSpace(body), bot))
	command, ok := strings.CutPrefix(strings.ToLower(word), "task-")
	if !ok || rest != "" && command != common.ControlRestart {
		return "", ""
	}
	switch command {
	case "start", common.ControlStatus, common.ControlRestart, common.ControlFinish:
		return command, rest
	case common.ControlStop, "cancel", "abort":
		return common.ControlStop, ""
	}
	return "", ""
}

func Control(body, bot string) string {
	if len(body) > MaxInputBytes || !strings.Contains(body, "@") {
		return ""
	}
	command, _, _ := Parse(body, bot, false)
	return command
}

// Check both command words against the original Markdown before trimming indentation.
func plainCommand(body string, plain, omit []bool) bool {
	if plain == nil {
		plain = plainTextStarts(body)
	}
	words := 0
	for offset, line := range sourceLines(body, omit) {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !plainLine(line, offset, plain) {
			return false
		}
		for range strings.FieldsSeq(line) {
			words++
			if words == 2 {
				return true
			}
		}
	}
	return false
}

func ParseIssueStart(body, title, bot string) (string, Directives) {
	message, directives, start := ParseIssueBody(body, bot)
	if !start {
		return "", Directives{}
	}
	if message == "" {
		message = PlainText(title)
	}
	return message, directives
}

func ParseIssueBody(body, bot string) (string, Directives, bool) {
	if !strings.Contains(body, "@") && !strings.Contains(body, "abi-keep-open:") {
		return PlainText(body), Directives{}, false
	}
	if len(body) > MaxInputBytes {
		return "", Directives{}, false
	}
	plain := plainTextStarts(body)
	if plain == nil {
		return "", Directives{}, false
	}
	omit := make([]bool, len(body))
	directives, starts := omitIssueLines(body, bot, issueDescription, plain, omit)
	if starts > 1 || starts == 0 && len(directives.KeepOpens) == 0 {
		return PlainText(body), Directives{}, false
	}
	return plainText(body, omit), directives, starts == 1
}

// ContextText removes task command lines without using them to decide what to dispatch.
func ContextText(body, bot string, issueDescriptionBody bool) string {
	if !strings.Contains(body, "@") && !(issueDescriptionBody && strings.Contains(body, "abi-keep-open:")) {
		return PlainText(body)
	}
	if len(body) > MaxInputBytes {
		return ""
	}
	plain := plainTextStarts(body)
	if plain == nil {
		return ""
	}
	omit := make([]bool, len(body))
	if issueDescriptionBody {
		d, starts := omitIssueLines(body, bot, issueDescription, plain, omit)
		if starts != 1 && len(d.KeepOpens) == 0 {
			clear(omit)
		}
	}
	for offset, line := range plainLines(body, plain) {
		if command, _ := taskCommand(line, bot); command != "" || strings.HasPrefix(line, "abi-merge:") {
			omitLine(omit[offset : offset+len(line)])
		}
	}
	return plainText(body, omit)
}

func Parse(body, bot string, issue bool) (control, message string, directives Directives) {
	if len(body) > MaxInputBytes {
		return "", "", Directives{}
	}
	raw := body
	var plain, omit []bool
	if strings.HasPrefix(body, "abi-") || strings.Contains(body, "\nabi-") {
		plain = plainTextStarts(body)
		if plain == nil {
			return "", "", Directives{}
		}
		omit = make([]bool, len(body))
		directives, _ = omitIssueLines(body, bot, issueComment, plain, omit)
		var kept strings.Builder
		for _, line := range sourceLines(body, omit) {
			kept.WriteString(line)
		}
		raw = kept.String()
	}
	control, rest := taskCommand(raw, bot)
	if control != "" && control != "start" {
		if !plainCommand(body, plain, omit) {
			return "", "", Directives{}
		}
		// Removing HTML must not expose a hidden command or turn hidden instructions into a bare restart.
		visible, message := taskCommand(plainText(body, omit), bot)
		if visible != control || rest != "" && message == "" {
			return "", "", Directives{}
		}
		return control, message, directives
	}
	message = afterMention(PlainText(body), bot)
	if message == "" || omit == nil || !issue && len(directives.Merges) == 0 {
		return "", message, Directives{}
	}
	if !issue {
		// PR work requests keep task-level directives as ordinary text.
		clear(omit)
		directives, _ = omitIssueLines(body, bot, pullComment, plain, omit)
	}
	return "", afterMention(plainText(body, omit), bot), directives
}

var directivePrefix = regexp.MustCompile(`(?i)^ {0,3}(?:repo(?:sitory)?|tag|effort|abi[-_][a-z0-9_-]+)[ \t]*:`)

// DirectiveLines includes likely typos for diagnostics without changing the parsed request.
func DirectiveLines(body string) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		if len(body) > MaxInputBytes || !strings.Contains(body, ":") {
			return
		}
		for _, line := range plainLines(body, plainTextStarts(body)) {
			if prefix := directivePrefix.FindString(line); prefix != "" && !yield(prefix, strings.TrimSpace(line[len(prefix):])) {
				return
			}
		}
	}
}

func omitIssueLines(body, bot string, mode issueMode, plain, omit []bool) (Directives, int) {
	var directives Directives
	var starts int
	for offset, line := range plainLines(body, plain) {
		key, value, ok := strings.Cut(line, ":")
		switch {
		case ok && key == "abi-merge":
			directives.Merges = append(directives.Merges, strings.TrimSpace(value))
		case mode == pullComment:
			continue
		case ok && key == "abi-repo":
			directives.Repos = append(directives.Repos, PlainText(value))
		case ok && key == "abi-tag":
			directives.Tags = append(directives.Tags, PlainText(value))
		case ok && key == "abi-effort":
			directives.Efforts = append(directives.Efforts, PlainText(value))
		case mode == issueDescription && ok && key == "abi-keep-open":
			directives.KeepOpens = append(directives.KeepOpens, strings.TrimSpace(value))
		case mode == issueDescription:
			if command, _ := taskCommand(line, bot); command != "start" {
				continue
			}
			starts++
		default:
			continue
		}
		omitLine(omit[offset : offset+len(line)])
	}
	return directives, starts
}

func omitLine(omit []bool) {
	for i := range omit {
		omit[i] = true
	}
}
