package mention

import (
	"bytes"
	"iter"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
	"gitlab.com/intmaker/abiline/pkg/common"
)

// MaxInputBytes bounds raw input before any normalization or command parsing.
const MaxInputBytes = common.MaxContextBytes

const maxBlockDepth = 32

var markdownParser = parser.NewParser(
	parser.WithBlockParsers(boundedBlockParsers()...),
	parser.WithInlineParsers(parser.DefaultInlineParsers()...),
	parser.WithParagraphTransformers(parser.DefaultParagraphTransformers()...),
)

type markdownDepthExceeded struct{}

type boundedBlockParser struct{ parser.BlockParser }

func boundedBlockParsers() []util.PrioritizedValue {
	blocks := parser.DefaultBlockParsers()
	for i := range blocks {
		blocks[i].Value = boundedBlockParser{BlockParser: blocks[i].Value.(parser.BlockParser)}
	}
	return blocks
}

func (p boundedBlockParser) Open(parent ast.Node, reader text.Reader, ctx parser.Context) (ast.Node, parser.State) {
	depth := 0
	for node := parent; node.Parent() != nil; node = node.Parent() {
		depth++
	}
	if depth >= maxBlockDepth {
		// Goldmark has no cancellation hook. Stop before opening another block
		// rather than leaving a partially opened container to its parser.
		panic(markdownDepthExceeded{})
	}
	return p.BlockParser.Open(parent, reader, ctx)
}

func parseMarkdown(source []byte) (root ast.Node) {
	if len(source) > MaxInputBytes {
		return nil
	}
	defer func() {
		if v := recover(); v != nil {
			if _, exceeded := v.(markdownDepthExceeded); !exceeded {
				panic(v)
			}
			root = nil
		}
	}()
	return markdownParser.Parse(text.NewReader(source))
}

// Keep source offsets so removing markup cannot turn an example into a command.
func plainTextStarts(body string) []bool {
	root := parseMarkdown([]byte(body))
	if root == nil {
		return nil
	}
	starts := make([]bool, len(body))
	markTextStarts(root, starts)
	if strings.Contains(body, "<") {
		var previous int
		for start, end := range visibleText(body) {
			clear(starts[previous:start])
			previous = end
		}
		clear(starts[previous:])
	}
	return starts
}

func plainLine(line string, offset int, starts []bool) bool {
	indent := len(line) - len(strings.TrimLeft(line, " "))
	pos := offset + indent
	return indent <= 3 && pos < len(starts) && starts[pos]
}

// Keep offsets in the original Markdown even when directive lines are omitted.
func sourceLines(body string, omit []bool) iter.Seq2[int, string] {
	return func(yield func(int, string) bool) {
		var offset int
		for line := range strings.Lines(body) {
			if (omit == nil || !omit[offset]) && !yield(offset, line) {
				return
			}
			offset += len(line)
		}
	}
}

func plainLines(body string, starts []bool) iter.Seq2[int, string] {
	return func(yield func(int, string) bool) {
		for offset, line := range sourceLines(body, nil) {
			if plainLine(line, offset, starts) && !yield(offset, line) {
				return
			}
		}
	}
}

func markTextStarts(node ast.Node, starts []bool) {
	switch node.Kind() {
	case ast.KindDocument, ast.KindList, ast.KindListItem:
		for child := node.FirstChild(); child != nil; child = child.NextSibling() {
			markTextStarts(child, starts)
		}
	case ast.KindParagraph, ast.KindTextBlock, ast.KindHeading:
		for child := node.FirstChild(); child != nil; child = child.NextSibling() {
			if part, ok := child.(*ast.Text); ok && part.Segment.Start < len(starts) {
				starts[part.Segment.Start] = true
			}
		}
	}
}

// Mask literal angle brackets for the HTML tokenizer while keeping the original byte offsets.
func maskMarkdown(input string) []byte {
	source := []byte(input)
	root := parseMarkdown(source)
	if root == nil {
		return nil
	}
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
	maskMarkdownCode(root, masked)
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
