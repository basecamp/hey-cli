package heybrain

import (
	"context"
	stdhtml "html"
	"regexp"
	"strconv"
	"strings"
	"time"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/htmlutil"
)

// DraftAttachmentDTO describes an already-uploaded attachment embedded in a HEY draft.
type DraftAttachmentDTO struct {
	RawHTML     string `json:"raw_html"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type,omitempty"`
	ByteSize    int64  `json:"byte_size,omitempty"`
}

// DraftDTO is returned by draft.get RPC.
type DraftDTO struct {
	ID                  int64                `json:"id"`
	Subject             string               `json:"subject"`
	BodyHTML            string               `json:"body_html"`
	BodyText            string               `json:"body_text"`
	From                string               `json:"from,omitempty"`
	ActingSenderID      int64                `json:"acting_sender_id,omitempty"`
	To                  []string             `json:"to,omitempty"`
	CC                  []string             `json:"cc,omitempty"`
	BCC                 []string             `json:"bcc,omitempty"`
	IsReply             bool                 `json:"is_reply,omitempty"`
	AppURL              string               `json:"app_url,omitempty"`
	ExistingAttachments []DraftAttachmentDTO `json:"existing_attachments,omitempty"`
}

// DraftUpdateParams carries edits when saving or sending an existing HEY draft via RPC.
type DraftUpdateParams struct {
	DraftID            int64    `json:"draft_id"`
	Subject            string   `json:"subject"`
	Body               string   `json:"body"`
	BodyIsHTML         bool     `json:"body_is_html"`
	From               string   `json:"from"`
	ActingSenderID     int64    `json:"acting_sender_id"`
	To                 []string `json:"to"`
	CC                 []string `json:"cc"`
	BCC                []string `json:"bcc"`
	Attachments        []string `json:"attachments"`
	KeptAttachmentHTML []string `json:"kept_attachment_html"`
	Send               bool     `json:"send"`
}

var (
	actionTextAttachmentTagRe = regexp.MustCompile(`(?is)<action-text-attachment\b[^>]*>(?:.*?</action-text-attachment>)?`)
	htmlAttrFilenameRe        = regexp.MustCompile(`(?i)\bfilename="([^"]*)"`)
	htmlAttrContentTypeRe     = regexp.MustCompile(`(?i)\bcontent-type="([^"]*)"`)
	htmlAttrFilesizeRe        = regexp.MustCompile(`(?i)\bfilesize="(\d+)"`)
)

func extractDraftAttachments(rawHTML string) (string, []DraftAttachmentDTO) {
	matches := actionTextAttachmentTagRe.FindAllString(rawHTML, -1)
	if len(matches) == 0 {
		return rawHTML, nil
	}
	attachments := make([]DraftAttachmentDTO, 0, len(matches))
	for _, tag := range matches {
		dto := DraftAttachmentDTO{RawHTML: tag}
		if m := htmlAttrFilenameRe.FindStringSubmatch(tag); len(m) > 1 {
			dto.Filename = stdhtml.UnescapeString(strings.TrimSpace(m[1]))
		}
		if dto.Filename == "" {
			dto.Filename = "attachment"
		}
		if m := htmlAttrContentTypeRe.FindStringSubmatch(tag); len(m) > 1 {
			dto.ContentType = stdhtml.UnescapeString(strings.TrimSpace(m[1]))
		}
		if m := htmlAttrFilesizeRe.FindStringSubmatch(tag); len(m) > 1 {
			if sz, err := strconv.ParseInt(m[1], 10, 64); err == nil && sz >= 0 {
				dto.ByteSize = sz
			}
		}
		attachments = append(attachments, dto)
	}
	clean := actionTextAttachmentTagRe.ReplaceAllString(rawHTML, "")
	clean = strings.TrimSpace(clean)
	return clean, attachments
}

func (e *Engine) draftClient(ctx context.Context) (*hey.Client, error) {
	if root := e.syncer.rootClient(); root != nil {
		return root, nil
	}
	return e.syncer.ClientForAccount(ctx, e.readAccount(ctx))
}

// GetDraft fetches an existing HEY draft's editable state via Messages().GetEdit.
func (e *Engine) GetDraft(ctx context.Context, draftID int64) (DraftDTO, error) {
	if !e.identityVerified.Load() {
		return DraftDTO{}, apierr.ErrAuth("verifying account identity")
	}
	if draftID <= 0 {
		return DraftDTO{}, apierr.ErrUsage("invalid draft_id")
	}
	client, err := e.draftClient(ctx)
	if err != nil {
		return DraftDTO{}, err
	}
	edit, err := client.Messages().GetEdit(ctx, draftID)
	if err != nil {
		return DraftDTO{}, apierr.FromSDK(err)
	}
	if edit == nil {
		return DraftDTO{}, apierr.ErrNotFound("draft", strconv.FormatInt(draftID, 10))
	}

	sentAs := hey.DraftSentAs(edit)
	cleanHTML, existingAtts := extractDraftAttachments(edit.Content)
	toList := make([]string, 0, len(edit.Addressed.Directly))
	for _, c := range edit.Addressed.Directly {
		if c.EmailAddress != "" {
			toList = append(toList, c.EmailAddress)
		}
	}
	ccList := make([]string, 0, len(edit.Addressed.Copied))
	for _, c := range edit.Addressed.Copied {
		if c.EmailAddress != "" {
			ccList = append(ccList, c.EmailAddress)
		}
	}
	bccList := make([]string, 0, len(edit.Addressed.Blindcopied))
	for _, c := range edit.Addressed.Blindcopied {
		if c.EmailAddress != "" {
			bccList = append(bccList, c.EmailAddress)
		}
	}

	appURL := ""
	if base := strings.TrimRight(strings.TrimSpace(e.cfg.BaseURL), "/"); base != "" {
		appURL = base + "/messages/" + strconv.FormatInt(draftID, 10) + "/edit"
	}

	return DraftDTO{
		ID:                  draftID,
		Subject:             edit.Subject,
		BodyHTML:            cleanHTML,
		BodyText:            strings.TrimSpace(htmlutil.ToText(cleanHTML)),
		From:                sentAs.EmailAddress,
		ActingSenderID:      sentAs.Id,
		To:                  toList,
		CC:                  ccList,
		BCC:                 bccList,
		IsReply:             edit.IsReply,
		AppURL:              appURL,
		ExistingAttachments: existingAtts,
	}, nil
}

// SaveOrSendDraft updates an existing HEY draft and optionally sends it.
func (e *Engine) SaveOrSendDraft(ctx context.Context, p DraftUpdateParams) (map[string]any, error) {
	if !e.identityVerified.Load() {
		return nil, apierr.ErrAuth("verifying account identity")
	}
	if p.DraftID <= 0 {
		return nil, apierr.ErrUsage("invalid draft_id")
	}
	client, err := e.draftClient(ctx)
	if err != nil {
		return nil, err
	}
	edit, err := client.Messages().GetEdit(ctx, p.DraftID)
	if err != nil {
		return nil, apierr.FromSDK(err)
	}
	if edit == nil {
		return nil, apierr.ErrNotFound("draft", strconv.FormatInt(p.DraftID, 10))
	}

	content := hey.DraftContentFromEdit(edit)
	if p.Subject != "" || !edit.IsReply {
		content.Subject = p.Subject
	}
	if p.ActingSenderID > 0 {
		content.ActingSenderID = p.ActingSenderID
	}
	content.To = splitAndCleanAddresses(p.To)
	content.CC = splitAndCleanAddresses(p.CC)
	content.BCC = splitAndCleanAddresses(p.BCC)

	bodyHTML := p.Body
	if !p.BodyIsHTML {
		bodyHTML = plainTextToSimpleHTML(p.Body)
	}
	if len(p.KeptAttachmentHTML) > 0 {
		var b strings.Builder
		b.WriteString(bodyHTML)
		if bodyHTML != "" {
			b.WriteString("<br>")
		}
		for _, tag := range p.KeptAttachmentHTML {
			trimmed := strings.TrimSpace(tag)
			if trimmed != "" {
				b.WriteString(trimmed)
			}
		}
		bodyHTML = b.String()
	}
	var attErr error
	bodyHTML, attErr = uploadAndAppendAttachments(ctx, client, bodyHTML, p.Attachments)
	if attErr != nil {
		return nil, attErr
	}
	content.Content = bodyHTML

	if p.Send {
		if len(content.To)+len(content.CC)+len(content.BCC) == 0 {
			return nil, apierr.ErrUsage("the draft has no recipients")
		}
		content.Schedule = nil
		sent, sendErr := client.Messages().SendDraft(ctx, p.DraftID, content)
		if sendErr != nil {
			return nil, apierr.FromSDK(sendErr)
		}
		if e.syncer != nil && ctx.Err() == nil && !e.closed.Load() {
			refreshCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			e.syncer.SyncSentBestEffort(refreshCtx, false)
			cancel()
		}
		out := map[string]any{"ok": true, "draft_id": p.DraftID, "sent": true}
		if sent != nil {
			if sent.TopicId > 0 {
				out["topic_id"] = sent.TopicId
			}
			if sent.Id > 0 {
				out["entry_id"] = sent.Id
			}
		}
		return out, nil
	}

	if err := client.Messages().UpdateDraft(ctx, p.DraftID, content); err != nil {
		return nil, apierr.FromSDK(err)
	}
	return map[string]any{"ok": true, "draft_id": p.DraftID, "saved": true}, nil
}

// DeleteDraft trashes a HEY draft.
func (e *Engine) DeleteDraft(ctx context.Context, draftID int64) (map[string]any, error) {
	if !e.identityVerified.Load() {
		return nil, apierr.ErrAuth("verifying account identity")
	}
	if draftID <= 0 {
		return nil, apierr.ErrUsage("invalid draft_id")
	}
	client, err := e.draftClient(ctx)
	if err != nil {
		return nil, err
	}
	if err := client.Entries().DeleteDraft(ctx, draftID); err != nil {
		return nil, apierr.FromSDK(err)
	}
	return map[string]any{"ok": true, "draft_id": draftID, "deleted": true}, nil
}

func splitAndCleanAddresses(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		for _, part := range strings.FieldsFunc(entry, func(r rune) bool { return r == ',' || r == ';' }) {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func plainTextToSimpleHTML(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	escaped := stdhtml.EscapeString(trimmed)
	escaped = strings.ReplaceAll(escaped, "\r\n", "\n")
	escaped = strings.ReplaceAll(escaped, "\n", "<br>")
	return "<div>" + escaped + "</div>"
}
