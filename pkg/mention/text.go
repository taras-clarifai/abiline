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
	return plainText(input, nil)
}

// Clip truncates input to MaxInputBytes at a rune boundary so that PlainText
// and ContextText normalize it instead of returning nothing. Task-context
// builders must clip raw issue, pull request and comment bodies before
// normalization; the fail-closed guards in plainText and parseMarkdown remain
// untouched, so over-budget content still never reaches the parser.
func Clip(input string) string {
	if len(input) <= MaxInputBytes {
		return input
	}
	end := MaxInputBytes
	for end > 0 && !utf8.RuneStart(input[end]) {
		end--
	}
	return input[:end]
}

// Omit command lines after tokenizing so multiline HTML stays hidden.
func plainText(input string, omit []bool) string {
	if len(input) > MaxInputBytes {
		return ""
	}
	if omit == nil && !strings.Contains(input, "<") {
		return strings.TrimSpace(input)
	}
	var text strings.Builder
	var last rune
	var previous int
	for start, end := range visibleText(input) {
		for raw := range strings.Lines(input[start:end]) {
			pos := start
			start += len(raw)
			if omit != nil && omit[pos] {
				continue
			}
			first, _ := utf8.DecodeRuneInString(raw)
			if pos > previous && text.Len() > 0 && !unicode.IsSpace(first) && !unicode.IsSpace(last) {
				text.WriteByte(' ')
			}
			text.WriteString(raw)
			last, _ = utf8.DecodeLastRuneInString(raw)
			previous = start
		}
	}
	return strings.TrimSpace(text.String())
}

func visibleText(input string) iter.Seq2[int, int] {
	return func(yield func(int, int) bool) {
		if !strings.Contains(input, "<") {
			yield(0, len(input))
			return
		}
		masked := maskMarkdown(input)
		if masked == nil {
			return
		}
		tokens := html.NewTokenizer(bytes.NewReader(masked))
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
