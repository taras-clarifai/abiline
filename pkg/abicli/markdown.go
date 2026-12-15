package abicli

import (
	"bytes"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

var markdownParser = parser.NewParser(
	parser.WithBlockParsers(parser.DefaultBlockParsers()...),
	parser.WithInlineParsers(parser.DefaultInlineParsers()...),
	parser.WithParagraphTransformers(parser.DefaultParagraphTransformers()...),
)

func splitIssueSource(body string) (string, []string) {
	const prefix = "repo:"
	if !strings.Contains(body, "\n"+prefix) {
		return body, nil
	}
	document := markdownParser.Parse(text.NewReader([]byte(body)))
	var message strings.Builder
	var sources []string
	var keptFrom int
	for block := document.FirstChild(); block != nil; block = block.NextSibling() {
		if block.Kind() != ast.KindParagraph {
			continue
		}
		for node := block.FirstChild(); node != nil; node = node.NextSibling() {
			line, ok := node.(*ast.Text)
			if !ok {
				continue
			}
			start := line.Segment.Start
			if start == 0 || body[start-1] != '\n' || !strings.HasPrefix(body[start:], prefix) {
				continue
			}
			value, rest, _ := strings.Cut(body[start+len(prefix):], "\n")
			sources = append(sources, strings.TrimSpace(value))
			message.WriteString(body[keptFrom:start])
			keptFrom = len(body) - len(rest)
		}
	}
	message.WriteString(body[keptFrom:])
	return message.String(), sources
}

// Mask literal angle brackets for the HTML tokenizer while keeping the original byte offsets.
func maskMarkdown(input string) []byte {
	source := []byte(input)
	masked := bytes.Clone(source)
	for i, b := range source {
		if b != '<' {
			continue
		}
		rest := source[i+1:]
		end := util.FindEmailIndex(rest)
		if end < 0 {
			end = util.FindURLIndex(rest)
		}
		if end >= 0 && end < len(rest) && rest[end] == '>' {
			masked[i] = '_'
		}
	}
	maskMarkdownCode(markdownParser.Parse(text.NewReader(source)), masked)
	return masked
}

func maskMarkdownCode(node ast.Node, masked []byte) {
	switch n := node.(type) {
	case *ast.CodeBlock, *ast.FencedCodeBlock:
		lines := n.Lines()
		for i := range lines.Len() {
			line := lines.At(i)
			maskAngles(masked[line.Start:line.Stop])
		}
	case *ast.Text:
		if n.Parent().Kind() == ast.KindCodeSpan {
			maskAngles(masked[n.Segment.Start:n.Segment.Stop])
		}
	}
	for child := node.FirstChild(); child != nil; child = child.NextSibling() {
		maskMarkdownCode(child, masked)
	}
}

func maskAngles(text []byte) {
	for i, b := range text {
		if b == '<' {
			text[i] = '_'
		}
	}
}
