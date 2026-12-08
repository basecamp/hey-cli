package mailhtml

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/basecamp/hey-cli/internal/htmlutil"
)

const maxUnwrapDepth = 4

// SanitizeOptions configures AST email HTML sanitization.
type SanitizeOptions struct {
	ScopeClass        string
	AllowRemoteImages bool
	AvatarBaseURL     string
	EntryID           int64
	CollapseQuotes    bool
	QuoteExpanded     bool
	WrapHScroll       bool
}

// SanitizeResult holds the sanitized HTML fragment, hoisted scoped CSS, and tracker stats.
type SanitizeResult struct {
	HTML            string
	ScopedCSS       string
	BlockedTrackers int
	HasRemoteImages bool
}

var (
	reBase64Raster = regexp.MustCompile(`(?i)^data:image/(?:png|jpeg|jpg|gif|webp);base64,[a-z0-9+/=\s]+$`)
)

var droppedElements = map[string]bool{
	"script":           true,
	"iframe":           true,
	"frame":            true,
	"frameset":         true,
	"object":           true,
	"embed":            true,
	"applet":           true,
	"title":            true,
	"noscript":         true,
	"base":             true,
	"meta":             true,
	"link":             true,
	"form":             true,
	"input":            true,
	"button":           true,
	"textarea":         true,
	"select":           true,
	"option":           true,
	"set":              true,
	"animate":          true,
	"animatemotion":    true,
	"animatetransform": true,
}

type trixPayload struct {
	URL         string `json:"url"`
	Filename    string `json:"filename"`
	ContentType string `json:"contentType"`
	Content     string `json:"content"`
}

// SanitizeFragment parses rawHTML into an HTML5 AST, unwraps Trix/ActionText and
// document wrappers, strips unsafe elements/attributes/URLs/CSS, scopes <style>
// blocks under ScopeClass, and applies remote image / quote / hscroll transforms.
func SanitizeFragment(rawHTML string, opts SanitizeOptions) SanitizeResult {
	if strings.TrimSpace(rawHTML) == "" {
		return SanitizeResult{}
	}

	unwrapped := htmlutil.UnwrapTrixContent(rawHTML)
	doc, err := html.Parse(strings.NewReader(unwrapped))
	if err != nil {
		return SanitizeResult{}
	}

	var res SanitizeResult
	var styleBuf strings.Builder
	s := &sanitizer{
		opts:     opts,
		styleBuf: &styleBuf,
		res:      &res,
	}

	outNodes := s.sanitizeChildren(doc, 0, false)
	root := &html.Node{Type: html.DocumentNode}
	for _, n := range outNodes {
		root.AppendChild(n)
	}

	if opts.CollapseQuotes {
		collapseQuotedReplyAST(root, opts.EntryID, opts.QuoteExpanded)
	}
	if opts.WrapHScroll {
		wrapHScrollNodes(root)
	}

	var b strings.Builder
	for c := root.FirstChild; c != nil; c = c.NextSibling {
		_ = html.Render(&b, c)
	}
	res.HTML = b.String()
	res.ScopedCSS = styleBuf.String()
	return res
}

type sanitizer struct {
	opts     SanitizeOptions
	styleBuf *strings.Builder
	res      *SanitizeResult
}

func (s *sanitizer) sanitizeChildren(parent *html.Node, depth int, inSVG bool) []*html.Node {
	var out []*html.Node
	for c := parent.FirstChild; c != nil; c = c.NextSibling {
		out = append(out, s.sanitizeNode(c, depth, inSVG)...)
	}
	return out
}

func (s *sanitizer) sanitizeNode(n *html.Node, depth int, inSVG bool) []*html.Node {
	switch n.Type {
	case html.TextNode:
		return []*html.Node{{Type: html.TextNode, Data: n.Data}}
	case html.CommentNode, html.DoctypeNode:
		return nil
	case html.DocumentNode:
		return s.sanitizeChildren(n, depth, inSVG)
	case html.ElementNode:
		tag := strings.ToLower(n.Data)
		if droppedElements[tag] {
			return nil
		}
		if inSVG && (tag == "foreignobject" || tag == "script") {
			return nil
		}

		// Unwrap document/shadow wrappers while promoting safe children.
		switch tag {
		case "html", "body", "shadow-content", "template":
			return s.sanitizeChildren(n, depth, inSVG)
		case "head":
			var promoted []*html.Node
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.ElementNode && strings.ToLower(c.Data) == "style" {
					promoted = append(promoted, s.sanitizeNode(c, depth, false)...)
				}
			}
			return promoted
		case "style":
			var cssText strings.Builder
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.TextNode {
					cssText.WriteString(c.Data)
				}
			}
			if scoped := sanitizeAndScopeStyleBlock(cssText.String(), s.opts.ScopeClass); scoped != "" {
				s.styleBuf.WriteString(scoped)
			}
			return nil
		case "figure":
			if nodes, handled := s.unwrapTrixFigure(n, depth); handled {
				return nodes
			}
		case "action-text-attachment":
			return s.unwrapActionTextAttachment(n, depth)
		}

		clone := &html.Node{
			Type:     html.ElementNode,
			Data:     n.Data,
			DataAtom: n.DataAtom,
		}
		if inSVG || tag == "svg" {
			clone.Namespace = n.Namespace
		}

		if tag == "img" || tag == "source" {
			s.sanitizeImgAttrs(n, clone)
		} else {
			s.sanitizeAttrs(n, clone, inSVG || tag == "svg")
		}

		childInSVG := inSVG || tag == "svg"
		for _, child := range s.sanitizeChildren(n, depth, childInSVG) {
			clone.AppendChild(child)
		}
		return []*html.Node{clone}
	default:
		return nil
	}
}

func (s *sanitizer) unwrapTrixFigure(n *html.Node, depth int) ([]*html.Node, bool) {
	rawJSON := getAttr(n, "data-trix-attachment")
	if rawJSON == "" || depth >= maxUnwrapDepth {
		return nil, false
	}
	var att trixPayload
	if err := json.Unmarshal([]byte(rawJSON), &att); err != nil {
		return nil, false
	}
	ct := strings.ToLower(strings.TrimSpace(att.ContentType))
	if strings.HasPrefix(ct, "text/html") && att.Content != "" {
		return s.parseAndSanitizeSubfragment(att.Content, depth+1), true
	}
	if (ct == "image" || strings.HasPrefix(ct, "image/")) && att.URL != "" && !hasDescendantTag(n, "img") {
		fig := &html.Node{Type: html.ElementNode, Data: "figure", DataAtom: atom.Figure}
		img := &html.Node{
			Type:     html.ElementNode,
			Data:     "img",
			DataAtom: atom.Img,
			Attr: []html.Attribute{
				{Key: "src", Val: att.URL},
				{Key: "alt", Val: att.Filename},
			},
		}
		s.sanitizeImgAttrs(img, img)
		fig.AppendChild(img)
		for _, child := range s.sanitizeChildren(n, depth+1, false) {
			fig.AppendChild(child)
		}
		return []*html.Node{fig}, true
	}
	return nil, false
}

func (s *sanitizer) unwrapActionTextAttachment(n *html.Node, depth int) []*html.Node {
	if depth >= maxUnwrapDepth {
		return nil
	}
	ct := strings.ToLower(strings.TrimSpace(getAttr(n, "content-type")))
	content := getAttr(n, "content")
	rawURL := getAttr(n, "url")
	filename := getAttr(n, "filename")
	caption := getAttr(n, "caption")
	width := getAttr(n, "width")
	height := getAttr(n, "height")

	if strings.HasPrefix(ct, "text/html") && content != "" && filename == "" {
		out := s.parseAndSanitizeSubfragment(content, depth+1)
		out = append(out, s.sanitizeChildren(n, depth+1, false)...)
		return out
	}
	if (ct == "image" || strings.HasPrefix(ct, "image/")) && rawURL != "" {
		if hasDescendantTag(n, "img") {
			return s.sanitizeChildren(n, depth+1, false)
		}
		img := &html.Node{
			Type:     html.ElementNode,
			Data:     "img",
			DataAtom: atom.Img,
			Attr:     []html.Attribute{{Key: "src", Val: rawURL}},
		}
		if width != "" {
			img.Attr = append(img.Attr, html.Attribute{Key: "width", Val: width})
		}
		if height != "" {
			img.Attr = append(img.Attr, html.Attribute{Key: "height", Val: height})
		}
		if caption != "" {
			img.Attr = append(img.Attr, html.Attribute{Key: "alt", Val: caption})
		} else if filename != "" {
			img.Attr = append(img.Attr, html.Attribute{Key: "alt", Val: filename})
		}
		sanitizedImg := &html.Node{Type: html.ElementNode, Data: "img", DataAtom: atom.Img}
		s.sanitizeImgAttrs(img, sanitizedImg)
		children := s.sanitizeChildren(n, depth+1, false)
		out := make([]*html.Node, 0, 1+len(children))
		out = append(out, sanitizedImg)
		out = append(out, children...)
		return out
	}
	return s.sanitizeChildren(n, depth+1, false)
}

func (s *sanitizer) parseAndSanitizeSubfragment(raw string, depth int) []*html.Node {
	ctxNode := &html.Node{Type: html.ElementNode, Data: "body", DataAtom: atom.Body}
	nodes, err := html.ParseFragment(strings.NewReader(htmlutil.UnwrapTrixContent(raw)), ctxNode)
	if err != nil {
		return nil
	}
	var out []*html.Node
	for _, n := range nodes {
		out = append(out, s.sanitizeNode(n, depth, false)...)
	}
	return out
}

func (s *sanitizer) sanitizeAttrs(src, dst *html.Node, inSVG bool) {
	tag := strings.ToLower(src.Data)
	for _, attr := range src.Attr {
		keyLower := strings.ToLower(strings.TrimSpace(attr.Key))
		if keyLower == "" || strings.HasPrefix(keyLower, "on") {
			continue
		}
		switch keyLower {
		case "srcdoc", "formaction", "ping", "srcset":
			continue
		case "background":
			s.sanitizeBackgroundAttr(attr.Val, dst)
		case "style":
			if cleaned := sanitizeInlineStyle(attr.Val); cleaned != "" {
				dst.Attr = append(dst.Attr, html.Attribute{Key: "style", Val: cleaned})
			}
		case "href", "src", "poster", "action":
			if keyLower == "href" && inSVG && tag == "use" {
				if isSafeFragmentURL(attr.Val) {
					dst.Attr = append(dst.Attr, html.Attribute{Key: attr.Key, Val: strings.TrimSpace(attr.Val)})
				}
				continue
			}
			allowDataImage := keyLower == "src" || keyLower == "poster"
			if safe, ok := s.sanitizeURL(attr.Val, allowDataImage); ok {
				dst.Attr = append(dst.Attr, html.Attribute{Key: keyLower, Val: safe})
			}
		case "xlink:href":
			if inSVG && tag == "use" {
				if isSafeFragmentURL(attr.Val) {
					dst.Attr = append(dst.Attr, html.Attribute{Namespace: attr.Namespace, Key: attr.Key, Val: strings.TrimSpace(attr.Val)})
				}
				continue
			}
			if safe, ok := s.sanitizeURL(attr.Val, false); ok {
				dst.Attr = append(dst.Attr, html.Attribute{Namespace: attr.Namespace, Key: attr.Key, Val: safe})
			}
		default:
			dst.Attr = append(dst.Attr, attr)
		}
	}
}

func (s *sanitizer) sanitizeImgAttrs(src, dst *html.Node) {
	var blockedThisImg bool
	for _, attr := range src.Attr {
		keyLower := strings.ToLower(strings.TrimSpace(attr.Key))
		if keyLower == "" || strings.HasPrefix(keyLower, "on") {
			continue
		}
		switch keyLower {
		case "srcdoc", "formaction", "ping":
			continue
		case "background":
			s.sanitizeBackgroundAttr(attr.Val, dst)
		case "style":
			if cleaned := sanitizeInlineStyle(attr.Val); cleaned != "" {
				dst.Attr = append(dst.Attr, html.Attribute{Key: "style", Val: cleaned})
			}
		case "src":
			safe, ok := s.sanitizeURL(attr.Val, true)
			if !ok {
				continue
			}
			if isRemoteHTTPURL(safe) && !s.isAvatarAssetURL(safe) {
				s.res.HasRemoteImages = true
				if !s.opts.AllowRemoteImages {
					dst.Attr = append(dst.Attr, html.Attribute{Key: "data-blocked-src", Val: safe})
					blockedThisImg = true
					continue
				}
			}
			dst.Attr = append(dst.Attr, html.Attribute{Key: "src", Val: safe})
		case "srcset":
			sanitized, hasRemote := s.sanitizeSrcset(attr.Val)
			if sanitized == "" {
				continue
			}
			if hasRemote {
				s.res.HasRemoteImages = true
				if !s.opts.AllowRemoteImages {
					dst.Attr = append(dst.Attr, html.Attribute{Key: "data-blocked-srcset", Val: sanitized})
					blockedThisImg = true
					continue
				}
			}
			dst.Attr = append(dst.Attr, html.Attribute{Key: "srcset", Val: sanitized})
		default:
			dst.Attr = append(dst.Attr, attr)
		}
	}
	if blockedThisImg {
		s.res.BlockedTrackers++
	}
}

func (s *sanitizer) sanitizeBackgroundAttr(raw string, dst *html.Node) {
	safe, ok := s.sanitizeURL(raw, true)
	if !ok {
		return
	}
	if isRemoteHTTPURL(safe) && !s.isAvatarAssetURL(safe) {
		s.res.HasRemoteImages = true
		if !s.opts.AllowRemoteImages {
			dst.Attr = append(dst.Attr, html.Attribute{Key: "data-blocked-background", Val: safe})
			s.res.BlockedTrackers++
			return
		}
	}
	dst.Attr = append(dst.Attr, html.Attribute{Key: "background", Val: safe})
}

func (s *sanitizer) sanitizeSrcset(raw string) (string, bool) {
	var parts []string
	hasRemote := false
	for _, candidate := range strings.Split(raw, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		fields := strings.Fields(candidate)
		if len(fields) == 0 {
			continue
		}
		safe, ok := s.sanitizeURL(fields[0], true)
		if !ok {
			continue
		}
		if isRemoteHTTPURL(safe) && !s.isAvatarAssetURL(safe) {
			hasRemote = true
		}
		if len(fields) > 1 {
			parts = append(parts, safe+" "+strings.Join(fields[1:], " "))
		} else {
			parts = append(parts, safe)
		}
	}
	return strings.Join(parts, ", "), hasRemote
}

func (s *sanitizer) isAvatarAssetURL(raw string) bool {
	base := s.opts.AvatarBaseURL
	if base == "" {
		base = defaultAvatarBaseURL
	}
	return strings.HasPrefix(strings.ToLower(raw), strings.ToLower(base))
}

func (s *sanitizer) sanitizeURL(raw string, allowDataImage bool) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	// Strip ASCII control characters / whitespace used to obfuscate schemes like "java\tscript:".
	cleanSchemeCheck := strings.Map(func(r rune) rune {
		if r <= 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, trimmed)

	if strings.HasPrefix(cleanSchemeCheck, "#") {
		return trimmed, true
	}
	if strings.HasPrefix(cleanSchemeCheck, "//") {
		return "", false
	}
	lowerCheck := strings.ToLower(cleanSchemeCheck)
	if strings.HasPrefix(lowerCheck, "data:") {
		if allowDataImage && reBase64Raster.MatchString(cleanSchemeCheck) {
			return trimmed, true
		}
		return "", false
	}

	u, err := url.Parse(cleanSchemeCheck)
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https", "http":
		if u.Host == "" {
			return "", false
		}
		return trimmed, true
	case "mailto", "tel":
		return trimmed, true
	default:
		return "", false
	}
}

func isRemoteHTTPURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func isSafeFragmentURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return strings.HasPrefix(trimmed, "#") && len(trimmed) > 1
}

func hasDescendantTag(n *html.Node, tag string) bool {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode && strings.EqualFold(c.Data, tag) {
			return true
		}
		if hasDescendantTag(c, tag) {
			return true
		}
	}
	return false
}

func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func setAttr(n *html.Node, key, val string) {
	for i := range n.Attr {
		if strings.EqualFold(n.Attr[i].Key, key) {
			n.Attr[i].Val = val
			return
		}
	}
	n.Attr = append(n.Attr, html.Attribute{Key: key, Val: val})
}

func removeAttr(n *html.Node, key string) {
	kept := n.Attr[:0]
	for _, a := range n.Attr {
		if !strings.EqualFold(a.Key, key) {
			kept = append(kept, a)
		}
	}
	n.Attr = kept
}

func hasClass(n *html.Node, className string) bool {
	for _, f := range strings.Fields(getAttr(n, "class")) {
		if f == className {
			return true
		}
	}
	return false
}

func wrapHScrollNodes(root *html.Node) {
	var targets []*html.Node
	var collect func(*html.Node)
	collect = func(n *html.Node) {
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			if tag == "table" || tag == "pre" {
				if n.Parent == nil || !hasClass(n.Parent, "hscroll-wrap") {
					targets = append(targets, n)
				}
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			collect(c)
		}
	}
	collect(root)

	for _, target := range targets {
		parent := target.Parent
		if parent == nil {
			continue
		}
		wrap := &html.Node{
			Type:     html.ElementNode,
			Data:     "div",
			DataAtom: atom.Div,
			Attr:     []html.Attribute{{Key: "class", Val: "hscroll-wrap"}},
		}
		parent.InsertBefore(wrap, target)
		parent.RemoveChild(target)
		wrap.AppendChild(target)
	}
}

func collapseQuotedReplyAST(root *html.Node, entryID int64, expanded bool) {
	if normalizeExistingQuotes(root, entryID, expanded) {
		return
	}

	// Find the first trailing quote container or trailing blockquote among top-level children.
	var quoteStart *html.Node
	for c := root.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode {
			continue
		}
		if isQuoteContainer(c) {
			quoteStart = c
			break
		}
		if strings.EqualFold(c.Data, "blockquote") && onlyWhitespaceOrEmptyAfter(c.NextSibling) {
			quoteStart = c
			break
		}
	}
	if quoteStart == nil {
		return
	}

	// Include an immediately preceding <hr> or "On ... wrote:" attribution line if present.
	cut := quoteStart
	for prev := cut.PrevSibling; prev != nil; prev = prev.PrevSibling {
		if prev.Type == html.TextNode && strings.TrimSpace(prev.Data) == "" {
			continue
		}
		if prev.Type == html.ElementNode && (strings.EqualFold(prev.Data, "hr") || strings.EqualFold(prev.Data, "br") || isEmptySpacerNode(prev) || isAttributionLine(prev)) {
			cut = prev
			continue
		}
		break
	}

	// Never collapse the entire email if there's no visible text before the quote.
	if !hasVisibleTextBefore(root, cut) {
		return
	}

	details := newHeyQuoteDetails(entryID, expanded)
	root.InsertBefore(details, cut)
	for cur := cut; cur != nil; {
		next := cur.NextSibling
		root.RemoveChild(cur)
		details.AppendChild(cur)
		cur = next
	}
}

func normalizeExistingQuotes(root *html.Node, entryID int64, expanded bool) bool {
	found := false
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && strings.EqualFold(n.Data, "details") && hasClass(n, "hey-quote") {
			found = true
			if expanded {
				setAttr(n, "open", "")
			} else {
				removeAttr(n, "open")
			}
			var existingSummary *html.Node
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.ElementNode && strings.EqualFold(c.Data, "summary") {
					existingSummary = c
					break
				}
			}
			summary := newHeyQuoteSummary(entryID)
			if existingSummary != nil {
				n.InsertBefore(summary, existingSummary)
				n.RemoveChild(existingSummary)
			} else {
				n.InsertBefore(summary, n.FirstChild)
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return found
}

func newHeyQuoteDetails(entryID int64, expanded bool) *html.Node {
	attrs := []html.Attribute{{Key: "class", Val: "hey-quote"}}
	if expanded {
		attrs = append(attrs, html.Attribute{Key: "open", Val: ""})
	}
	details := &html.Node{
		Type:     html.ElementNode,
		Data:     "details",
		DataAtom: atom.Details,
		Attr:     attrs,
	}
	details.AppendChild(newHeyQuoteSummary(entryID))
	return details
}

func newHeyQuoteSummary(entryID int64) *html.Node {
	summary := &html.Node{
		Type:     html.ElementNode,
		Data:     "summary",
		DataAtom: atom.Summary,
		Attr:     []html.Attribute{{Key: "title", Val: "Show quoted text"}},
	}
	link := &html.Node{
		Type:     html.ElementNode,
		Data:     "a",
		DataAtom: atom.A,
		Attr: []html.Attribute{
			{Key: "class", Val: "quote-toggle"},
			{Key: "href", Val: "hey-action://toggle-quote/" + strconv.FormatInt(entryID, 10)},
		},
	}
	for range 3 {
		link.AppendChild(&html.Node{Type: html.ElementNode, Data: "i", DataAtom: atom.I})
	}
	summary.AppendChild(link)
	return summary
}

func isQuoteContainer(n *html.Node) bool {
	for _, cls := range []string{
		"gmail_quote", "gmail_quote_container", "gmail_extra",
		"moz-cite-prefix", "yahoo_quoted", "OutlookMessageHeader",
	} {
		if hasClass(n, cls) {
			return true
		}
	}
	id := getAttr(n, "id")
	return id == "appendonsend" || id == "divRplyFwdMsg"
}

func onlyWhitespaceOrEmptyAfter(n *html.Node) bool {
	for cur := n; cur != nil; cur = cur.NextSibling {
		if strings.TrimSpace(nodeText(cur)) != "" {
			return false
		}
	}
	return true
}

func isEmptySpacerNode(n *html.Node) bool {
	if n.Type != html.ElementNode {
		return false
	}
	tag := strings.ToLower(n.Data)
	if tag != "div" && tag != "p" {
		return false
	}
	return strings.TrimSpace(strings.ReplaceAll(nodeText(n), "\u00a0", " ")) == ""
}

func isAttributionLine(n *html.Node) bool {
	text := strings.TrimSpace(nodeText(n))
	if text == "" || len(text) > 220 {
		return false
	}
	lower := strings.ToLower(text)
	hasPrefix := strings.HasPrefix(lower, "on ") || strings.HasPrefix(lower, "den ") ||
		strings.HasPrefix(lower, "am ") || strings.HasPrefix(lower, "le ") || strings.HasPrefix(lower, "el ")
	hasSuffix := strings.HasSuffix(lower, "wrote:") || strings.HasSuffix(lower, "skrev:") ||
		strings.HasSuffix(lower, "schrieb:") || strings.HasSuffix(lower, "écrit:") || strings.HasSuffix(lower, "escribió:")
	return hasPrefix && hasSuffix
}

func hasVisibleTextBefore(root, stop *html.Node) bool {
	for c := root.FirstChild; c != nil && c != stop; c = c.NextSibling {
		if strings.TrimSpace(nodeText(c)) != "" || hasDescendantTag(c, "img") {
			return true
		}
	}
	return false
}

func nodeText(n *html.Node) string {
	if n == nil {
		return ""
	}
	if n.Type == html.TextNode {
		return n.Data
	}
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		b.WriteString(nodeText(c))
	}
	return b.String()
}
