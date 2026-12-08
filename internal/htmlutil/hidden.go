package htmlutil

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/net/html"
)

var (
	reCSSRule       = regexp.MustCompile(`([^{}]+)\{([^{}]*)\}`)
	reCSSComment    = regexp.MustCompile(`/\*[\s\S]*?\*/`)
	reCSSClassIdent = regexp.MustCompile(`^\.([a-zA-Z0-9_-]+)$`)
	reRGBFunc       = regexp.MustCompile(`rgba?\(\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)(?:\s*,\s*([0-9.]+))?\s*\)`)
)

// stripTagSmuggling removes Unicode Tag characters (U+E0000..U+E007F) and
// supplementary variation selectors (U+E0100..U+E01EF) without touching ANSI
// escape sequences so downstream terminal.Sanitize can strip full CSI sequences.
func stripTagSmuggling(s string) string {
	hasTag := false
	for _, r := range s {
		if (r >= 0xE0000 && r <= 0xE007F) || (r >= 0xE0100 && r <= 0xE01EF) {
			hasTag = true
			break
		}
	}
	if !hasTag {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if (r >= 0xE0000 && r <= 0xE007F) || (r >= 0xE0100 && r <= 0xE01EF) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// StripInvisibleUnicode removes hidden prompt-smuggling characters from untrusted
// email text: Unicode Tag characters (U+E0000..U+E007F), BiDi overrides/isolates,
// zero-width / format invisibles, supplementary variation selectors, and non-whitespace
// C0/C1 control characters. It reports suspicious=true when Tag smuggling or BiDi
// override controls were stripped.
func StripInvisibleUnicode(s string) (string, bool) {
	if s == "" {
		return "", false
	}
	var b strings.Builder
	b.Grow(len(s))
	suspicious := false
	for _, r := range s {
		switch {
		case r >= 0xE0000 && r <= 0xE007F:
			// Unicode Tag block — widely abused for invisible ASCII prompt smuggling.
			suspicious = true
			continue
		case r >= 0xE0100 && r <= 0xE01EF:
			// Supplementary Variation Selectors (invisible smuggling channel).
			suspicious = true
			continue
		case (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069):
			// BiDi overrides & isolates.
			suspicious = true
			continue
		case r == 0x061C || r == 0x200E || r == 0x200F:
			continue
		case r == 0x00AD || r == 0x034F || r == 0x180E || r == 0x200B || r == 0xFEFF:
			continue
		case (r >= 0x2060 && r <= 0x2064) || (r >= 0x206A && r <= 0x206F):
			continue
		case r == 0x2028 || r == 0x2029:
			b.WriteByte('\n')
			continue
		case (r < 0x20 && r != '\n' && r != '\r' && r != '\t') || (r >= 0x7F && r <= 0x9F):
			continue
		default:
			b.WriteRune(r)
		}
	}
	return b.String(), suspicious
}

// collectHiddenClasses scans <style> blocks for simple `.class { ... }` rules
// whose declarations hide text (display:none, visibility:hidden, opacity:0, etc.).
func collectHiddenClasses(doc *html.Node) map[string]bool {
	var hidden map[string]bool
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "style" {
			var css strings.Builder
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				if c.Type == html.TextNode {
					css.WriteString(c.Data)
				}
			}
			cleaned := reCSSComment.ReplaceAllString(css.String(), " ")
			for _, m := range reCSSRule.FindAllStringSubmatch(cleaned, -1) {
				if len(m) < 3 {
					continue
				}
				if !styleDeclHidesText(m[2], false) {
					continue
				}
				for _, sel := range strings.Split(m[1], ",") {
					sel = strings.TrimSpace(sel)
					if cm := reCSSClassIdent.FindStringSubmatch(sel); len(cm) == 2 {
						if hidden == nil {
							hidden = make(map[string]bool)
						}
						hidden[strings.ToLower(cm[1])] = true
					}
				}
			}
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return hidden
}

// elementHidesPromptText reports whether an HTML element is visually hidden via
// HTML attributes, tag semantics, inline CSS, or <style> class rules.
func elementHidesPromptText(n *html.Node, hiddenClasses map[string]bool) bool {
	if n.Type != html.ElementNode {
		return false
	}
	switch n.Data {
	case "script", "style", "noscript", "head", "title":
		return true
	case "template":
		// Keep HEY's <shadow-content><template> wrapper; drop arbitrary <template> tags.
		if n.Parent == nil || n.Parent.Data != "shadow-content" {
			return true
		}
	case "dialog":
		if !hasAttr(n, "open") {
			return true
		}
	}
	if hasAttr(n, "hidden") || hasAttr(n, "inert") {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(getAttr(n, "aria-hidden")), "true") {
		// Only treat aria-hidden as hidden when paired with visual hiding or zero sizing,
		// to avoid dropping decorative badges/text that are visible to the human reader.
		if styleDeclHidesText(getAttr(n, "style"), !ancestorHasDarkBackground(n)) {
			return true
		}
	}
	if styleDeclHidesText(getAttr(n, "style"), !ancestorHasDarkBackground(n)) {
		return true
	}
	if len(hiddenClasses) > 0 {
		for _, cls := range strings.Fields(strings.ToLower(getAttr(n, "class"))) {
			if hiddenClasses[cls] {
				return true
			}
		}
	}
	return false
}

// ancestorHasDarkBackground reports whether an ancestor element sets an explicit
// non-white background (via inline style or HTML bgcolor attribute), such as a
// colored CTA button or dark header containing visible white text.
func ancestorHasDarkBackground(n *html.Node) bool {
	for cur := n.Parent; cur != nil; cur = cur.Parent {
		if cur.Type != html.ElementNode {
			continue
		}
		if bgVal, ok := inlineStyleProperty(getAttr(cur, "style"), "background-color", "background"); ok {
			if br, bg, bb, ba, parsed := parseCSSColor(bgVal); parsed && ba >= 0.5 {
				return br < 240 || bg < 240 || bb < 240
			}
		}
		if bgAttr := strings.TrimSpace(getAttr(cur, "bgcolor")); bgAttr != "" {
			if br, bg, bb, ba, parsed := parseCSSColor(bgAttr); parsed && ba >= 0.5 {
				return br < 240 || bg < 240 || bb < 240
			}
		}
	}
	return false
}

// styleDeclHidesText detects common CSS hiding techniques used to smuggle
// invisible prompt injections inside HTML emails. When assumeLightSurface is
// true (element has no dark ancestor background), pure white text without a
// contrasting background is also treated as hidden.
func styleDeclHidesText(style string, assumeLightSurface bool) bool {
	if strings.TrimSpace(style) == "" {
		return false
	}
	if inlineStyleHidesText(style) {
		return true
	}
	if opacity, ok := inlineStyleProperty(style, "opacity"); ok {
		if v, err := strconv.ParseFloat(strings.TrimSpace(opacity), 64); err == nil && v < 0.05 {
			return true
		}
	}
	if fontSize, ok := inlineStyleProperty(style, "font-size"); ok {
		if px, ok := parseCSSLengthPx(fontSize); ok && px <= 1.0 {
			return true
		}
	}
	if overflow, _ := inlineStyleProperty(style, "overflow"); strings.HasPrefix(overflow, "hidden") || strings.HasPrefix(overflow, "clip") {
		if mh, ok := inlineStyleProperty(style, "max-height"); ok {
			if px, ok := parseCSSLengthPx(mh); ok && px <= 1.0 {
				return true
			}
		}
		if h, ok := inlineStyleProperty(style, "height"); ok {
			if px, ok := parseCSSLengthPx(h); ok && px <= 1.0 {
				return true
			}
		}
		if w, ok := inlineStyleProperty(style, "width"); ok {
			if px, ok := parseCSSLengthPx(w); ok && px <= 1.0 {
				return true
			}
		}
	}
	for _, prop := range []string{"left", "top", "text-indent"} {
		if val, ok := inlineStyleProperty(style, prop); ok {
			if px, ok := parseCSSLengthPx(val); ok && px <= -500.0 {
				return true
			}
		}
	}
	if clip, ok := inlineStyleProperty(style, "clip"); ok {
		compact := strings.ReplaceAll(clip, " ", "")
		if strings.Contains(compact, "rect(0,0,0,0)") || strings.Contains(compact, "rect(0px,0px,0px,0px)") {
			return true
		}
	}
	if clipPath, ok := inlineStyleProperty(style, "clip-path"); ok {
		compact := strings.ReplaceAll(clipPath, " ", "")
		if strings.Contains(compact, "inset(100%)") || strings.Contains(compact, "inset(50%)") {
			return true
		}
	}
	if transform, ok := inlineStyleProperty(style, "transform"); ok {
		compact := strings.ReplaceAll(transform, " ", "")
		if strings.Contains(compact, "scale(0)") || strings.Contains(compact, "scale(0,0)") {
			return true
		}
	}
	if colorVal, ok := inlineStyleProperty(style, "color"); ok {
		if r, g, b, a, parsed := parseCSSColor(colorVal); parsed {
			if a < 0.05 {
				return true
			}
			// White-on-white / matching foreground & background color.
			if bgVal, bgOk := inlineStyleProperty(style, "background-color", "background"); bgOk {
				if br, bg, bb, ba, bgParsed := parseCSSColor(bgVal); bgParsed && ba >= 0.9 {
					if absInt(r-br) <= 8 && absInt(g-bg) <= 8 && absInt(b-bb) <= 8 {
						return true
					}
				}
			} else if assumeLightSurface && r >= 250 && g >= 250 && b >= 250 {
				// Pure white text on a light/default email surface (classic white-on-white injection).
				return true
			}
		}
	}
	return false
}

func parseCSSLengthPx(raw string) (float64, bool) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return 0, false
	}
	if s == "0" {
		return 0, true
	}
	for _, suf := range []struct {
		unit string
		mult float64
	}{
		{"px", 1.0},
		{"pt", 1.3333},
		{"em", 16.0},
		{"rem", 16.0},
		{"%", 0.16},
	} {
		if strings.HasSuffix(s, suf.unit) {
			num := strings.TrimSpace(strings.TrimSuffix(s, suf.unit))
			if v, err := strconv.ParseFloat(num, 64); err == nil {
				return v * suf.mult, true
			}
		}
	}
	return 0, false
}

func parseCSSColor(raw string) (r, g, b int, a float64, ok bool) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return 0, 0, 0, 0, false
	}
	// Take first color token if shorthand like `background: #fff none`.
	if !strings.HasPrefix(s, "rgb") {
		if fields := strings.Fields(s); len(fields) > 0 {
			s = fields[0]
		}
	}
	switch s {
	case "transparent":
		return 0, 0, 0, 0, true
	case "white":
		return 255, 255, 255, 1, true
	case "black":
		return 0, 0, 0, 1, true
	}
	if strings.HasPrefix(s, "#") {
		hex := s[1:]
		switch len(hex) {
		case 3:
			rv, e1 := strconv.ParseInt(strings.Repeat(hex[0:1], 2), 16, 32)
			gv, e2 := strconv.ParseInt(strings.Repeat(hex[1:2], 2), 16, 32)
			bv, e3 := strconv.ParseInt(strings.Repeat(hex[2:3], 2), 16, 32)
			if e1 == nil && e2 == nil && e3 == nil {
				return int(rv), int(gv), int(bv), 1, true
			}
		case 4:
			rv, e1 := strconv.ParseInt(strings.Repeat(hex[0:1], 2), 16, 32)
			gv, e2 := strconv.ParseInt(strings.Repeat(hex[1:2], 2), 16, 32)
			bv, e3 := strconv.ParseInt(strings.Repeat(hex[2:3], 2), 16, 32)
			av, e4 := strconv.ParseInt(strings.Repeat(hex[3:4], 2), 16, 32)
			if e1 == nil && e2 == nil && e3 == nil && e4 == nil {
				return int(rv), int(gv), int(bv), float64(av) / 255.0, true
			}
		case 6, 8:
			rv, e1 := strconv.ParseInt(hex[0:2], 16, 32)
			gv, e2 := strconv.ParseInt(hex[2:4], 16, 32)
			bv, e3 := strconv.ParseInt(hex[4:6], 16, 32)
			alpha := 1.0
			if len(hex) == 8 {
				av, e4 := strconv.ParseInt(hex[6:8], 16, 32)
				if e4 != nil {
					return 0, 0, 0, 0, false
				}
				alpha = float64(av) / 255.0
			}
			if e1 == nil && e2 == nil && e3 == nil {
				return int(rv), int(gv), int(bv), alpha, true
			}
		}
	}
	if m := reRGBFunc.FindStringSubmatch(s); len(m) >= 4 {
		rv, e1 := strconv.Atoi(m[1])
		gv, e2 := strconv.Atoi(m[2])
		bv, e3 := strconv.Atoi(m[3])
		alpha := 1.0
		if len(m) >= 5 && m[4] != "" {
			if av, err := strconv.ParseFloat(m[4], 64); err == nil {
				alpha = av
			}
		}
		if e1 == nil && e2 == nil && e3 == nil {
			return rv, gv, bv, alpha, true
		}
	}
	return 0, 0, 0, 0, false
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// subtreeHasNonTrivialText returns true if a hidden element actually contained
// visible-looking words (8+ non-space runes), filtering out preheader spacer noise.
func subtreeHasNonTrivialText(n *html.Node) bool {
	if n == nil || n.Data == "script" || n.Data == "style" || n.Data == "head" || n.Data == "title" {
		return false
	}
	count := 0
	var scan func(*html.Node)
	scan = func(cur *html.Node) {
		if count >= 8 {
			return
		}
		if cur.Type == html.TextNode {
			clean, _ := StripInvisibleUnicode(cur.Data)
			for _, r := range clean {
				if !unicode.IsSpace(r) {
					count++
					if count >= 8 {
						return
					}
				}
			}
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			scan(c)
		}
	}
	scan(n)
	return count >= 8
}
