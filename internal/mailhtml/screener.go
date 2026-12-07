package mailhtml

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

var (
	reMDImage    = regexp.MustCompile(`!\[[^\]\n]*\]\([^\)\n]+\)`)
	reMDBoldStar = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
	reMDBoldUnd  = regexp.MustCompile(`\b__([^_\n]+)__\b`)
	reMDLink     = regexp.MustCompile(`(?i)\[([^\]\n]+)\]\((https?://[^\s)]+)\)`)
	reBareURL    = regexp.MustCompile(`(?i)https?://[^\s<>"']+`)
	reMultiSpace = regexp.MustCompile(`[ \t]{2,}`)
)

// ScreenerExcerpt strips invisible email preheader padding, Markdown noise, and
// quoted lines, replacing URLs with compact "↗ <host>" tokens and truncating at
// a word boundary.
func ScreenerExcerpt(raw string, maxChars int) string {
	if raw == "" {
		return ""
	}

	var sb strings.Builder
	sb.Grow(len(raw))
	for _, r := range raw {
		switch r {
		case '\u200B', '\u200C', '\u200D', '\u00AD', '\u034F', '\u2060', '\uFEFF', '\r':
			continue
		case '\u00A0':
			sb.WriteByte(' ')
		default:
			sb.WriteRune(r)
		}
	}

	s := strings.ReplaceAll(sb.String(), `\n`, "\n")
	s = reMDImage.ReplaceAllString(s, "")
	s = reMDBoldStar.ReplaceAllString(s, "$1")
	s = reMDBoldUnd.ReplaceAllString(s, "$1")

	s = reMDLink.ReplaceAllStringFunc(s, func(match string) string {
		sub := reMDLink.FindStringSubmatch(match)
		if len(sub) < 3 {
			return match
		}
		label := strings.TrimSpace(sub[1])
		href := strings.TrimSpace(sub[2])
		hostToken := formatExcerptHost(href)
		lowerLabel := strings.ToLower(label)
		if label == "" || strings.HasPrefix(lowerLabel, "http://") || strings.HasPrefix(lowerLabel, "https://") {
			return hostToken
		}
		return label + " (" + hostToken + ")"
	})

	s = reBareURL.ReplaceAllStringFunc(s, func(match string) string {
		return formatExcerptHost(match)
	})

	rawLines := strings.Split(s, "\n")
	kept := make([]string, 0, len(rawLines))
	lastBlank := true
	for _, line := range rawLines {
		line = reMultiSpace.ReplaceAllString(line, " ")
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, ">") {
			continue
		}
		if line == "" {
			if !lastBlank {
				kept = append(kept, "")
				lastBlank = true
			}
			continue
		}
		kept = append(kept, line)
		lastBlank = false
	}
	for len(kept) > 0 && kept[len(kept)-1] == "" {
		kept = kept[:len(kept)-1]
	}

	out := strings.Join(kept, "\n")
	if maxChars > 0 {
		runes := []rune(out)
		if len(runes) > maxChars {
			cut := -1
			for i := maxChars; i >= 0; i-- {
				if unicode.IsSpace(runes[i]) {
					cut = i
					break
				}
			}
			if cut < maxChars/2 {
				cut = maxChars
			}
			out = strings.TrimSpace(string(runes[:cut])) + "…"
		}
	}
	return out
}

func formatExcerptHost(rawURL string) string {
	clean := rawURL
	var trailing strings.Builder
	for len(clean) > 0 {
		last := clean[len(clean)-1]
		switch last {
		case '.', ',', ';', ')', ']', '>':
			trailing.WriteByte(last)
			clean = clean[:len(clean)-1]
		default:
			goto done
		}
	}
done:
	u, err := url.Parse(clean)
	if err != nil {
		return rawURL
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return rawURL
	}
	// Reverse trailing bytes because we appended from right to left.
	tr := trailing.String()
	if len(tr) > 1 {
		b := []byte(tr)
		for l, r := 0, len(b)-1; l < r; l, r = l+1, r-1 {
			b[l], b[r] = b[r], b[l]
		}
		tr = string(b)
	}
	return "↗ " + host + tr
}
