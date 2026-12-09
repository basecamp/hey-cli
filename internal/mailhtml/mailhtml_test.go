package mailhtml

import (
	"strings"
	"testing"

	"github.com/basecamp/hey-cli/internal/store"
)

func TestSanitizeFragmentXSSAndDangerousConstructs(t *testing.T) {
	raw := `<!DOCTYPE html><html><head><title>Bad</title><meta http-equiv="refresh" content="0;url=https://evil.test"><style>body { color: red; background: url(https://tracker.test/css.png); } @import url("https://evil.test/a.css");</style></head><body>` +
		`<div class="trix-content"><p onclick="alert(1)" style="color: blue; width: expression(alert(1)); -moz-binding: url(https://evil.test/x.xml); background-image: url(https://tracker.test/bg.png)">Hello</p>` +
		`<script>alert(1)</script><iframe src="https://evil.test"></iframe><form action="https://evil.test"><input type="text"><button formaction="javascript:alert(1)">Go</button></form>` +
		`<a href="javascript:alert(1)">js</a><a href="java&#x09;script:alert(1)">obf</a><a href="data:text/html,<script>alert(1)</script>">datahtml</a><a href="https://example.com/ok">ok</a>` +
		`<img src="data:image/png;base64,iVBORw0KGgo=" alt="ok"><img src="data:image/svg+xml;base64,PHN2Zz4=" alt="badsvg">` +
		`<svg><script>alert(1)</script><foreignObject><div>bad</div></foreignObject><use href="https://evil.test/sprite.svg#x"></use><use xlink:href="#safe-icon"></use></svg>` +
		`</div></body></html>`

	res := SanitizeFragment(raw, SanitizeOptions{
		ScopeClass: "hey-entry-42",
	})

	for _, forbidden := range []string{
		"<script", "<iframe", "<form", "<input", "<button", "<title", "<meta",
		"onclick", "expression(", "-moz-binding", "javascript:", "data:text/html",
		"data:image/svg+xml", "<foreignObject", "<foreignobject",
		"https://evil.test", "https://tracker.test", "@import",
	} {
		if strings.Contains(strings.ToLower(res.HTML), strings.ToLower(forbidden)) {
			t.Errorf("sanitized HTML still contains %q:\n%s", forbidden, res.HTML)
		}
		if strings.Contains(strings.ToLower(res.ScopedCSS), strings.ToLower(forbidden)) {
			t.Errorf("scoped CSS still contains %q:\n%s", forbidden, res.ScopedCSS)
		}
	}

	if !strings.Contains(res.HTML, `href="https://example.com/ok"`) {
		t.Errorf("safe link was stripped: %s", res.HTML)
	}
	if !strings.Contains(res.HTML, `src="data:image/png;base64,iVBORw0KGgo="`) {
		t.Errorf("safe raster data image was stripped: %s", res.HTML)
	}
	if !strings.Contains(res.HTML, `#safe-icon`) {
		t.Errorf("safe local SVG <use> fragment was stripped: %s", res.HTML)
	}
	if !strings.Contains(res.ScopedCSS, `@scope (.hey-entry-42)`) || !strings.Contains(res.ScopedCSS, `:scope`) {
		t.Errorf("expected scoped CSS under @scope (.hey-entry-42) with :scope, got:\n%s", res.ScopedCSS)
	}
}

func TestSanitizeFragmentTrixAndShadowUnwrap(t *testing.T) {
	raw := `<figure data-trix-attachment='{"contentType":"text/html","content":"<shadow-content><template><p>Inner newsletter</p><script>evil()</script></template></shadow-content>"}'></figure>` +
		`<action-text-attachment content-type="image/png" url="https://cdn.example.com/photo.png" width="400" height="300" caption="Photo"></action-text-attachment>`

	blocked := SanitizeFragment(raw, SanitizeOptions{AllowRemoteImages: false})
	if !strings.Contains(blocked.HTML, "Inner newsletter") {
		t.Fatalf("missing unwrapped trix HTML: %s", blocked.HTML)
	}
	if strings.Contains(blocked.HTML, "<script") || strings.Contains(blocked.HTML, "<shadow-content") || strings.Contains(blocked.HTML, "<template") {
		t.Fatalf("unexpected wrapper or script left behind: %s", blocked.HTML)
	}
	if blocked.BlockedTrackers != 1 || !blocked.HasRemoteImages {
		t.Fatalf("blocked stats = (%d, %v), want (1, true)", blocked.BlockedTrackers, blocked.HasRemoteImages)
	}
	if strings.Contains(blocked.HTML, ` src=`) || !strings.Contains(blocked.HTML, `data-blocked-src="https://cdn.example.com/photo.png"`) {
		t.Fatalf("expected blocked img to rewrite src -> data-blocked-src: %s", blocked.HTML)
	}

	allowed := SanitizeFragment(raw, SanitizeOptions{AllowRemoteImages: true})
	if allowed.BlockedTrackers != 0 || !allowed.HasRemoteImages {
		t.Fatalf("allowed stats = (%d, %v), want (0, true)", allowed.BlockedTrackers, allowed.HasRemoteImages)
	}
	if !strings.Contains(allowed.HTML, `src="https://cdn.example.com/photo.png"`) {
		t.Fatalf("expected allowed img src preserved: %s", allowed.HTML)
	}
}

func TestRenderThreadHTMLLedgerQuotesHScrollAndMeta(t *testing.T) {
	entries := []store.EntryRecord{
		{
			ID:               101,
			TopicID:          500,
			SenderName:       "Ada Lovelace",
			SenderEmail:      "ada@example.com",
			SenderAvatarPath: "ada.png",
			BodyHTML:         `<p>Earlier message body.</p>`,
			BodyText:         "Earlier message body.",
			CreatedAt:        "2026-12-01T10:00:00Z",
		},
		{
			ID:          102,
			TopicID:     500,
			SenderName:  "Alan Turing",
			SenderEmail: "alan@example.com",
			BodyHTML:    `<p>Second message.</p>`,
			BodyText:    "Second message.",
			CreatedAt:   "2026-12-02T10:00:00Z",
		},
		{
			ID:          103,
			TopicID:     500,
			SenderName:  "Grace Hopper",
			SenderEmail: "grace@example.com",
			BodyHTML: `<p>Latest reply with table and quote.</p>` +
				`<table><tr><td>Col1</td></tr></table><pre>code</pre>` +
				`<img src="https://track.example.com/pixel.gif" srcset="https://track.example.com/2x.gif 2x">` +
				`<figure data-trix-attachment='{"url":"/rails/active_storage/blobs/att1.pdf","filename":"attestation.pdf","contentType":"application/pdf","filesize":188416}'></figure>` +
				`<div class="gmail_quote"><p>Old quoted text</p></div>`,
			CreatedAt: "2026-12-06T11:24:00Z",
		},
	}

	doc := RenderThreadHTML(ThreadRenderRequest{
		TopicID:           500,
		Subject:           "Security documentation",
		Entries:           entries,
		Labels:            []LabelDTO{{ID: 77, Name: "Security"}},
		Palette:           ThemeTokens{IsLight: false, Background: "#1a1b26", Surface: "#24283b", Foreground: "#c0caf5", Accent: "#7aa2f7"},
		AllowRemoteImages: false,
		ExpandedEntryIDs:  []int64{101},
		ExpandedQuoteIDs:  []int64{103},
	})

	if doc.BlockedTrackers != 1 || !doc.HasRemoteImages {
		t.Fatalf("tracker stats = (%d, %v), want (1, true)", doc.BlockedTrackers, doc.HasRemoteImages)
	}
	if len(doc.ReferencedAvatars) != 1 || doc.ReferencedAvatars[0] != "ada.png" {
		t.Fatalf("ReferencedAvatars = %v, want [ada.png]", doc.ReferencedAvatars)
	}
	for _, want := range []string{
		`<meta name="referrer" content="no-referrer">`,
		`img-src data: https://appassets.androidplatform.net;`,
		`<details class="ledger-msg" open>`,
		`<details class="ledger-msg">`,
		`hey-action://toggle-entry/101`,
		`hey-action://toggle-entry/102`,
		`<div class="msg open">`,
		`<article class="paper hey-entry-103">`,
		`<div class="hscroll-wrap"><table>`,
		`<div class="hscroll-wrap"><pre>`,
		`<details class="hey-quote" open`,
		`hey-action://toggle-quote/103`,
		`data-blocked-src="https://track.example.com/pixel.gif"`,
		`data-blocked-srcset="https://track.example.com/2x.gif 2x"`,
		`hey-action://label/77`,
		`hey-action://attachment/103:1`,
		`attestation.pdf`,
		`184.0 KB`,
		`https://appassets.androidplatform.net/avatars/ada.png`,
	} {
		if !strings.Contains(doc.HTML, want) {
			t.Errorf("thread HTML missing %q", want)
		}
	}

	// Verify AllowRemoteImages=true updates CSP and keeps src.
	allowedDoc := RenderThreadHTML(ThreadRenderRequest{
		TopicID:           500,
		Subject:           "Security documentation",
		Entries:           entries[2:],
		AllowRemoteImages: true,
	})
	if !strings.Contains(allowedDoc.HTML, `img-src https: http: data: https://appassets.androidplatform.net;`) {
		t.Errorf("allowed CSP missing: %s", allowedDoc.HTML)
	}
	if !strings.Contains(allowedDoc.HTML, `src="https://track.example.com/pixel.gif"`) {
		t.Errorf("allowed remote image missing src")
	}
}

func TestRenderFeedHTMLPureCSSExpandAndActions(t *testing.T) {
	doc := RenderFeedHTML(FeedRenderRequest{
		TotalCount: 5,
		Items: []FeedItemDTO{
			{
				Posting: store.PostingRecord{
					ID:          901,
					Subject:     "Weekly Digest",
					SenderName:  "Dense Discovery",
					SenderEmail: "digest@example.com",
					ActiveAt:    "2026-12-05T09:00:00Z",
				},
				BodyHTML: `<p>Issue #300</p><img src="https://cdn.example.com/hero.jpg">`,
				ToList:   "ada@example.com",
			},
		},
	})

	for _, want := range []string{
		`hey-action://toggle-images`,
		`hey-action://open/901`,
		`hey-action://feed-more`,
		`Load older newsletters (4 more)`,
		`<input type="checkbox" id="exp-901" class="exp-toggle">`,
		`<label for="exp-901" class="see-more-btn"></label>`,
		`data-blocked-src="https://cdn.example.com/hero.jpg"`,
	} {
		if !strings.Contains(doc.HTML, want) {
			t.Errorf("feed HTML missing %q", want)
		}
	}
	if strings.Contains(strings.ToLower(doc.HTML), "<script") {
		t.Fatal("feed HTML must contain zero JavaScript")
	}
}

func TestScreenerExcerpt(t *testing.T) {
	raw := "Hello\u200B\u200C\u00AD\u034F\uFEFF **World**!\n" +
		"![logo](https://cdn.example.com/logo.png)\n" +
		"Check [our site](https://track.example.com/click?id=1) and https://news.example.org/issue.\n" +
		"> Quoted previous line\n\n\n" +
		"Final   paragraph here."

	got := ScreenerExcerpt(raw, 200)
	for _, want := range []string{
		"Hello World!",
		"our site (↗ track.example.com)",
		"↗ news.example.org.",
		"Final paragraph here.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("ScreenerExcerpt = %q, missing %q", got, want)
		}
	}
	if strings.Contains(got, "Quoted previous line") || strings.Contains(got, "logo.png") || strings.Contains(got, "\u200B") {
		t.Errorf("ScreenerExcerpt failed to strip padding/image/quote: %q", got)
	}

	truncated := ScreenerExcerpt("One two three four five six seven", 15)
	if !strings.HasSuffix(truncated, "…") || len([]rune(truncated)) > 16 {
		t.Errorf("truncated = %q", truncated)
	}
}

func TestExtractAttachmentsDeduplicationAndCategories(t *testing.T) {
	html := `<figure data-trix-attachment='{"sgid":"s1","url":"/rails/active_storage/blobs/a.pdf","filename":"report.pdf","contentType":"application/pdf","filesize":2048}'></figure>` +
		`<action-text-attachment sgid="s1" url="/rails/active_storage/blobs/a.pdf" filename="report.pdf" content-type="application/pdf" filesize="2048"></action-text-attachment>` +
		`<action-text-attachment sgid="s2" url="/rails/active_storage/blobs/b.zip" filename="bundle.zip" content-type="application/zip" filesize="512"></action-text-attachment>` +
		`<action-text-attachment sgid="s3" url="/rails/active_storage/blobs/c.png" filename="shot.png" content-type="image/png" filesize="1024"></action-text-attachment>` +
		`<action-text-attachment sgid="s4" url="/rails/active_storage/blobs/d.docx" filename="spec.docx" content-type="application/vnd.openxmlformats-officedocument.wordprocessingml.document" filesize="3072"></action-text-attachment>`

	atts := ExtractAttachments(88, html)
	if len(atts) != 4 {
		t.Fatalf("len(atts) = %d, want 4 (deduped): %+v", len(atts), atts)
	}
	if atts[0].ID != "88:1" || atts[0].Category != "pdf" || atts[0].HumanSize != "2.0 KB" {
		t.Errorf("att[0] = %+v", atts[0])
	}
	if atts[1].ID != "88:2" || atts[1].Category != "archive" || atts[1].HumanSize != "512 B" {
		t.Errorf("att[1] = %+v", atts[1])
	}
	if atts[2].ID != "88:3" || atts[2].Category != "image" {
		t.Errorf("att[2] = %+v", atts[2])
	}
	if atts[3].ID != "88:4" || atts[3].Category != "doc" {
		t.Errorf("att[3] = %+v", atts[3])
	}
}

func TestSanitizeChallengerSecurityVectors(t *testing.T) {
	// 1. Foreign-content <svg><style> and <math><style> entity-decoded </STYLE> breakout.
	foreignHTML := `<svg><style>&lt;/STYLE&gt;&lt;script&gt;alert(1)&lt;/script&gt;</style></svg>` +
		`<math><style>&lt;/sty&lt;/stylele&gt; p { color: red; }</style></math>`
	doc := RenderThreadHTML(ThreadRenderRequest{
		TopicID: 1,
		Entries: []store.EntryRecord{{ID: 55, BodyHTML: foreignHTML}},
	})
	lowerDoc := strings.ToLower(doc.HTML)
	if strings.Count(lowerDoc, "</style>") != 1 {
		t.Fatalf("expected exactly one </style> closing head stylesheet, got %d in %s", strings.Count(lowerDoc, "</style>"), doc.HTML)
	}
	if strings.Contains(lowerDoc, "<script") {
		t.Fatalf("foreign <style> entity breakout injected <script: %s", doc.HTML)
	}

	// 2. CSS hex-escape bypasses in both <style> and inline style="...".
	hexInput := `<style>` +
		`\000040import "https://evil.example/a.css";` +
		`.a { background: \75 rl(https://evil.example/px.png); width: expr\65 ssion(alert(1)); be\68 avior: \75 rl(x.htc); -moz-bindin\67 : \75 rl(x.xml); }` +
		`</style>` +
		`<div style="background-image: \75 rl(https://evil.example/inline.png); width: expr\65 ssion(alert(1)); -moz-bindin\67 : x; be\68 avior: y; color: green">ok</div>`
	res := SanitizeFragment(hexInput, SanitizeOptions{ScopeClass: "hey-entry-9"})
	lowerCSS := strings.ToLower(res.ScopedCSS)
	for _, banned := range []string{"@import", "evil.example", "expression(", "behavior:", "-moz-binding"} {
		if strings.Contains(lowerCSS, banned) {
			t.Errorf("ScopedCSS retained hex-escaped %q: %s", banned, res.ScopedCSS)
		}
	}
	lowerFrag := strings.ToLower(res.HTML)
	for _, banned := range []string{"evil.example", "expression(", "behavior:", "-moz-binding"} {
		if strings.Contains(lowerFrag, banned) {
			t.Errorf("inline style retained hex-escaped %q: %s", banned, res.HTML)
		}
	}
	if !strings.Contains(lowerFrag, "color: green") {
		t.Errorf("valid color declaration was stripped: %s", res.HTML)
	}

	// 3. Unbalanced '}' @scope breakout.
	braceInput := `<style>p { color: red; } } * { display: none; } div { color: blue;</style>`
	braceRes := SanitizeFragment(braceInput, SanitizeOptions{ScopeClass: "hey-entry-10"})
	// Exactly one outer @scope { ... } pair plus balanced inner rules.
	if strings.Count(braceRes.ScopedCSS, "{") != strings.Count(braceRes.ScopedCSS, "}") {
		t.Fatalf("unbalanced braces in ScopedCSS: %s", braceRes.ScopedCSS)
	}
	// Ensure @scope wasn't closed before "* { display: none; }".
	idxStar := strings.Index(braceRes.ScopedCSS, "* { display: none; }")
	lastBrace := strings.LastIndex(braceRes.ScopedCSS, "}")
	if idxStar < 0 || lastBrace < idxStar {
		t.Fatalf("@scope escaped early: %s", braceRes.ScopedCSS)
	}

	// 4 & 5 & 6. <picture><source srcset=...>, background=..., ping=..., SVG <set>/<animate*>.
	trackerHTML := `<picture><source srcset="https://tracker.example/pic-1x.png 1x, https://tracker.example/pic-2x.png 2x"><img src="https://tracker.example/fallback.png"></picture>` +
		`<table background="https://tracker.example/table-bg.png"><tr><td background="https://tracker.example/td-bg.png">cell</td></tr></table>` +
		`<a href="https://safe.example/path" ping="https://tracker.example/ping">go</a>` +
		`<svg><set attributeName="href" to="javascript:alert(1)"/><animate attributeName="xlink:href" values="https://tracker.example/a"/><animateMotion to="1,1"/><animateTransform type="rotate"/></svg>`
	tRes := SanitizeFragment(trackerHTML, SanitizeOptions{AllowRemoteImages: false})
	if tRes.BlockedTrackers != 4 || !tRes.HasRemoteImages {
		t.Fatalf("BlockedTrackers=%d HasRemoteImages=%v, want 4, true; html=%s", tRes.BlockedTrackers, tRes.HasRemoteImages, tRes.HTML)
	}
	for _, want := range []string{
		`data-blocked-srcset="https://tracker.example/pic-1x.png 1x, https://tracker.example/pic-2x.png 2x"`,
		`data-blocked-src="https://tracker.example/fallback.png"`,
		`data-blocked-background="https://tracker.example/table-bg.png"`,
		`data-blocked-background="https://tracker.example/td-bg.png"`,
	} {
		if !strings.Contains(tRes.HTML, want) {
			t.Errorf("missing %q in %s", want, tRes.HTML)
		}
	}
	for _, forbidden := range []string{` srcset=`, ` background=`, ` ping=`, `<set`, `<animate`} {
		if strings.Contains(strings.ToLower(tRes.HTML), forbidden) {
			t.Errorf("forbidden tracker/SVG vector %q remained in %s", forbidden, tRes.HTML)
		}
	}
}

func TestRenderPrefersAlternativeSenderName(t *testing.T) {
	threadDoc := RenderThreadHTML(ThreadRenderRequest{
		TopicID: 2215319826,
		Subject: "Show a placeholder for SECRET_KEY_BASE",
		Entries: []store.EntryRecord{
			{
				ID:                    1,
				SenderName:            "GitHub",
				AlternativeSenderName: "Rosa Gutierrez",
				SenderEmail:           "notifications@example.org",
				BodyText:              "Opened PR",
				CreatedAt:             "2026-12-09T09:01:00Z",
			},
			{
				ID:                    2,
				SenderName:            "GitHub",
				AlternativeSenderName: "Copilot",
				SenderEmail:           "notifications@example.org",
				BodyText:              "Reviewed PR",
				CreatedAt:             "2026-12-09T09:04:00Z",
			},
		},
	})
	if !strings.Contains(threadDoc.HTML, `<span class="who">Rosa Gutierrez</span>`) {
		t.Errorf("expected earlier entry to render Rosa Gutierrez:\n%s", threadDoc.HTML)
	}
	if !strings.Contains(threadDoc.HTML, `<span class="who">Copilot</span>`) {
		t.Errorf("expected latest entry to render Copilot:\n%s", threadDoc.HTML)
	}

	feedDoc := RenderFeedHTML(FeedRenderRequest{
		Items: []FeedItemDTO{{
			Posting: store.PostingRecord{
				ID:                    10,
				Subject:               "Weekly Digest",
				SenderName:            "newsletter.example.com",
				AlternativeSenderName: "Example Weekly",
				SenderEmail:           "news@newsletter.example.com",
				ActiveAt:              "2026-12-09T09:00:00Z",
			},
			BodyText: "Hello",
		}},
	})
	if !strings.Contains(feedDoc.HTML, `<span class="feed-name">Example Weekly</span>`) {
		t.Errorf("expected feed item to render Example Weekly:\n%s", feedDoc.HTML)
	}

	emailOnlyDoc := RenderThreadHTML(ThreadRenderRequest{
		TopicID: 2215319827,
		Subject: "No display name",
		Entries: []store.EntryRecord{{
			ID:          3,
			SenderEmail: "alex@example.com",
			BodyText:    "Hi",
			CreatedAt:   "2026-12-09T09:05:00Z",
		}},
	})
	if !strings.Contains(emailOnlyDoc.HTML, `>A</span>`) {
		t.Errorf("expected email-only avatar initials to be A:\n%s", emailOnlyDoc.HTML)
	}
}
