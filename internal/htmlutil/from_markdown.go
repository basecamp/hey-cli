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

// MessageFromMarkdown converts Markdown to HTML for a mail body, keeping the blank line
// between a list and the paragraph after it when HEY opens the draft in its editor.
//
// The blank line is a paragraph holding only a space. HEY turns that into <div><br></div>
// when it serves a body for editing. In mail sent as it is, the paragraph has no height
// and its margins collapse, so the next paragraph's own margin stays the only gap; a
// <div><br></div> written here would double it. The mail's plain-text part does gain a
// second empty line there.
//
// Notes and journal entries use FromMarkdown: MarkdownIsLossless compares them with what
// it writes, and would refuse a body holding a blank line it does not.
func MessageFromMarkdown(md string) string {
	source := []byte(md)
	doc := fromMarkdown.Parser().Parse(text.NewReader(source))
	for block := doc.FirstChild(); block != nil; block = block.NextSibling() {
		prev := previousShownBlock(block)
		if block.Kind() != ast.KindParagraph || prev == nil || prev.Kind() != ast.KindList || endsInItsOwnGap(prev) {
			continue
		}
		blank := ast.NewParagraph()
		blank.AppendChild(blank, ast.NewString([]byte(" ")))
		doc.InsertBefore(doc, block, blank)
	}
	var buf bytes.Buffer
	if err := fromMarkdown.Renderer().Render(&buf, source, doc); err != nil {
		return textAsHTML(md)
	}
	return strings.TrimSpace(buf.String())
}

// previousShownBlock is the block before this one, past any link reference definitions,
// which stay in the document and show nothing.
func previousShownBlock(block ast.Node) ast.Node {
	prev := block.PreviousSibling()
	for prev != nil && prev.Kind() == ast.KindLinkReferenceDefinition {
		prev = prev.PreviousSibling()
	}
	return prev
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
