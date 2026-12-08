package mailhtml

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/basecamp/hey-cli/internal/htmlutil"
)

// AttachmentDTO describes a downloadable file extracted from a message body.
type AttachmentDTO struct {
	ID          string `json:"id"`
	EntryID     int64  `json:"entry_id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type,omitempty"`
	ByteSize    int64  `json:"byte_size"`
	HumanSize   string `json:"human_size,omitempty"`
	Category    string `json:"category"`
	URL         string `json:"url"`
}

// ExtractAttachments wraps htmlutil.ExtractAttachments with cross-tag deduplication
// and assigns opaque selector IDs (<entryID>:<1-based-idx> or <entryID>:e-<hash>).
func ExtractAttachments(entryID int64, bodyHTML string) []AttachmentDTO {
	raw := htmlutil.ExtractAttachments(bodyHTML)
	if len(raw) == 0 {
		return nil
	}

	seenURLs := make(map[string]bool, len(raw))
	seenMirror := make(map[string]bool, len(raw))
	var deduped []htmlutil.Attachment
	for _, item := range raw {
		name := strings.TrimSpace(item.Filename)
		if name == "" {
			continue
		}
		trimmedURL := strings.TrimSpace(item.URL)
		var size int64 = -1
		if item.ByteSize != nil && *item.ByteSize >= 0 {
			size = *item.ByteSize
		}
		mirrorKey := name + "\x1f" + strconv.FormatInt(size, 10)
		if trimmedURL != "" {
			if seenURLs[trimmedURL] {
				continue
			}
			seenURLs[trimmedURL] = true
		} else if seenMirror[mirrorKey] {
			continue
		}
		seenMirror[mirrorKey] = true
		deduped = append(deduped, item)
	}

	out := make([]AttachmentDTO, 0, len(deduped))
	directIdx := 0
	embeddedCounts := make(map[string]int)
	for _, item := range deduped {
		var byteSize int64 = -1
		if item.ByteSize != nil && *item.ByteSize >= 0 {
			byteSize = *item.ByteSize
		}

		var id string
		if !item.Embedded {
			directIdx++
			id = fmt.Sprintf("%d:%d", entryID, directIdx)
		} else {
			key := embeddedAttachmentKey(item)
			embeddedCounts[key]++
			id = fmt.Sprintf("%d:e-%s", entryID, key)
			if embeddedCounts[key] > 1 {
				id += fmt.Sprintf(".%d", embeddedCounts[key])
			}
		}

		out = append(out, AttachmentDTO{
			ID:          id,
			EntryID:     entryID,
			Filename:    item.Filename,
			ContentType: item.ContentType,
			ByteSize:    byteSize,
			HumanSize:   FormatByteSize(byteSize),
			Category:    AttachmentCategory(item.Filename, item.ContentType),
			URL:         item.URL,
		})
	}
	return out
}

func embeddedAttachmentKey(att htmlutil.Attachment) string {
	identity := "sgid\x00" + att.SGID
	if att.SGID == "" {
		byteSize := ""
		if att.ByteSize != nil {
			byteSize = strconv.FormatInt(*att.ByteSize, 10)
		}
		identity = strings.Join([]string{"file", att.URL, att.Filename, att.ContentType, byteSize}, "\x00")
	}
	digest := sha256.Sum256([]byte(identity))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

// AttachmentCategory classifies an attachment into pdf, image, archive, doc, or other.
func AttachmentCategory(filename, contentType string) string {
	ext := strings.TrimPrefix(strings.ToLower(path.Ext(strings.TrimSpace(filename))), ".")
	mimeType := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))

	if mimeType == "application/pdf" || ext == "pdf" {
		return "pdf"
	}
	if strings.HasPrefix(mimeType, "image/") {
		return "image"
	}
	switch ext {
	case "png", "jpg", "jpeg", "gif", "webp", "bmp", "svg", "heic", "tiff":
		return "image"
	}
	if strings.Contains(mimeType, "zip") || strings.Contains(mimeType, "compressed") || mimeType == "application/x-tar" {
		return "archive"
	}
	switch ext {
	case "zip", "7z", "rar", "tar", "gz", "bz2", "xz":
		return "archive"
	}
	if strings.Contains(mimeType, "officedocument") || strings.Contains(mimeType, "msword") ||
		strings.Contains(mimeType, "opendocument") || strings.Contains(mimeType, "vnd.ms-") ||
		strings.HasPrefix(mimeType, "text/") {
		return "doc"
	}
	switch ext {
	case "doc", "docx", "xls", "xlsx", "ppt", "pptx", "txt", "rtf", "csv", "odt":
		return "doc"
	}
	return "other"
}

// FormatByteSize formats a byte count into B, KB, MB, GB, etc.
func FormatByteSize(bytes int64) string {
	if bytes < 0 {
		return ""
	}
	if bytes < 1024 {
		return fmt.Sprintf("%d B", bytes)
	}
	units := []string{"KB", "MB", "GB", "TB", "PB", "EB"}
	size := float64(bytes) / 1024.0
	unit := 0
	for size >= 1024 && unit+1 < len(units) {
		size /= 1024.0
		unit++
	}
	return fmt.Sprintf("%.1f %s", size, units[unit])
}
