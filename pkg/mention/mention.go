package mention

import (
	"errors"
	"regexp"
	"strings"
	"unicode"

	"gitlab.com/intmaker/abiline/pkg/common"
)

const DefaultBot = "abi"

type Directives struct {
	Repos   []string
	Tags    []string
	Efforts []string
}

var (
	errIssueDirective  = errors.New("use a single abi-repo: owner/repo line to select the issue source")
	errTagDirective    = errors.New("use a single abi-tag: name line to select the task tag")
	errEffortDirective = errors.New("use a single abi-effort: line with easy, default or hard")
)

func (d Directives) Apply(request *common.InitRequest, source common.IssueSource, validRepo func(string) bool) error {
	if len(d.Repos) != 0 {
		if len(d.Repos) != 1 || !validRepo(d.Repos[0]) {
			return errIssueDirective
		}
		source.Repository = d.Repos[0]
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
)

var botPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,38}$`)

func ValidBot(name string) bool {
	return botPattern.MatchString(name)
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

func taskCommand(body, bot string) string {
	word, rest := splitWord(afterMention(strings.TrimSpace(body), bot))
	command, ok := strings.CutPrefix(strings.ToLower(word), "task-")
	if !ok || rest != "" && command != common.ControlRestart {
		return ""
	}
	return command
}

// Control matches the original body. Removing HTML or directives first could turn work into a destructive command.
func Control(body, bot string) string {
	command := taskCommand(body, bot)
	switch command {
	case common.ControlStatus, common.ControlRestart, common.ControlFinish:
		return command
	case common.ControlStop, "cancel", "abort":
		return common.ControlStop
	}
	return ""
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
	if !strings.Contains(body, "@") {
		return PlainText(body), Directives{}, false
	}
	return splitIssueLines(body, bot, issueDescription)
}

// ContextText removes task command lines without using them to decide what to dispatch.
func ContextText(body, bot string, issueDescriptionBody bool) string {
	if !strings.Contains(body, "@") {
		return PlainText(body)
	}
	plain := plainTextStarts(body)
	omit := make([]bool, len(body))
	if issueDescriptionBody {
		_, starts := omitIssueLines(body, bot, issueDescription, plain, omit)
		if starts != 1 {
			clear(omit)
		}
	}
	for offset, line := range plainLines(body, plain) {
		if taskCommand(line, bot) == "start" || Control(line, bot) != "" {
			omitLine(omit[offset : offset+len(line)])
		}
	}
	return plainText(body, omit)
}

func Parse(body, bot string, issue bool) (control, message string, directives Directives) {
	control = Control(body, bot)
	if control != "" && control != common.ControlRestart {
		return control, "", directives
	}
	message = afterMention(PlainText(body), bot)
	if issue && message != "" && strings.Contains(body, "\nabi-") {
		text, parsed, _ := splitIssueLines(body, bot, issueComment)
		directives = parsed
		message = afterMention(text, bot)
	}
	if control == common.ControlRestart {
		_, message = splitWord(message)
	}
	return control, message, directives
}

func splitIssueLines(body, bot string, mode issueMode) (string, Directives, bool) {
	omit := make([]bool, len(body))
	directives, starts := omitIssueLines(body, bot, mode, plainTextStarts(body), omit)
	if mode == issueDescription && starts != 1 {
		return PlainText(body), Directives{}, false
	}
	return plainText(body, omit), directives, starts == 1
}

func omitIssueLines(body, bot string, mode issueMode, plain, omit []bool) (Directives, int) {
	var directives Directives
	var starts int
	for offset, line := range plainLines(body, plain) {
		key, value, ok := strings.Cut(line, ":")
		switch {
		case ok && key == "abi-repo":
			directives.Repos = append(directives.Repos, PlainText(value))
		case ok && key == "abi-tag":
			directives.Tags = append(directives.Tags, PlainText(value))
		case ok && key == "abi-effort":
			directives.Efforts = append(directives.Efforts, PlainText(value))
		case mode == issueDescription && taskCommand(line, bot) == "start":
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
