package abicli

import (
	"bytes"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
)

func plainText(input string) string {
	if !strings.Contains(input, "<") {
		return strings.TrimSpace(input)
	}
	tokens := html.NewTokenizer(bytes.NewReader(maskMarkdown(input)))
	var text strings.Builder
	var open []string
	var afterHTML bool
	var last rune
	var offset int
	for {
		token := tokens.Next()
		end := offset + len(tokens.Raw())
		raw := input[offset:end]
		offset = end
		switch token {
		case html.ErrorToken:
			return strings.TrimSpace(text.String())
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
			if len(open) != 0 {
				continue
			}
			first, _ := utf8.DecodeRuneInString(raw)
			if afterHTML && text.Len() > 0 && !unicode.IsSpace(first) && !unicode.IsSpace(last) {
				text.WriteByte(' ')
			}
			text.WriteString(raw)
			last, _ = utf8.DecodeLastRuneInString(raw)
		}
		afterHTML = token != html.TextToken
	}
}

func clipText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	const marker = "\n[truncated]"
	end := limit - len(marker)
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + marker
}
