package mailhtml

import (
	"hash/fnv"
	"strings"
	"unicode"
)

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
