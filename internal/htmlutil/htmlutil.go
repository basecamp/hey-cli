package htmlutil

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/net/html"

	attachmentfiles "github.com/basecamp/hey-cli/internal/attachments"
)

// ToText converts HTML content to plain text, preserving basic structure while
// stripping hidden HTML/CSS and invisible Unicode smuggling sequences.
func ToText(s string) string {
	text, _ := ToTextInspect(s)
	return text
}

// ToTextInspect converts HTML to plain text and reports whether hidden text or
// invisible Unicode smuggling sequences were stripped.
func ToTextInspect(s string) (string, bool) {
	doc, err := html.Parse(strings.NewReader(s))
	if err != nil {
		cleaned, susp := StripInvisibleUnicode(s)
		return strings.TrimSpace(cleaned), susp
	}
	hiddenClasses := collectHiddenClasses(doc)
	var b strings.Builder
	hasHidden := false
	walkNodeSafe(&b, doc, 0, hiddenClasses, &hasHidden)
	// Collapse runs of 3+ newlines into 2
	result, suspUnicode := StripInvisibleUnicode(b.String())
	if suspUnicode {
		hasHidden = true
	}
	for strings.Contains(result, "\n\n\n") {
		result = strings.ReplaceAll(result, "\n\n\n", "\n\n")
	}
	return strings.TrimSpace(result), hasHidden
}

// MessageSourceText returns the source-backed text carried by HTML message content.
func MessageSourceText(s string) string {
	doc, err := html.Parse(strings.NewReader(s))
	if err != nil {
		return ""
	}
	var b strings.Builder
	walkMessageSourceNode(&b, doc, 0)
	return strings.TrimSpace(b.String())
}

// PrependHTML adds an HTML note before existing HTML content.
func PrependHTML(content, note string) string {
	note = strings.TrimSpace(note)
	if note == "" {
		return content
	}
	return note + "<br>" + content
}

// ExtractImageURLs finds image URLs from <img src> tags and
// <figure data-trix-attachment> elements.
func ExtractImageURLs(s string) []string {
	doc, err := html.Parse(strings.NewReader(s))
	if err != nil {
		return nil
	}
	var urls []string
	findImages(doc, &urls, 0)
	return urls
}

// Attachment describes a downloadable file embedded in rich-text content.
type Attachment struct {
	URL         string
	Filename    string
	ContentType string
	ByteSize    *int64
	SGID        string
	// Embedded reports whether the file comes from an opaque embedded HTML body.
	Embedded bool
}

// ExtractAttachments returns downloadable files in their document order.
func ExtractAttachments(s string) []Attachment {
	doc, err := html.Parse(strings.NewReader(s))
	if err != nil {
		return nil
	}
	var attachments []Attachment
	findAttachments(doc, &attachments, 0)
	return attachments
}

func walkNodeSafe(b *strings.Builder, n *html.Node, depth int, hiddenClasses map[string]bool, hasHidden *bool) {
	switch n.Type { //nolint:exhaustive // only text and element nodes need handling
	case html.TextNode:
		b.WriteString(n.Data)
	case html.ElementNode:
		if elementHidesPromptText(n, hiddenClasses) {
			if hasHidden != nil && subtreeHasNonTrivialText(n) {
				*hasHidden = true
			}
			return
		}
		switch n.Data {
		case "script", "style":
			return
		case "br":
			b.WriteString("\n")
		case "img":
			if isDecorativeImage(getAttr(n, "width"), getAttr(n, "height")) {
				return
			}
			alt, _ := StripInvisibleUnicode(getAttr(n, "alt"))
			if alt != "" {
				fmt.Fprintf(b, "[%s]", alt)
			} else {
				b.WriteString("[image]")
			}
			return
		case "action-text-attachment":
			if isImageContentType(getAttr(n, "content-type")) && isDecorativeImage(getAttr(n, "width"), getAttr(n, "height")) {
				return
			}
			if doc := parseEmbeddedActionText(n, depth); doc != nil {
				nestedHidden := collectHiddenClasses(doc)
				walkNodeSafe(b, doc, depth+1, nestedHidden, hasHidden)
			} else if filename := getAttr(n, "filename"); filename != "" {
				fmt.Fprintf(b, "\n[%s]\n", filename)
			}
			return
		case "figure":
			if att := parseTrixAttachment(n); att != nil {
				if att.Filename != "" {
					fmt.Fprintf(b, "\n[%s]\n", att.Filename)
					return
				}
				// HEY wraps pasted rich HTML in text/html trix attachments
				// whose markup sits in the JSON "content" field. Render it.
				if att.Content != "" {
					if doc := parseEmbeddedContent(att.Content, depth); doc != nil {
						nestedHidden := collectHiddenClasses(doc)
						walkNodeSafe(b, doc, depth+1, nestedHidden, hasHidden)
						return
					}
				}
			}
		case "p", "div", "h1", "h2", "h3", "h4", "h5", "h6", "blockquote":
			b.WriteString("\n")
			walkChildrenSafe(b, n, depth, hiddenClasses, hasHidden)
			b.WriteString("\n")
			return
		case "li":
			b.WriteString("\n  • ")
			walkChildrenSafe(b, n, depth, hiddenClasses, hasHidden)
			return
		case "ul", "ol":
			b.WriteString("\n")
			walkChildrenSafe(b, n, depth, hiddenClasses, hasHidden)
			b.WriteString("\n")
			return
		case "hr":
			b.WriteString("\n───\n")
			return
		}
	}
	walkChildrenSafe(b, n, depth, hiddenClasses, hasHidden)
}

func walkChildrenSafe(b *strings.Builder, n *html.Node, depth int, hiddenClasses map[string]bool, hasHidden *bool) {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walkNodeSafe(b, c, depth, hiddenClasses, hasHidden)
	}
}

type trixAttachment struct {
	URL         string `json:"url"`
	Filename    string `json:"filename"`
	ContentType string `json:"contentType"`
	Filesize    *int64 `json:"filesize"`
	SGID        string `json:"sgid"`
	Content     string `json:"content"`
}

func walkMessageSourceNode(b *strings.Builder, n *html.Node, depth int) {
	switch n.Type { //nolint:exhaustive // only text and element nodes need handling
	case html.TextNode:
		b.WriteString(n.Data)
	case html.ElementNode:
		if !elementProvidesMessageSourceText(n) {
			return
		}
		switch n.Data {
		case "br":
			b.WriteByte('\n')
			return
		case "hr":
			writeMessageSourceBoundary(b)
			return
		case "action-text-attachment":
			if doc := parseEmbeddedActionText(n, depth); doc != nil {
				writeMessageSourceBoundary(b)
				walkMessageSourceNode(b, doc, depth+1)
				writeMessageSourceBoundary(b)
			}
			return
		case "template":
			if depth == 0 || n.Parent == nil || n.Parent.Data != "shadow-content" {
				return
			}
		case "details":
			if !hasAttr(n, "open") {
				walkClosedDetailsSummary(b, n, depth)
				return
			}
		case "figure":
			if att := parseTrixAttachment(n); att != nil && att.Filename == "" && att.Content != "" {
				if doc := parseEmbeddedContent(att.Content, depth); doc != nil {
					writeMessageSourceBoundary(b)
					walkMessageSourceNode(b, doc, depth+1)
					writeMessageSourceBoundary(b)
					return
				}
			}
		}
		if messageBlockElement(n) {
			writeMessageSourceBoundary(b)
			walkMessageSourceChildren(b, n, depth)
			writeMessageSourceBoundary(b)
			return
		}
	}
	walkMessageSourceChildren(b, n, depth)
}

func elementProvidesMessageSourceText(n *html.Node) bool {
	if hasAttr(n, "hidden") || hasAttr(n, "inert") || inlineStyleHidesText(getAttr(n, "style")) {
		return false
	}
	switch n.Data {
	case "script", "style", "noscript", "head":
		return false
	case "dialog":
		return hasAttr(n, "open")
	default:
		return true
	}
}

func inlineStyleHidesText(style string) bool {
	display, _ := inlineStyleProperty(style, "display")
	visibility, _ := inlineStyleProperty(style, "visibility")
	contentVisibility, _ := inlineStyleProperty(style, "content-visibility")
	userSelect, _ := inlineStyleProperty(style, "user-select", "-webkit-user-select")
	return display == "none" || visibility == "hidden" || visibility == "collapse" ||
		contentVisibility == "hidden" || userSelect == "none"
}

func inlineStyleProperty(style string, names ...string) (string, bool) {
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		wanted[name] = true
	}
	var selected string
	selectedImportant := false
	found := false
	for declaration := range strings.SplitSeq(strings.ToLower(style), ";") {
		property, value, ok := strings.Cut(declaration, ":")
		if !ok || !wanted[strings.TrimSpace(property)] {
			continue
		}
		value = strings.TrimSpace(value)
		important := strings.HasSuffix(value, "!important")
		if important {
			value = strings.TrimSpace(strings.TrimSuffix(value, "!important"))
		}
		if !found || important || !selectedImportant {
			selected = value
			selectedImportant = important
			found = true
		}
	}
	return selected, found
}

func messageBlockElement(n *html.Node) bool {
	if display, ok := inlineStyleProperty(getAttr(n, "style"), "display"); ok {
		kind := display
		if fields := strings.Fields(display); len(fields) > 0 {
			kind = fields[0]
		}
		switch kind {
		case "inline", "inline-block", "inline-flex", "inline-grid", "inline-table", "contents":
			return false
		case "block", "flow-root", "flex", "grid", "list-item", "table", "table-caption", "table-cell", "table-footer-group", "table-header-group", "table-row", "table-row-group":
			return true
		}
	}
	switch n.Data {
	case "address", "article", "aside", "blockquote", "caption", "dd", "details", "div", "dl", "dt", "fieldset", "figcaption", "figure", "footer", "form", "h1", "h2", "h3", "h4", "h5", "h6", "header", "hgroup", "li", "main", "menu", "nav", "ol", "p", "pre", "section", "summary", "table", "tbody", "td", "tfoot", "th", "thead", "tr", "ul":
		return true
	default:
		return false
	}
}

func walkClosedDetailsSummary(b *strings.Builder, details *html.Node, depth int) {
	for child := details.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == html.ElementNode && child.Data == "summary" {
			walkMessageSourceNode(b, child, depth)
			return
		}
	}
}

func walkMessageSourceChildren(b *strings.Builder, n *html.Node, depth int) {
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		walkMessageSourceNode(b, child, depth)
	}
}

func writeMessageSourceBoundary(b *strings.Builder) {
	if b.Len() > 0 {
		b.WriteByte('\n')
	}
}

func parseTrixAttachment(n *html.Node) *trixAttachment {
	raw := getAttr(n, "data-trix-attachment")
	if raw == "" {
		return nil
	}
	var att trixAttachment
	if err := json.Unmarshal([]byte(raw), &att); err != nil {
		return nil
	}
	return &att
}

// embeddedActionTextContent returns the markup an unnamed text/html attachment carries
// in its content attribute. HEY renders any other attachment as itself, whatever
// content it carries.
func embeddedActionTextContent(n *html.Node) string {
	if getAttr(n, "filename") != "" || !isHTMLContentType(getAttr(n, "content-type")) {
		return ""
	}
	return getAttr(n, "content")
}

func parseEmbeddedActionText(n *html.Node, depth int) *html.Node {
	content := embeddedActionTextContent(n)
	if content == "" {
		return nil
	}
	return parseEmbeddedContent(content, depth)
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func hasAttr(n *html.Node, key string) bool {
	for _, attribute := range n.Attr {
		if attribute.Key == key {
			return true
		}
	}
	return false
}

// embeddedContentDepthLimit stops a pathological chain of attachments that
// each embed another from recursing without end.
const embeddedContentDepthLimit = 4

// parseEmbeddedContent parses the markup inside a text/html Trix attachment,
// returning nil once the nesting passes embeddedContentDepthLimit.
func parseEmbeddedContent(content string, depth int) *html.Node {
	if depth >= embeddedContentDepthLimit {
		return nil
	}
	doc, err := html.Parse(strings.NewReader(content))
	if err != nil {
		return nil
	}
	return doc
}

func findAttachments(n *html.Node, attachments *[]Attachment, depth int) {
	if n.Type == html.ElementNode {
		switch n.Data {
		case "action-text-attachment":
			attachment := Attachment{
				URL:         getAttr(n, "url"),
				Filename:    getAttr(n, "filename"),
				ContentType: getAttr(n, "content-type"),
				ByteSize:    parseAttachmentByteSize(getAttr(n, "filesize")),
				SGID:        getAttr(n, "sgid"),
				Embedded:    depth > 0,
			}
			switch {
			case attachmentfiles.IsHEYBlobURL(attachment.URL) && attachment.Filename != "":
				*attachments = append(*attachments, attachment)
			case isHTMLContentType(attachment.ContentType) && getAttr(n, "content") != "":
				if doc := parseEmbeddedContent(getAttr(n, "content"), depth); doc != nil {
					findAttachments(doc, attachments, depth+1)
				}
			}
		case "figure":
			trix := parseTrixAttachment(n)
			switch {
			case trix == nil:
			case attachmentfiles.IsHEYBlobURL(trix.URL) && trix.Filename != "":
				*attachments = append(*attachments, Attachment{
					URL:         trix.URL,
					Filename:    trix.Filename,
					ContentType: trix.ContentType,
					ByteSize:    nonnegativeAttachmentByteSize(trix.Filesize),
					SGID:        trix.SGID,
					Embedded:    depth > 0,
				})
			case trix.Content != "":
				// An inbound email's files are inside the embedded markup, not
				// on the figure that wraps it. The wrapper itself is not listed:
				// an embedded body is not a downloadable file.
				if doc := parseEmbeddedContent(trix.Content, depth); doc != nil {
					findAttachments(doc, attachments, depth+1)
				}
			}
		}
	}
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		findAttachments(child, attachments, depth)
	}
}

func isHTMLContentType(contentType string) bool {
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	return contentType == "text/html" || strings.HasPrefix(contentType, "text/html;")
}

func isImageContentType(contentType string) bool {
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	return contentType == "image" || strings.HasPrefix(contentType, "image/")
}

// An image that declares icon-sized dimensions is decoration: an avatar beside the name
// it repeats, a glyph beside its label, a tracking pixel. The text alongside carries the
// meaning, and in a terminal the image's URL would be the widest thing on the page, so a
// decorative image is not rendered at all. Notification emails are where this bites —
// a Basecamp digest carries hundreds of 11–40px avatars and icons around its words.
// 64px holds those with room to spare, while a content image — a screenshot, a photo,
// a preview — declares its real size or declares nothing.
const decorativeImageMaxPixels = 64

// isDecorativeImage reports whether width and height declare an icon-sized image. Only
// an image declaring both dimensions is decoration by this rule: a missing or malformed
// dimension keeps the image, because most content images declare none.
func isDecorativeImage(width, height string) bool {
	w, errW := strconv.Atoi(width)
	h, errH := strconv.Atoi(height)
	return errW == nil && errH == nil &&
		w >= 0 && h >= 0 && w <= decorativeImageMaxPixels && h <= decorativeImageMaxPixels
}

func parseAttachmentByteSize(value string) *int64 {
	if value == "" {
		return nil
	}
	size, err := strconv.ParseInt(value, 10, 64)
	if err != nil || size < 0 {
		return nil
	}
	return &size
}

func nonnegativeAttachmentByteSize(size *int64) *int64 {
	if size == nil || *size < 0 {
		return nil
	}
	return size
}

func findImages(n *html.Node, urls *[]string, depth int) {
	if n.Type == html.ElementNode {
		switch n.Data {
		case "img":
			if src := getAttr(n, "src"); src != "" && !isDecorativeImage(getAttr(n, "width"), getAttr(n, "height")) {
				*urls = append(*urls, src)
			}
		case "action-text-attachment":
			// A decorative attachment's subtree is skipped whole: Action Text can
			// carry the attachment's rendered <img> as a child, and that is the
			// same decoration under another URL.
			if isImageContentType(getAttr(n, "content-type")) && isDecorativeImage(getAttr(n, "width"), getAttr(n, "height")) {
				return
			}
			if doc := parseEmbeddedActionText(n, depth); doc != nil {
				findImages(doc, urls, depth+1)
			} else if imageURL := getAttr(n, "url"); isImageContentType(getAttr(n, "content-type")) && imageURL != "" {
				*urls = append(*urls, imageURL)
			}
		case "figure":
			att := parseTrixAttachment(n)
			switch {
			case att == nil:
			case att.Filename != "" && att.URL != "" && isImageContentType(att.ContentType):
				*urls = append(*urls, att.URL)
			case att.Content != "":
				// An inbound email's inline images are inside the embedded
				// markup, not on the figure that wraps it.
				if doc := parseEmbeddedContent(att.Content, depth); doc != nil {
					findImages(doc, urls, depth+1)
				}
			}
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		findImages(c, urls, depth)
	}
}
