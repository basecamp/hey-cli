package htmlutil

import (
	"encoding/json"
	"strings"

	"golang.org/x/net/html"
)

// FileAttachmentNames lists, in document order, the filenames of the files rich-text
// content carries by sgid: the files HEY attaches to a message saved with that content.
// HEY's forward prefill places the original message's files this way, after its quoted
// body, so this is what a forward sends along.
func FileAttachmentNames(content string) []string {
	_, names := scanFileAttachments(content, false)
	return names
}

// WithoutFileAttachments removes every file content carries by sgid — the edit that
// deleting an attachment in HEY's composer makes — and answers the content that is left
// with the filenames it removed. Everything else is kept byte for byte, including the
// one sgid attachment that is not a file: an inbound HTML email's body rides in a
// text/html attachment with no filename (see docs/architecture/email-bodies.md), and dropping it
// would drop the forwarded message itself.
func WithoutFileAttachments(content string) (string, []string) {
	return scanFileAttachments(content, true)
}

// scanFileAttachments walks content's tokens, collecting each file attachment's
// filename, and with drop set skips the attachment's element up to its matching end
// tag. It writes every other token out as raw bytes rather than re-rendering a parsed
// tree, which would rewrite markup it had no reason to touch.
func scanFileAttachments(content string, drop bool) (string, []string) {
	var kept strings.Builder
	var names []string
	tokenizer := html.NewTokenizer(strings.NewReader(content))
	skipping, depth := "", 0
	for {
		tokenType := tokenizer.Next()
		if tokenType == html.ErrorToken {
			break
		}
		raw := append([]byte(nil), tokenizer.Raw()...)
		if skipping != "" {
			name, _ := tokenizer.TagName()
			switch {
			case tokenType == html.StartTagToken && string(name) == skipping:
				depth++
			case tokenType == html.EndTagToken && string(name) == skipping:
				depth--
				if depth == 0 {
					skipping = ""
				}
			}
			continue
		}
		if tokenType == html.StartTagToken || tokenType == html.SelfClosingTagToken {
			token := tokenizer.Token()
			if filename, ok := fileAttachmentFilename(token); ok {
				names = append(names, filename)
				if drop {
					if tokenType == html.StartTagToken {
						skipping, depth = token.Data, 1
					}
					continue
				}
			}
		}
		kept.Write(raw)
	}
	return kept.String(), names
}

// fileAttachmentFilename reports whether a start tag opens a file attachment — a Trix
// figure or an action-text-attachment carrying an sgid — and answers the file's name, as
// HEY serves it. The one sgid attachment that is not a file is an embedded HTML body: a
// text/html attachment with no filename, the same test embeddedActionTextContent makes.
// A file HEY stored without a name is still a file, and its name is "".
func fileAttachmentFilename(token html.Token) (string, bool) {
	var sgid, filename, contentType string
	switch token.Data {
	case "figure":
		raw := tokenAttr(token, "data-trix-attachment")
		if raw == "" {
			return "", false
		}
		var attachment trixAttachment
		if err := json.Unmarshal([]byte(raw), &attachment); err != nil {
			return "", false
		}
		sgid, filename, contentType = attachment.SGID, attachment.Filename, attachment.ContentType
	case "action-text-attachment":
		sgid, filename, contentType = tokenAttr(token, "sgid"), tokenAttr(token, "filename"), tokenAttr(token, "content-type")
	}
	embeddedBody := filename == "" && isHTMLContentType(contentType)
	return filename, sgid != "" && !embeddedBody
}

func tokenAttr(token html.Token, key string) string {
	for _, attribute := range token.Attr {
		if attribute.Key == key {
			return attribute.Val
		}
	}
	return ""
}
