package mailhtml

import (
	"fmt"
	"hash/fnv"
	stdhtml "html"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/basecamp/hey-cli/internal/store"
)

const defaultAvatarBaseURL = "https://appassets.androidplatform.net/avatars/"

// ThemeTokens carries Omarchy palette colors into HTML/CSS rendering.
type ThemeTokens struct {
	IsLight          bool   `json:"is_light"`
	Background       string `json:"background"`
	OuterBackground  string `json:"outer_background"`
	Surface          string `json:"surface"`
	Foreground       string `json:"foreground"`
	BrightForeground string `json:"bright_foreground"`
	Muted            string `json:"muted"`
	Accent           string `json:"accent"`
	AccentForeground string `json:"accent_foreground"`
	Link             string `json:"link,omitempty"`
	Radius           int    `json:"radius,omitempty"`
}

// LabelDTO represents a thread label chip.
type LabelDTO struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// ThreadRenderRequest configures RenderThreadHTML.
type ThreadRenderRequest struct {
	TopicID           int64
	Subject           string
	Entries           []store.EntryRecord
	Labels            []LabelDTO
	Palette           ThemeTokens
	AllowRemoteImages bool
	AvatarBaseURL     string
	ExpandedEntryIDs  []int64
	ExpandedQuoteIDs  []int64
}

// FeedItemDTO represents one newsletter item in RenderFeedHTML.
type FeedItemDTO struct {
	Posting  store.PostingRecord
	BodyHTML string
	BodyText string
	ToList   string
}

// FeedRenderRequest configures RenderFeedHTML.
type FeedRenderRequest struct {
	Items             []FeedItemDTO
	TotalCount        int
	Palette           ThemeTokens
	AllowRemoteImages bool
	AvatarBaseURL     string
}

// RenderedDocument is the output of RenderThreadHTML / RenderFeedHTML.
type RenderedDocument struct {
	HTML              string   `json:"html"`
	BlockedTrackers   int      `json:"blocked_trackers"`
	HasRemoteImages   bool     `json:"has_remote_images"`
	ReferencedAvatars []string `json:"referenced_avatars"`
}

// RenderThreadHTML renders a full Ledger HTML document for an email thread.
func RenderThreadHTML(req ThreadRenderRequest) RenderedDocument {
	avatarBase := req.AvatarBaseURL
	if avatarBase == "" {
		avatarBase = defaultAvatarBaseURL
	}
	if !strings.HasSuffix(avatarBase, "/") {
		avatarBase += "/"
	}

	expandedEntries := make(map[int64]bool, len(req.ExpandedEntryIDs))
	for _, id := range req.ExpandedEntryIDs {
		expandedEntries[id] = true
	}
	expandedQuotes := make(map[int64]bool, len(req.ExpandedQuoteIDs))
	for _, id := range req.ExpandedQuoteIDs {
		expandedQuotes[id] = true
	}

	var doc RenderedDocument
	seenAvatars := make(map[string]bool)
	addAvatar := func(filename string) {
		if isSafeAvatarFilename(filename) && !seenAvatars[filename] {
			seenAvatars[filename] = true
			doc.ReferencedAvatars = append(doc.ReferencedAvatars, filename)
		}
	}

	var body strings.Builder
	var headStyles strings.Builder
	var allAttachments []AttachmentDTO

	if len(req.Entries) == 0 {
		body.WriteString(`<article class="paper"><p class="paper-loading">Loading message…</p></article>`)
	}

	for i, e := range req.Entries {
		isLatest := i == len(req.Entries)-1
		entryID := e.ID
		if entryID <= 0 {
			entryID = int64(i + 1)
		}
		scopeClass := fmt.Sprintf("hey-entry-%d", entryID)
		displayName := e.DisplaySenderName()
		sender := displayName
		if sender == "" {
			sender = e.SenderEmail
		}
		addAvatar(e.SenderAvatarPath)
		avatarHTML := renderAvatarSpan(displayName, e.SenderEmail, e.SenderAvatarColor, e.SenderAvatarPath, avatarBase, 24)
		dateStr := formatLedgerTimestamp(e.CreatedAt)

		var safeBody string
		switch {
		case strings.TrimSpace(e.BodyHTML) != "":
			san := SanitizeFragment(e.BodyHTML, SanitizeOptions{
				ScopeClass:        scopeClass,
				AllowRemoteImages: req.AllowRemoteImages,
				AvatarBaseURL:     avatarBase,
				EntryID:           entryID,
				CollapseQuotes:    true,
				QuoteExpanded:     expandedQuotes[entryID],
				WrapHScroll:       true,
			})
			safeBody = san.HTML
			headStyles.WriteString(san.ScopedCSS)
			doc.BlockedTrackers += san.BlockedTrackers
			if san.HasRemoteImages {
				doc.HasRemoteImages = true
			}
			allAttachments = append(allAttachments, ExtractAttachments(entryID, e.BodyHTML)...)
		case strings.TrimSpace(e.BodyText) != "":
			safeBody = plainTextToHTML(e.BodyText)
		default:
			safeBody = `<p class="paper-loading">Loading message…</p>`
		}

		if !isLatest {
			isOpen := expandedEntries[entryID]
			openAttr := ""
			chev := "▸"
			if isOpen {
				openAttr = " open"
				chev = "▾"
			}
			snippet := entrySnippet(e)
			fmt.Fprintf(&body,
				`<details class="ledger-msg"%s>`+
					`<summary><a class="ledger-toggle" href="hey-action://toggle-entry/%d">`+
					`%s<span class="who">%s</span><span class="when">%s</span><span class="snip">%s</span><span class="chev">%s</span>`+
					`</a></summary>`+
					`<div class="paper %s">%s</div>`+
					`</details>`,
				openAttr,
				entryID,
				avatarHTML,
				stdhtml.EscapeString(sender),
				stdhtml.EscapeString(dateStr),
				stdhtml.EscapeString(snippet),
				chev,
				scopeClass,
				safeBody,
			)
		} else {
			emailPart := ""
			if e.SenderEmail != "" && e.SenderEmail != sender {
				emailPart = fmt.Sprintf(`<span class="addr">&lt;%s&gt;</span>`, stdhtml.EscapeString(e.SenderEmail))
			}
			fmt.Fprintf(&body,
				`<div class="msg open">%s<span class="who">%s</span>%s<span class="when">%s</span><span class="chev">▾</span></div>`+
					`<article class="paper %s">%s</article>`,
				avatarHTML,
				stdhtml.EscapeString(sender),
				emailPart,
				stdhtml.EscapeString(dateStr),
				scopeClass,
				safeBody,
			)
		}
	}

	if len(req.Labels) > 0 || len(allAttachments) > 0 {
		body.WriteString(`<div class="meta">`)
		wroteItem := false
		for _, lbl := range req.Labels {
			if wroteItem {
				body.WriteString(`<span class="sep">·</span>`)
			}
			wroteItem = true
			fmt.Fprintf(&body,
				`<a class="meta-chip meta-label" href="hey-action://label/%d"><span class="ico-tag">#</span><span class="label">%s</span></a>`,
				lbl.ID,
				stdhtml.EscapeString(lbl.Name),
			)
		}
		for _, att := range allAttachments {
			if wroteItem {
				body.WriteString(`<span class="sep">·</span>`)
			}
			wroteItem = true
			sizePart := ""
			if att.HumanSize != "" {
				sizePart = fmt.Sprintf(`<span class="size">%s</span>`, stdhtml.EscapeString(att.HumanSize))
			}
			fmt.Fprintf(&body,
				`<a class="meta-chip meta-att" href="hey-action://attachment/%s"><span class="ico-clip">📎</span><span class="file">%s</span>%s<span class="dl">↓</span></a>`,
				stdhtml.EscapeString(att.ID),
				stdhtml.EscapeString(att.Filename),
				sizePart,
			)
		}
		body.WriteString(`</div>`)
	}

	theme := resolveThemeVars(req.Palette)
	var htmlDoc strings.Builder
	fmt.Fprintf(&htmlDoc, `<!DOCTYPE html><html lang="en" data-theme="%s"><head><meta charset="utf-8">`, theme.themeAttr)
	htmlDoc.WriteString(`<meta name="viewport" content="width=device-width, initial-scale=1">`)
	htmlDoc.WriteString(`<meta name="referrer" content="no-referrer">`)
	htmlDoc.WriteString(cspMetaTag(req.AllowRemoteImages))
	htmlDoc.WriteString(`<style>`)
	htmlDoc.WriteString(ledgerCSS(theme))
	htmlDoc.WriteString(neutralizeStyleText(headStyles.String()))
	htmlDoc.WriteString(`</style></head><body><main class="ledger-page">`)
	htmlDoc.WriteString(body.String())
	htmlDoc.WriteString(`</main></body></html>`)

	doc.HTML = htmlDoc.String()
	return doc
}

// RenderFeedHTML renders a pure-CSS expandable newsletter feed HTML document.
func RenderFeedHTML(req FeedRenderRequest) RenderedDocument {
	avatarBase := req.AvatarBaseURL
	if avatarBase == "" {
		avatarBase = defaultAvatarBaseURL
	}
	if !strings.HasSuffix(avatarBase, "/") {
		avatarBase += "/"
	}

	var doc RenderedDocument
	seenAvatars := make(map[string]bool)
	addAvatar := func(filename string) {
		if isSafeAvatarFilename(filename) && !seenAvatars[filename] {
			seenAvatars[filename] = true
			doc.ReferencedAvatars = append(doc.ReferencedAvatars, filename)
		}
	}

	var body strings.Builder
	var headStyles strings.Builder

	toggleLabel := "Show external images"
	if req.AllowRemoteImages {
		toggleLabel = "Hide external images"
	}
	fmt.Fprintf(&body,
		`<div class="feed-title-row"><div class="feed-rule"></div><h1 class="feed-title">The Feed</h1><div class="feed-rule"></div></div>`+
			`<div class="feed-subtitle-row"><span>Your newsfeed for newsletters.</span>`+
			`<span class="feed-pills"><a class="feed-pill-link" href="hey-action://toggle-images">%s</a></span></div>`,
		toggleLabel,
	)

	if len(req.Items) == 0 {
		body.WriteString(`<div class="feed-empty">No newsletters in The Feed yet.</div>`)
	}

	for i, item := range req.Items {
		p := item.Posting
		itemID := p.ID
		if itemID <= 0 {
			itemID = int64(i + 1)
		}
		displayName := p.DisplaySenderName()
		sender := displayName
		if sender == "" {
			sender = p.SenderEmail
		}
		addAvatar(p.SenderAvatarPath)
		avatarHTML := renderAvatarSpan(displayName, p.SenderEmail, p.SenderAvatarColor, p.SenderAvatarPath, avatarBase, 30)
		dateStr := formatLedgerTimestamp(p.ActiveAt)
		scopeClass := fmt.Sprintf("hey-feed-%d", itemID)

		var safeBody string
		switch {
		case strings.TrimSpace(item.BodyHTML) != "":
			san := SanitizeFragment(item.BodyHTML, SanitizeOptions{
				ScopeClass:        scopeClass,
				AllowRemoteImages: req.AllowRemoteImages,
				AvatarBaseURL:     avatarBase,
				EntryID:           itemID,
				WrapHScroll:       true,
			})
			safeBody = san.HTML
			headStyles.WriteString(san.ScopedCSS)
			doc.BlockedTrackers += san.BlockedTrackers
			if san.HasRemoteImages {
				doc.HasRemoteImages = true
			}
		case strings.TrimSpace(item.BodyText) != "":
			safeBody = plainTextToHTML(item.BodyText)
		case strings.TrimSpace(p.Summary) != "":
			safeBody = fmt.Sprintf(`<p>%s</p><p class="paper-loading">Loading full newsletter…</p>`, stdhtml.EscapeString(p.Summary))
		default:
			safeBody = `<p class="paper-loading">Loading newsletter…</p>`
		}

		emailPart := ""
		if p.SenderEmail != "" && p.SenderEmail != sender {
			emailPart = fmt.Sprintf(`<span class="feed-email">&lt;%s&gt;</span>`, stdhtml.EscapeString(p.SenderEmail))
		}
		toPart := ""
		if item.ToList != "" {
			toPart = fmt.Sprintf(`<div class="feed-to">to %s</div>`, stdhtml.EscapeString(item.ToList))
		}

		openURL := fmt.Sprintf("hey-action://open/%d", itemID)
		checkID := fmt.Sprintf("exp-%d", itemID)

		fmt.Fprintf(&body,
			`<article class="feed-card">`+
				`<h2 class="feed-subject"><a href="%s">%s</a></h2>`+
				`<div class="feed-meta">%s<div class="feed-meta-text"><div class="feed-from"><span class="feed-name">%s</span>%s</div>%s</div><span class="feed-date">%s</span></div>`+
				`<input type="checkbox" id="%s" class="exp-toggle">`+
				`<div class="feed-paper-wrap"><div class="paper %s">%s</div><div class="feed-fade"></div></div>`+
				`<div class="feed-footer"><label for="%s" class="see-more-btn"></label><a class="feed-open-link" href="%s">Open thread →</a></div>`+
				`</article>`,
			openURL,
			stdhtml.EscapeString(p.Subject),
			avatarHTML,
			stdhtml.EscapeString(sender),
			emailPart,
			toPart,
			stdhtml.EscapeString(dateStr),
			checkID,
			scopeClass,
			safeBody,
			checkID,
			openURL,
		)
	}

	if len(req.Items) < req.TotalCount {
		remaining := req.TotalCount - len(req.Items)
		fmt.Fprintf(&body,
			`<div class="feed-more-wrap"><a class="feed-more-btn" href="hey-action://feed-more">Load older newsletters (%d more)</a></div>`,
			remaining,
		)
	}

	theme := resolveThemeVars(req.Palette)
	var htmlDoc strings.Builder
	fmt.Fprintf(&htmlDoc, `<!DOCTYPE html><html lang="en" data-theme="%s"><head><meta charset="utf-8">`, theme.themeAttr)
	htmlDoc.WriteString(`<meta name="viewport" content="width=device-width, initial-scale=1">`)
	htmlDoc.WriteString(`<meta name="referrer" content="no-referrer">`)
	htmlDoc.WriteString(cspMetaTag(req.AllowRemoteImages))
	htmlDoc.WriteString(`<style>`)
	htmlDoc.WriteString(feedCSS(theme))
	htmlDoc.WriteString(neutralizeStyleText(headStyles.String()))
	htmlDoc.WriteString(`</style></head><body><main class="feed-page">`)
	htmlDoc.WriteString(body.String())
	htmlDoc.WriteString(`</main></body></html>`)

	doc.HTML = htmlDoc.String()
	return doc
}

func cspMetaTag(allowRemoteImages bool) string {
	imgSrc := "data: https://appassets.androidplatform.net"
	if allowRemoteImages {
		imgSrc = "https: http: data: https://appassets.androidplatform.net"
	}
	csp := fmt.Sprintf("default-src 'none'; img-src %s; style-src 'unsafe-inline'; font-src data:;", imgSrc)
	return fmt.Sprintf(`<meta http-equiv="Content-Security-Policy" content="%s">`, stdhtml.EscapeString(csp))
}

func renderAvatarSpan(name, email, dbColor, avatarPath, avatarBase string, sizePx int) string {
	key := email
	if key == "" {
		key = name
	}
	avColor := ResolveAvatarColor(dbColor, key)
	initials := InitialsFor(name, email)
	imgTag := ""
	if isSafeAvatarFilename(avatarPath) {
		imgTag = fmt.Sprintf(
			`<img class="av-img" width="%d" height="%d" src="%s%s" alt="">`,
			sizePx, sizePx,
			stdhtml.EscapeString(avatarBase),
			stdhtml.EscapeString(url.PathEscape(avatarPath)),
		)
	}
	return fmt.Sprintf(
		`<span class="av" style="background:%s"><span class="av-initials">%s</span>%s</span>`,
		stdhtml.EscapeString(avColor),
		stdhtml.EscapeString(initials),
		imgTag,
	)
}

func isSafeAvatarFilename(name string) bool {
	return name != "" && !strings.ContainsAny(name, `/\`) && name != "." && name != ".." &&
		!strings.HasPrefix(name, ".") && filepath.Base(name) == name
}

// InitialsFor computes 1-2 uppercase initials from a sender name or email.
func InitialsFor(name, email string) string {
	s := strings.TrimSpace(name)
	if s == "" {
		s = strings.TrimSpace(email)
		if at := strings.IndexByte(s, '@'); at > 0 {
			s = s[:at]
		}
	}
	parts := strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '.' || r == '_' || r == '-'
	})
	if len(parts) == 0 {
		return "?"
	}
	first := firstRuneUpper(parts[0])
	if len(parts) == 1 {
		return first
	}
	return first + firstRuneUpper(parts[len(parts)-1])
}

func firstRuneUpper(s string) string {
	for _, r := range s {
		return string(unicode.ToUpper(r))
	}
	return ""
}

var avatarPalette = []string{
	"#bb9af7", "#e0af68", "#9ece6a", "#7aa2f7", "#7dcfff", "#f7768e", "#ff9e64", "#73daca",
}

// ResolveAvatarColor returns dbColor if valid hex, otherwise a deterministic pastel
// color hashed from key.
func ResolveAvatarColor(dbColor, key string) string {
	c := strings.TrimSpace(dbColor)
	if len(c) == 7 && c[0] == '#' {
		valid := true
		for _, ch := range c[1:] {
			if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') && (ch < 'A' || ch > 'F') {
				valid = false
				break
			}
		}
		if valid {
			return c
		}
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(key))))
	return avatarPalette[int(h.Sum32())%len(avatarPalette)]
}

func entrySnippet(e store.EntryRecord) string {
	s := strings.TrimSpace(e.BodyText)
	if s == "" && e.BodyHTML != "" {
		s = ScreenerExcerpt(e.BodyHTML, 160)
	}
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > 140 {
		return string(runes[:140]) + "…"
	}
	return s
}

func formatLedgerTimestamp(iso string) string {
	iso = strings.TrimSpace(iso)
	if iso == "" {
		return ""
	}
	var t time.Time
	var err error
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		t, err = time.Parse(layout, iso)
		if err == nil {
			break
		}
	}
	if err != nil {
		return iso
	}
	local := t.Local()
	now := time.Now().Local()
	if local.Year() == now.Year() && local.YearDay() == now.YearDay() {
		return local.Format("15:04")
	}
	if local.Year() == now.Year() {
		return local.Format("Jan 2")
	}
	return local.Format("2006-01-02")
}

func plainTextToHTML(text string) string {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	paras := strings.Split(normalized, "\n\n")
	var b strings.Builder
	for _, p := range paras {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		escaped := stdhtml.EscapeString(p)
		escaped = strings.ReplaceAll(escaped, "\n", "<br>")
		b.WriteString("<p>")
		b.WriteString(escaped)
		b.WriteString("</p>")
	}
	if b.Len() == 0 {
		return "<div></div>"
	}
	return b.String()
}

type resolvedThemeVars struct {
	themeAttr       string
	colorScheme     string
	bg              string
	chrome          string
	surface         string
	fg              string
	bright          string
	muted           string
	faint           string
	hair            string
	accent          string
	onAccent        string
	paperBorder     string
	cardRadius      int
	paperRadius     int
	feedPaperBg     string
	feedPaperFg     string
	feedPaperMuted  string
	feedPaperLink   string
	feedPaperCodeBg string
	feedQuoteBorder string
	feedQuoteBg     string
	feedQuoteFg     string
}

func resolveThemeVars(p ThemeTokens) resolvedThemeVars {
	chrome := fallbackStr(p.Background, "#1a1b26")
	bg := fallbackStr(p.OuterBackground, "#0e0f14")
	surface := fallbackStr(p.Surface, "#24283b")
	fg := fallbackStr(p.Foreground, "#c0caf5")
	bright := fallbackStr(p.BrightForeground, fg)
	accent := fallbackStr(p.Accent, "#7aa2f7")
	onAccent := fallbackStr(p.AccentForeground, "#0e0f14")

	r := p.Radius
	if r < 0 {
		r = 0
	} else if r > 6 {
		r = 6
	}
	pr := r
	if pr > 5 {
		pr = 5
	}

	if p.IsLight {
		return resolvedThemeVars{
			themeAttr:       "light",
			colorScheme:     "light",
			bg:              fallbackStr(p.OuterBackground, "#e6e9ef"),
			chrome:          fallbackStr(p.Background, "#eff1f5"),
			surface:         fallbackStr(p.Surface, "#e2e5ec"),
			fg:              fallbackStr(p.Foreground, "#4c4f69"),
			bright:          fallbackStr(p.BrightForeground, "#18181b"),
			muted:           fallbackStr(p.Muted, "rgba(76, 79, 105, 0.72)"),
			faint:           "rgba(76, 79, 105, 0.50)",
			hair:            "rgba(0, 0, 0, 0.10)",
			accent:          accent,
			onAccent:        onAccent,
			paperBorder:     "1px solid rgba(0, 0, 0, 0.09)",
			cardRadius:      r,
			paperRadius:     pr,
			feedPaperBg:     "#ffffff",
			feedPaperFg:     "#18181b",
			feedPaperMuted:  "#52525b",
			feedPaperLink:   "#2563eb",
			feedPaperCodeBg: "#f4f4f5",
			feedQuoteBorder: "#d4d4d8",
			feedQuoteBg:     "#f4f4f5",
			feedQuoteFg:     "#71717a",
		}
	}

	return resolvedThemeVars{
		themeAttr:       "dark",
		colorScheme:     "dark",
		bg:              bg,
		chrome:          chrome,
		surface:         surface,
		fg:              fg,
		bright:          bright,
		muted:           fallbackStr(p.Muted, "rgba(192, 202, 245, 0.65)"),
		faint:           "rgba(192, 202, 245, 0.42)",
		hair:            "rgba(192, 202, 245, 0.11)",
		accent:          accent,
		onAccent:        onAccent,
		paperBorder:     "none",
		cardRadius:      r,
		paperRadius:     pr,
		feedPaperBg:     chrome,
		feedPaperFg:     fg,
		feedPaperMuted:  fallbackStr(p.Muted, "rgba(192, 202, 245, 0.72)"),
		feedPaperLink:   fallbackStr(p.Link, accent),
		feedPaperCodeBg: surface,
		feedQuoteBorder: "rgba(192, 202, 245, 0.22)",
		feedQuoteBg:     "rgba(192, 202, 245, 0.08)",
		feedQuoteFg:     "rgba(192, 202, 245, 0.70)",
	}
}

func fallbackStr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func ledgerCSS(t resolvedThemeVars) string {
	return fmt.Sprintf(`:root {
  color-scheme: %s;
  --bg: %s;
  --chrome: %s;
  --surface: %s;
  --fg: %s;
  --bright: %s;
  --muted: %s;
  --faint: %s;
  --hair: %s;
  --accent: %s;
  --on-accent: %s;
  --paper-border: %s;
  --card-r: %dpx;
  --paper-r: %dpx;
  --sans: "Inter", "Noto Sans", system-ui, -apple-system, sans-serif;
  --mono: "JetBrains Mono", ui-monospace, monospace;
}
*, *::before, *::after { box-sizing: border-box; }
html, body { margin: 0; padding: 0; background: var(--bg); color: var(--fg); font-family: var(--sans); font-size: 14px; line-height: 1.5; -webkit-font-smoothing: antialiased; }
img[data-blocked-src] { display: none !important; }
main.ledger-page { width: 100%%; min-height: 100vh; background: var(--bg); }
details.ledger-msg { border-bottom: 1px solid var(--hair); background: var(--chrome); }
details.ledger-msg > summary { list-style: none; }
details.ledger-msg > summary::-webkit-details-marker { display: none; }
a.ledger-toggle { height: 40px; display: flex; align-items: center; gap: 8px; padding: 0 10px 0 12px; text-decoration: none; color: var(--fg); width: 100%%; white-space: nowrap; }
details.ledger-msg[open] > summary a.ledger-toggle { background: var(--surface); }
.msg.open { height: 40px; display: flex; align-items: center; gap: 8px; padding: 0 10px 0 12px; background: var(--surface); position: relative; white-space: nowrap; }
.msg.open::before { content: ""; position: absolute; left: 0; top: 0; bottom: 0; width: 3px; background: var(--accent); }
.av { position: relative; overflow: hidden; width: 24px; height: 24px; flex: none; border-radius: 50%%; display: inline-flex; align-items: center; justify-content: center; font-size: 9.5px; font-weight: 800; color: #000000; user-select: none; }
.av-initials { line-height: 1; }
.av-img { position: absolute; inset: 0; width: 100%%; height: 100%%; object-fit: cover; border-radius: 50%%; display: block; }
.who { flex: none; font-size: 12.5px; font-weight: 600; color: var(--fg); }
.msg.open .who { font-weight: 700; color: var(--bright); }
.addr { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; font-family: var(--mono); font-size: 10.5px; color: var(--muted); }
.when { flex: none; font-family: var(--mono); font-variant-numeric: tabular-nums; font-size: 11px; color: var(--faint); }
.msg.open .when { font-size: 11.5px; font-weight: 700; color: var(--bright); }
.snip { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; font-size: 12px; color: var(--faint); }
.chev { flex: none; font-size: 12px; color: var(--faint); }
.msg.open .chev { color: var(--accent); }
.paper { background: #ffffff; color: #18181b; border-top: var(--paper-border); border-bottom: var(--paper-border); padding: 20px 16px; font-size: 15px; line-height: 1.56; word-wrap: break-word; overflow-wrap: anywhere; }
.paper p { margin: 0 0 13px; }
.paper a { color: #2563eb; text-decoration: underline; text-underline-offset: 2px; }
.paper img { max-width: 100%%; height: auto; }
.paper pre { padding: 10px 12px; border-radius: 4px; background: #f4f4f5; font-family: var(--mono); font-size: 12.5px; margin: 0 0 13px; }
.paper blockquote { margin: 12px 0; padding-left: 14px; border-left: 3px solid #d4d4d8; color: #52525b; }
.hscroll-wrap { overflow-x: auto; max-width: 100%%; -webkit-overflow-scrolling: touch; }
.paper-loading { color: #52525b; font-style: italic; }
.paper details.hey-quote { margin-top: 10px; }
.paper details.hey-quote > summary { list-style: none; display: inline-flex; align-items: center; }
.paper details.hey-quote > summary::-webkit-details-marker { display: none; }
.paper a.quote-toggle { display: inline-flex; align-items: center; justify-content: center; gap: 3px; width: 36px; height: 18px; background: #f4f4f5; border: 1px solid #e4e4e7; border-radius: 2px; text-decoration: none; }
.paper a.quote-toggle i { width: 4px; height: 4px; border-radius: 50%%; background: #71717a; display: block; }
.paper details.hey-quote[open] > summary { margin-bottom: 10px; }
.meta { min-height: 32px; background: var(--chrome); border-top: 1px solid var(--hair); display: flex; align-items: center; flex-wrap: wrap; gap: 6px; padding: 6px 12px; font-size: 12px; color: var(--muted); }
.meta-chip { display: inline-flex; align-items: center; gap: 5px; text-decoration: none; color: inherit; min-width: 0; }
.meta .label { font-weight: 600; color: var(--fg); }
.meta .sep { color: var(--faint); margin: 0 2px; }
.meta .file { font-family: var(--mono); font-size: 11.5px; color: var(--fg); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.meta .size { font-family: var(--mono); font-variant-numeric: tabular-nums; font-size: 10.5px; color: var(--faint); }
.meta .dl { margin-left: 2px; color: var(--muted); }
`,
		t.colorScheme, t.bg, t.chrome, t.surface, t.fg, t.bright, t.muted, t.faint, t.hair,
		t.accent, t.onAccent, t.paperBorder, t.cardRadius, t.paperRadius,
	)
}

func feedCSS(t resolvedThemeVars) string {
	return fmt.Sprintf(`:root {
  color-scheme: %s;
  --bg: %s;
  --chrome: %s;
  --surface: %s;
  --fg: %s;
  --muted: %s;
  --border: %s;
  --accent: %s;
  --card-r: %dpx;
  --paper-r: %dpx;
  --paper-bg: %s;
  --paper-fg: %s;
  --paper-muted: %s;
  --paper-link: %s;
  --paper-code-bg: %s;
  --paper-quote-border: %s;
  --paper-border: %s;
}
* { box-sizing: border-box; }
html, body { margin: 0; padding: 0; background: var(--bg); color: var(--fg); font-family: "Inter", "Noto Sans", system-ui, sans-serif; font-size: 14px; line-height: 1.5; }
img[data-blocked-src] { display: none !important; }
main.feed-page { max-width: 840px; margin: 0 auto; padding: 14px 12px 48px; }
.feed-title-row { display: flex; align-items: center; gap: 12px; margin-bottom: 6px; }
.feed-rule { flex: 1; height: 1px; background: var(--border); }
h1.feed-title { margin: 0; font-size: 20px; font-weight: 700; color: var(--fg); }
.feed-subtitle-row { display: flex; align-items: center; justify-content: center; gap: 10px; margin-bottom: 16px; font-size: 12.5px; color: var(--muted); flex-wrap: wrap; }
.feed-pill-link { display: inline-flex; align-items: center; padding: 3px 10px; border-radius: var(--card-r); border: 1px solid var(--border); color: var(--fg); text-decoration: none; font-size: 12px; font-weight: 500; background: var(--surface); }
article.feed-card { background: var(--chrome); border: 1px solid var(--border); border-radius: var(--card-r); padding: 16px; margin-bottom: 14px; }
h2.feed-subject { margin: 0 0 10px 0; font-size: 18px; font-weight: 700; line-height: 1.25; }
h2.feed-subject a { color: var(--fg); text-decoration: none; }
.feed-meta { display: flex; align-items: center; gap: 10px; margin-bottom: 12px; }
.feed-meta-text { flex: 1; min-width: 0; }
.feed-from { display: flex; align-items: baseline; gap: 6px; flex-wrap: wrap; }
.feed-name { font-size: 13.5px; font-weight: 600; color: var(--fg); }
.feed-email, .feed-to, .feed-date { font-size: 12px; color: var(--muted); }
.av { position: relative; overflow: hidden; width: 30px; height: 30px; flex: none; border-radius: 50%%; display: inline-flex; align-items: center; justify-content: center; font-size: 11px; font-weight: 800; color: #000000; }
.av-img { position: absolute; inset: 0; width: 100%%; height: 100%%; object-fit: cover; border-radius: 50%%; display: block; }
.exp-toggle { display: none; }
.feed-paper-wrap { position: relative; max-height: 420px; overflow: hidden; border-radius: var(--paper-r); }
.paper { background: var(--paper-bg); color: var(--paper-fg); border-radius: var(--paper-r); padding: 16px; font-size: 15px; line-height: 1.56; border: var(--paper-border); word-wrap: break-word; overflow-wrap: anywhere; }
.paper a { color: var(--paper-link); }
.paper img { max-width: 100%%; height: auto; }
.hscroll-wrap { overflow-x: auto; max-width: 100%%; -webkit-overflow-scrolling: touch; }
.feed-fade { position: absolute; left: 0; right: 0; bottom: 0; height: 64px; background: linear-gradient(transparent, var(--paper-bg)); pointer-events: none; }
.exp-toggle:checked + .feed-paper-wrap { max-height: none; overflow: visible; }
.exp-toggle:checked + .feed-paper-wrap .feed-fade { display: none; }
.feed-footer { display: flex; align-items: center; justify-content: space-between; margin-top: 10px; gap: 10px; }
.see-more-btn { display: inline-flex; align-items: center; padding: 4px 10px; border-radius: var(--card-r); border: 1px solid var(--border); color: var(--fg); font-size: 12px; font-weight: 500; cursor: pointer; }
.see-more-btn::after { content: "See more…"; }
.exp-toggle:checked ~ .feed-footer .see-more-btn::after { content: "Show less"; }
.feed-open-link { font-size: 12.5px; color: var(--muted); text-decoration: none; }
.feed-empty { text-align: center; padding: 48px 16px; color: var(--muted); }
.feed-more-wrap { text-align: center; margin-top: 10px; }
.feed-more-btn { display: inline-flex; align-items: center; padding: 8px 16px; border-radius: var(--card-r); border: 1px solid var(--border); background: var(--surface); color: var(--fg); text-decoration: none; font-size: 13px; font-weight: 500; }
`,
		t.colorScheme, t.bg, t.chrome, t.surface, t.fg, t.muted, t.hair, t.accent,
		t.cardRadius, t.paperRadius, t.feedPaperBg, t.feedPaperFg, t.feedPaperMuted,
		t.feedPaperLink, t.feedPaperCodeBg, t.feedQuoteBorder, t.paperBorder,
	)
}
