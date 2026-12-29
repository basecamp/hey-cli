package htmlutil

import (
	"bytes"
	stdhtml "html"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/renderer"
	htmlrenderer "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// fromMarkdown converts what the author typed for one of HEY's rich-text fields.
// Hard wraps keep a message breaking where it was typed, and raw HTML passes
// through because the author could send it verbatim without this conversion.
var fromMarkdown = goldmark.New(
	goldmark.WithExtensions(extension.Strikethrough),
	goldmark.WithRendererOptions(
		htmlrenderer.WithHardWraps(),
		htmlrenderer.WithUnsafe(),
		renderer.WithNodeRenderers(
			util.Prioritized(&trixTextRenderer{}, 100),
			util.Prioritized(&trixCodeBlockRenderer{}, 100),
		),
	),
)

// trixTextRenderer writes line breaks without formatting whitespace after them, so the
// next line starts with exactly the text the author wrote. Goldmark's default renderer
// writes a newline after every <br>, and Trix keeps that newline with the following text.
type trixTextRenderer struct{}

func (r *trixTextRenderer) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindText, r.renderText)
}

func (r *trixTextRenderer) renderText(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	text, ok := node.(*ast.Text)
	if !ok {
		return ast.WalkContinue, nil
	}

	value := text.Segment.Value(source)
	if text.IsRaw() {
		htmlrenderer.DefaultWriter.RawWrite(w, value)
	} else {
		htmlrenderer.DefaultWriter.Write(w, value)
		if text.HardLineBreak() || text.SoftLineBreak() {
			_, _ = w.WriteString("<br>")
		}
	}
	return ast.WalkContinue, nil
}

// trixLanguages maps a fence's info string to the language names HEY's own code
// blocks carry, which is the set its server-side highlighter accepts.
var trixLanguages = map[string]string{
	"html": "html", "css": "css",
	"javascript": "javascript", "js": "javascript",
	"typescript": "typescript", "ts": "typescript",
	"python": "python", "py": "python",
	"ruby": "ruby", "rb": "ruby",
	"java": "java", "php": "php", "swift": "swift",
	"csharp": "csharp", "c#": "csharp", "cs": "csharp",
	"go": "go", "golang": "go",
	"rust": "rust", "rs": "rust",
	"cpp": "cpp", "c++": "cpp",
}

// trixCodeBlockRenderer writes a fenced code block the way HEY's editor stores one:
// a <pre> carrying the language as its own attribute, which is what the web app's
// syntax highlighting reads.
type trixCodeBlockRenderer struct{}

func (r *trixCodeBlockRenderer) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(ast.KindFencedCodeBlock, r.renderFencedCodeBlock)
}

func (r *trixCodeBlockRenderer) renderFencedCodeBlock(w util.BufWriter, source []byte, node ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		_, _ = w.WriteString("</code></pre>\n")
		return ast.WalkContinue, nil
	}
	block, ok := node.(*ast.FencedCodeBlock)
	if !ok {
		return ast.WalkContinue, nil
	}
	_, _ = w.WriteString("<pre")
	if language, ok := trixLanguages[strings.ToLower(string(block.Language(source)))]; ok {
		_, _ = w.WriteString(` language="` + language + `"`)
	}
	_, _ = w.WriteString("><code>")
	lines := block.Lines()
	for i := range lines.Len() {
		line := lines.At(i)
		_, _ = w.Write(util.EscapeHTML(line.Value(source)))
	}
	return ast.WalkContinue, nil
}

// FromMarkdown converts Markdown to HTML for a journal entry, contact note or
// other rich-text field. For a mail body, use MessageFromMarkdown.
func FromMarkdown(md string) string {
	var buf bytes.Buffer
	if err := fromMarkdown.Convert([]byte(md), &buf); err != nil {
		return textAsHTML(md)
	}
	return strings.TrimSpace(buf.String())
}

// blankLineInEditor is a blank line in HEY's draft editor and nothing anywhere else.
// HEY turns a paragraph holding only whitespace into <div><br></div> when it opens a
// draft; in sent mail the same paragraph has no height and its margins collapse, so the
// next paragraph's own margin stays the only gap. Writing <div><br></div> here instead
// would add a second gap to every message sent without passing through the editor.
const blankLineInEditor = "<p> </p>"

// MessageFromMarkdown converts Markdown to HTML for a mail body, keeping the blank line
// between a list and the paragraph after it when HEY opens the draft in its editor. Notes
// and journal entries use FromMarkdown so they can round-trip through the editor.
func MessageFromMarkdown(md string) string {
	source := []byte(md)
	doc := fromMarkdown.Parser().Parse(text.NewReader(source))
	for block := doc.FirstChild(); block != nil; block = block.NextSibling() {
		prev := block.PreviousSibling()
		if block.Kind() != ast.KindParagraph || prev == nil || prev.Kind() != ast.KindList || endsInItsOwnGap(prev) {
			continue
		}
		space := ast.NewString([]byte(blankLineInEditor))
		space.SetCode(true)
		line := ast.NewTextBlock()
		line.AppendChild(line, space)
		doc.InsertBefore(doc, block, line)
	}
	var buf bytes.Buffer
	if err := fromMarkdown.Renderer().Render(&buf, source, doc); err != nil {
		return textAsHTML(md)
	}
	return strings.TrimSpace(buf.String())
}

// endsInItsOwnGap reports whether a list's last item ends in something HEY's editor
// already shows a gap after: a paragraph, as in a list with blank lines between its
// items, or a code block.
func endsInItsOwnGap(node ast.Node) bool {
	for node != nil {
		switch node.Kind() {
		case ast.KindList, ast.KindListItem, ast.KindBlockquote:
			node = node.LastChild()
		case ast.KindParagraph, ast.KindFencedCodeBlock, ast.KindCodeBlock:
			return true
		default:
			return false
		}
	}
	return false
}

func textAsHTML(text string) string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	escaped := stdhtml.EscapeString(text)
	return strings.ReplaceAll(escaped, "\n", "<br>")
}
