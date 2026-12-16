package mention

import (
	"regexp"
	"strings"
	"unicode"

	"gitlab.com/intmaker/abiline/pkg/common"
)

const DefaultBot = "abi"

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

// Control matches the original body. Removing HTML or directives first could turn work into a destructive command.
func Control(body, bot string) string {
	word, rest := splitWord(afterMention(strings.TrimSpace(body), bot))
	command, ok := strings.CutPrefix(strings.ToLower(word), "task-")
	if !ok || rest != "" && command != common.ControlRestart {
		return ""
	}
	switch command {
	case common.ControlStatus, common.ControlRestart, common.ControlFinish:
		return command
	case common.ControlStop, "cancel", "abort":
		return common.ControlStop
	}
	return ""
}

func Parse(body, bot string, issue bool) (control, message string, directives Directives) {
	control = Control(body, bot)
	if control != "" && control != common.ControlRestart {
		return control, "", directives
	}
	text := PlainText(body)
	if issue {
		text, directives = splitIssueDirectives(text)
	}
	message = afterMention(text, bot)
	if control == common.ControlRestart {
		_, message = splitWord(message)
	}
	return control, message, directives
}
