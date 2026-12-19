package common

import "strings"

const (
	StatusMarker          = "<!-- abiline:status -->"
	ExecutionMarkerPrefix = "<!-- abiline:execution:"
	FeedbackMarkerPrefix  = "<!-- abiline:feedback:"
)

func IsGeneratedComment(body string) bool {
	return CommentMarker(body) != ""
}

// CommentMarker returns the standalone footer, including both lines of a feedback marker.
func CommentMarker(body string) string {
	before, last := splitLastLine(strings.TrimSpace(body))
	if last == StatusMarker {
		_, previous := splitLastLine(before)
		if isMarker(previous, FeedbackMarkerPrefix) {
			return previous + "\n" + StatusMarker
		}
		return StatusMarker
	}
	if isMarker(last, ExecutionMarkerPrefix) || isMarker(last, FeedbackMarkerPrefix) {
		return last
	}
	return ""
}

func splitLastLine(text string) (before, line string) {
	if i := strings.LastIndexByte(text, '\n'); i >= 0 {
		return strings.TrimSuffix(text[:i], "\r"), text[i+1:]
	}
	return "", text
}

func isMarker(line, prefix string) bool {
	return strings.HasPrefix(line, prefix) && strings.HasSuffix(line, " -->")
}
