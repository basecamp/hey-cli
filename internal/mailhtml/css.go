package mailhtml

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

var (
	reCSSComment         = regexp.MustCompile(`/\*[\s\S]*?\*/`)
	reCSSClosingStyle    = regexp.MustCompile(`(?i)</style`)
	reCSSImport          = regexp.MustCompile(`(?i)@import\b[^;{}]*(;|$)`)
	reCSSExpression      = regexp.MustCompile(`(?i)expression\s*\(`)
	reCSSMozBinding      = regexp.MustCompile(`(?i)-moz-binding\s*:`)
	reCSSMozBindingDecl  = regexp.MustCompile(`(?is)-moz-binding\s*:[^;{}]*(;|$)`)
	reCSSBehavior        = regexp.MustCompile(`(?i)\bbehavior\s*:`)
	reCSSBehaviorDecl    = regexp.MustCompile(`(?is)\bbehavior\s*:[^;{}]*(;|$)`)
	reCSSURL             = regexp.MustCompile(`(?is)url\s*\(\s*(?:"([^"]*)"|'([^']*)'|([^)\s]*))\s*\)`)
	reSafeDataImgCSS     = regexp.MustCompile(`(?i)^data:image/(?:png|jpeg|jpg|gif|webp);base64,[a-z0-9+/=\s]+$`)
	reCSSDangerousScheme = regexp.MustCompile(`(?i)(?:javascript|vbscript)\s*:`)
)

// sanitizeInlineStyle strips dangerous CSS constructs (expression, -moz-binding,
// behavior, @import, javascript:/vbscript:, and external url(...) references)
// from an inline style attribute after stripping comments and decoding CSS escapes.
func sanitizeInlineStyle(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	cleaned := stripDangerousCSS(raw)
	var kept []string
	for _, decl := range splitCSSDeclarations(cleaned) {
		decl = strings.TrimSpace(decl)
		if decl == "" {
			continue
		}
		colon := strings.IndexByte(decl, ':')
		if colon <= 0 {
			continue
		}
		prop := strings.ToLower(strings.TrimSpace(decodeCSSEscapes(decl[:colon])))
		val := strings.TrimSpace(decl[colon+1:])
		if prop == "" || val == "" {
			continue
		}
		if prop == "-moz-binding" || prop == "behavior" {
			continue
		}
		if containsDangerousCSSValue(val) {
			continue
		}
		kept = append(kept, prop+": "+val)
	}
	return strings.Join(kept, "; ")
}

// sanitizeAndScopeStyleBlock sanitizes a <style> block's CSS and scopes its rules
// under @scope (.scopeClass) { ... }, preventing </style breakout and brace escapes.
func sanitizeAndScopeStyleBlock(rawCSS, scopeClass string) string {
	if strings.TrimSpace(rawCSS) == "" {
		return ""
	}
	cleaned := stripDangerousCSS(rawCSS)
	cleaned = rewriteRootSelectors(cleaned)
	cleaned = balanceCSSBraces(cleaned)
	cleaned = neutralizeStyleText(cleaned)
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return ""
	}
	if scopeClass == "" {
		return cleaned
	}
	return fmt.Sprintf("@scope (.%s) {\n%s\n}\n", scopeClass, cleaned)
}

func neutralizeStyleText(css string) string {
	for {
		next := reCSSClosingStyle.ReplaceAllString(css, "")
		if next == css {
			break
		}
		css = next
	}
	// Neutralize any '<' inside CSS so </style or other tags cannot appear or reform.
	return strings.ReplaceAll(css, "<", `\3c `)
}

func balanceCSSBraces(css string) string {
	var b strings.Builder
	b.Grow(len(css))
	depth := 0
	var quote byte
	for i := 0; i < len(css); i++ {
		ch := css[i]
		if quote != 0 {
			b.WriteByte(ch)
			if ch == '\\' && i+1 < len(css) {
				i++
				b.WriteByte(css[i])
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			quote = ch
			b.WriteByte(ch)
		case '{':
			depth++
			b.WriteByte(ch)
		case '}':
			if depth > 0 {
				depth--
				b.WriteByte(ch)
			}
		default:
			b.WriteByte(ch)
		}
	}
	for depth > 0 {
		b.WriteByte('}')
		depth--
	}
	return b.String()
}

func rewriteRootSelectors(css string) string {
	var b strings.Builder
	b.Grow(len(css))
	i := 0
	for i < len(css) {
		if (i+4 <= len(css)) && (strings.EqualFold(css[i:i+4], "html") || strings.EqualFold(css[i:i+4], "body")) {
			prevOK := i == 0 || !isSelectorIdentChar(css[i-1], true)
			nextOK := i+4 == len(css) || !isSelectorIdentChar(css[i+4], false)
			if prevOK && nextOK {
				b.WriteString(":scope")
				i += 4
				continue
			}
		}
		b.WriteByte(css[i])
		i++
	}
	return b.String()
}

func isSelectorIdentChar(ch byte, checkPrefix bool) bool {
	if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' {
		return true
	}
	if checkPrefix && (ch == '.' || ch == '#') {
		return true
	}
	return false
}

func stripCommentsFixpoint(css string) string {
	for {
		next := reCSSComment.ReplaceAllString(css, " ")
		if next == css {
			return next
		}
		css = next
	}
}

// decodeCSSEscapes resolves CSS Syntax Level 3 backslash and \XXXXXX hex escapes
// (1-6 hex digits + optional single whitespace) before dangerous-construct matching.
func decodeCSSEscapes(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	n := len(s)
	for i := 0; i < n; {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			i++
			continue
		}
		if i+1 >= n {
			b.WriteRune('\uFFFD')
			break
		}
		// Escaped newline inside CSS string is line continuation; skip both.
		if s[i+1] == '\n' || s[i+1] == '\f' {
			i += 2
			continue
		}
		if s[i+1] == '\r' {
			i += 2
			if i < n && s[i] == '\n' {
				i++
			}
			continue
		}
		// Hex escape: 1-6 hex digits + optional single whitespace.
		j := i + 1
		digits := 0
		for j < n && digits < 6 && isHexDigit(s[j]) {
			j++
			digits++
		}
		if digits > 0 {
			val, err := strconv.ParseUint(s[i+1:j], 16, 32)
			r := '\uFFFD'
			if err == nil && val > 0 && val <= utf8.MaxRune && (val < 0xD800 || val > 0xDFFF) {
				r = rune(val)
			}
			b.WriteRune(r)
			if j < n {
				switch s[j] {
				case ' ', '\t', '\n', '\f':
					j++
				case '\r':
					j++
					if j < n && s[j] == '\n' {
						j++
					}
				}
			}
			i = j
			continue
		}
		// Simple character escape: emit literal character after backslash.
		r, w := utf8.DecodeRuneInString(s[i+1:])
		b.WriteRune(r)
		i += 1 + w
	}
	return b.String()
}

func isHexDigit(ch byte) bool {
	return (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')
}

func stripDangerousCSS(css string) string {
	out := stripCommentsFixpoint(css)
	out = decodeCSSEscapes(out)
	out = stripCommentsFixpoint(out)
	out = reCSSImport.ReplaceAllString(out, "")
	out = reCSSMozBindingDecl.ReplaceAllString(out, "")
	out = reCSSBehaviorDecl.ReplaceAllString(out, "")
	out = reCSSExpression.ReplaceAllString(out, "blocked(")
	out = reCSSDangerousScheme.ReplaceAllString(out, "blocked:")
	out = reCSSURL.ReplaceAllStringFunc(out, func(match string) string {
		sub := reCSSURL.FindStringSubmatch(match)
		if len(sub) < 4 {
			return "none"
		}
		target := sub[1]
		if target == "" {
			target = sub[2]
		}
		if target == "" {
			target = sub[3]
		}
		target = strings.TrimSpace(decodeCSSEscapes(target))
		if strings.HasPrefix(target, "#") || reSafeDataImgCSS.MatchString(target) {
			return match
		}
		return "none"
	})
	return out
}

func containsDangerousCSSValue(val string) bool {
	deescaped := stripCommentsFixpoint(decodeCSSEscapes(val))
	lower := strings.ToLower(deescaped)
	return reCSSExpression.MatchString(lower) ||
		reCSSMozBinding.MatchString(lower) ||
		reCSSBehavior.MatchString(lower) ||
		strings.Contains(lower, "javascript:") ||
		strings.Contains(lower, "vbscript:")
}

func splitCSSDeclarations(raw string) []string {
	var decls []string
	start := 0
	parenDepth := 0
	var quote byte
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if quote != 0 {
			if ch == '\\' && i+1 < len(raw) {
				i++
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			quote = ch
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case ';':
			if parenDepth == 0 {
				decls = append(decls, raw[start:i])
				start = i + 1
			}
		}
	}
	if start < len(raw) {
		decls = append(decls, raw[start:])
	}
	return decls
}
