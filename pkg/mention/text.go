package mention

import (
	"bytes"
	"iter"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
)

func PlainText(input string) string {
	if !strings.Contains(input, "<") {
		return strings.TrimSpace(input)
	}
	var text strings.Builder
	var last rune
	var previous int
	for start, end := range visibleText(input) {
		raw := input[start:end]
		first, _ := utf8.DecodeRuneInString(raw)
		if start > previous && text.Len() > 0 && !unicode.IsSpace(first) && !unicode.IsSpace(last) {
			text.WriteByte(' ')
		}
		text.WriteString(raw)
		last, _ = utf8.DecodeLastRuneInString(raw)
		previous = end
	}
	return strings.TrimSpace(text.String())
}

func visibleText(input string) iter.Seq2[int, int] {
	return func(yield func(int, int) bool) {
		tokens := html.NewTokenizer(bytes.NewReader(maskMarkdown(input)))
		var open []string
		var offset int
		for {
			token := tokens.Next()
			end := offset + len(tokens.Raw())
			switch token {
			case html.ErrorToken:
				return
			case html.StartTagToken, html.SelfClosingTagToken:
				name, _ := tokens.TagName()
				switch string(name) {
				case "area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param", "source", "track", "wbr":
				default:
					open = append(open, string(name))
				}
			case html.EndTagToken:
				name, _ := tokens.TagName()
				if len(open) > 0 && open[len(open)-1] == string(name) {
					open = open[:len(open)-1]
				}
			case html.TextToken:
				if len(open) == 0 && !yield(offset, end) {
					return
				}
			}
			offset = end
		}
	}
}
