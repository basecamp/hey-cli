package heybrain

import (
	"context"
	"encoding/json"
	"fmt"
	stdmail "net/mail"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/basecamp/hey-sdk/go/pkg/generated"

	"github.com/basecamp/hey-cli/internal/apierr"
	internalfolders "github.com/basecamp/hey-cli/internal/folders"
	"github.com/basecamp/hey-cli/internal/htmlutil"
	"github.com/basecamp/hey-cli/internal/mailhtml"
	"github.com/basecamp/hey-cli/internal/store"
)

const postingSelectCols = `
	id, account_id, box_id, box_kind, topic_id, kind, subject, summary,
	sender_name, alternative_sender_name, sender_email, sender_contact_id, sender_avatar_url,
	sender_avatar_color, sender_avatar_path, seen, bubbled_up, bubble_up_at, bubble_up_surprise, active_at,
	created_at, entry_count, has_attachments, blocked_trackers, app_url, hydrated
`

// GetImboxState returns the local Imbox sections, Reply Later / Set Aside piles, and counts.
func (e *Engine) GetImboxState(ctx context.Context) (ImboxStateDTO, error) {
	if !e.identityVerified.Load() {
		return ImboxStateDTO{}, apierr.ErrAuth("verifying account identity")
	}
	status, _ := e.AuthStatus(ctx)
	out := ImboxStateDTO{
		UserName:       status.UserName,
		UserEmail:      status.UserEmail,
		UserAvatarPath: status.UserAvatarPath,
		UserInitials:   status.UserInitials,
		BubbledUp:      []PostingDTO{},
		NewForYou:      []PostingDTO{},
		PreviouslySeen: []PostingDTO{},
		ReplyLater:     []PostingDTO{},
		SetAside:       []PostingDTO{},
	}

	acct := e.accountArgs(ctx)
	_ = e.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM postings WHERE `+matchAccount, acct...).Scan(&out.LocalCount)
	_ = e.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM clearances WHERE `+matchAccount, acct...).Scan(&out.ScreenerPendingCount)

	var err error
	if out.BubbledUp, err = e.queryPostings(ctx, `SELECT `+postingSelectCols+` FROM postings WHERE box_kind = 'imbox' AND bubbled_up = 1 AND `+matchAccount+` ORDER BY active_at DESC, id DESC LIMIT 100`, acct...); err != nil {
		return out, err
	}
	if out.NewForYou, err = e.queryPostings(ctx, `SELECT `+postingSelectCols+` FROM postings WHERE box_kind = 'imbox' AND bundled = 0 AND bubbled_up = 0 AND seen = 0 AND `+matchAccount+` ORDER BY active_at DESC, id DESC LIMIT 200`, acct...); err != nil {
		return out, err
	}
	if out.PreviouslySeen, err = e.queryPostings(ctx, `SELECT `+postingSelectCols+` FROM postings WHERE box_kind = 'imbox' AND bundled = 0 AND bubbled_up = 0 AND seen = 1 AND `+matchAccount+` ORDER BY active_at DESC, id DESC LIMIT 100`, acct...); err != nil {
		return out, err
	}
	if out.ReplyLater, err = e.queryPostings(ctx, `SELECT `+postingSelectCols+` FROM postings WHERE box_kind = 'laterbox' AND `+matchAccount+` ORDER BY active_at DESC, id DESC LIMIT 50`, acct...); err != nil {
		return out, err
	}
	if out.SetAside, err = e.queryPostings(ctx, `SELECT `+postingSelectCols+` FROM postings WHERE box_kind = 'asidebox' AND `+matchAccount+` ORDER BY active_at DESC, id DESC LIMIT 50`, acct...); err != nil {
		return out, err
	}
	return out, nil
}

// ListBox returns a paginated listing for imbox, feed, trail, laterbox, aside, bubble_up, or sent.
func (e *Engine) ListBox(ctx context.Context, boxKind string, limit, offset int) (BoxListDTO, error) {
	if !e.identityVerified.Load() {
		return BoxListDTO{}, apierr.ErrAuth("verifying account identity")
	}
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	canonical := canonicalBoxKind(boxKind)
	if canonical == "" {
		return BoxListDTO{}, apierr.ErrUsage("unknown box kind: " + boxKind)
	}

	out := BoxListDTO{BoxKind: canonical, Items: []PostingDTO{}}
	acct := e.accountArgs(ctx)
	if canonical == "bubblebox" {
		where := `(box_kind = 'bubblebox' OR bubbled_up = 1) AND ` + matchAccount
		if err := e.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM postings WHERE `+where, acct...).Scan(&out.TotalCount); err != nil {
			return out, err
		}
		items, err := e.queryPostings(ctx, `SELECT `+postingSelectCols+` FROM postings WHERE `+where+` ORDER BY bubbled_up DESC, bubble_up_surprise ASC, CASE WHEN bubbled_up = 0 AND bubble_up_at = '' THEN 1 ELSE 0 END ASC, CASE WHEN bubbled_up = 0 THEN bubble_up_at ELSE '' END ASC, CASE WHEN bubbled_up = 1 THEN active_at ELSE '' END DESC, CASE WHEN bubbled_up = 0 THEN id ELSE -id END ASC LIMIT ? OFFSET ?`, append(acct, limit, offset)...)
		if err != nil {
			return out, err
		}
		out.Items = items
		return out, nil
	}

	where := `box_kind = ? AND ` + matchAccount
	if canonical == "imbox" || canonical == "trailbox" {
		where = `box_kind = ? AND (bundled = 0 OR bubbled_up = 1) AND ` + matchAccount
	}
	if err := e.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM postings WHERE `+where, append([]any{canonical}, acct...)...).Scan(&out.TotalCount); err != nil {
		return out, err
	}
	items, err := e.queryPostings(ctx, `SELECT `+postingSelectCols+` FROM postings WHERE `+where+` ORDER BY active_at DESC, id DESC LIMIT ? OFFSET ?`, append([]any{canonical}, append(acct, limit, offset)...)...)
	if err != nil {
		return out, err
	}
	out.Items = items
	return out, nil
}

// PostingByID returns a single local posting DTO by posting ID (resolving postingId -> topicId).
func (e *Engine) PostingByID(ctx context.Context, postingID int64) (PostingDTO, error) {
	if !e.identityVerified.Load() {
		return PostingDTO{}, apierr.ErrAuth("verifying account identity")
	}
	if postingID == 0 {
		return PostingDTO{}, apierr.ErrUsage("invalid posting ID")
	}
	items, err := e.queryPostings(ctx, `SELECT `+postingSelectCols+` FROM postings WHERE id = ? LIMIT 1`, postingID)
	if err != nil {
		return PostingDTO{}, err
	}
	if len(items) == 0 {
		return PostingDTO{}, apierr.ErrNotFound("posting", strconv.FormatInt(postingID, 10))
	}
	return items[0], nil
}

// Search queries mail_fts MATCH with safe query escaping, falling back to LIKE if needed.
func (e *Engine) Search(ctx context.Context, query string, limit int) ([]PostingDTO, error) {
	if !e.identityVerified.Load() {
		return nil, apierr.ErrAuth("verifying account identity")
	}
	if limit <= 0 {
		limit = 50
	}
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return []PostingDTO{}, nil
	}

	acct := e.accountArgs(ctx)
	fts := sanitizeFTSQuery(trimmed)
	if fts != "" {
		items, err := e.queryPostings(ctx, `
			SELECT p.id, p.account_id, p.box_id, p.box_kind, p.topic_id, p.kind, p.subject, p.summary,
				p.sender_name, p.alternative_sender_name, p.sender_email, p.sender_contact_id, p.sender_avatar_url,
				p.sender_avatar_color, p.sender_avatar_path, p.seen, p.bubbled_up, p.bubble_up_at, p.bubble_up_surprise, p.active_at,
				p.created_at, p.entry_count, p.has_attachments, p.blocked_trackers, p.app_url, p.hydrated
			FROM mail_fts
			JOIN postings p ON p.topic_id = mail_fts.topic_id
			WHERE mail_fts MATCH ? AND `+matchPostingAccount+`
			  AND (p.box_kind <> 'sentbox' OR NOT EXISTS (SELECT 1 FROM postings p2 WHERE p2.topic_id = p.topic_id AND p2.box_kind <> 'sentbox'))
			ORDER BY bm25(mail_fts), p.active_at DESC, p.id DESC
			LIMIT ?
		`, append([]any{fts}, append(acct, limit)...)...)
		if err == nil && len(items) > 0 {
			return items, nil
		}
	}

	like := "%" + escapeSQLiteLike(trimmed) + "%"
	return e.queryPostings(ctx, `
		SELECT `+postingSelectCols+`
		FROM postings
		WHERE (subject LIKE ? ESCAPE '\'
		   OR summary LIKE ? ESCAPE '\'
		   OR sender_name LIKE ? ESCAPE '\'
		   OR alternative_sender_name LIKE ? ESCAPE '\'
		   OR sender_email LIKE ? ESCAPE '\')
		  AND `+matchAccount+`
		  AND (box_kind <> 'sentbox' OR NOT EXISTS (SELECT 1 FROM postings p2 WHERE p2.topic_id = postings.topic_id AND p2.box_kind <> 'sentbox'))
		ORDER BY active_at DESC, id DESC
		LIMIT ?
	`, append([]any{like, like, like, like, like}, append(acct, limit)...)...)
}

// GetThread returns thread metadata, entries, labels, and extracted attachments.
// If the thread is unhydrated, it triggers a single-flight complete hydration.
func (e *Engine) GetThread(ctx context.Context, topicID int64) (ThreadDTO, error) {
	if !e.identityVerified.Load() {
		return ThreadDTO{}, apierr.ErrAuth("verifying account identity")
	}
	if topicID == 0 {
		return ThreadDTO{}, apierr.ErrUsage("invalid topic ID")
	}

	posting, hasPosting, err := e.store.PostingByTopicID(ctx, topicID)
	if err != nil {
		return ThreadDTO{}, err
	}
	entries, err := e.entriesForTopic(ctx, topicID)
	if err != nil {
		return ThreadDTO{}, err
	}

	needHydrate := !hasPosting || !posting.Hydrated || len(entries) == 0
	if !needHydrate {
		for _, en := range entries {
			if !en.HasBody {
				needHydrate = true
				break
			}
		}
	}
	if topicID > 0 && needHydrate && e.sdk() != nil {
		if _, hErr := e.HydrateTopic(ctx, topicID, true); hErr == nil {
			if p2, ok2, pErr := e.store.PostingByTopicID(ctx, topicID); pErr == nil && ok2 {
				posting, hasPosting = p2, true
			}
			if e2, eErr := e.entriesForTopic(ctx, topicID); eErr == nil {
				entries = e2
			}
		} else if len(entries) == 0 && !hasPosting {
			return ThreadDTO{}, hErr
		}
	}

	subject := posting.Subject
	if subject == "" && len(entries) > 0 {
		subject = entries[0].Subject
	}

	labels, _ := e.GetThreadLabels(ctx, topicID)
	if labels == nil {
		labels = []mailhtml.LabelDTO{}
	}

	var pDTO *PostingDTO
	if hasPosting {
		dto := postingRecordToDTO(posting)
		pDTO = &dto
	}

	entryDTOs := make([]EntryDTO, len(entries))
	var attachments []mailhtml.AttachmentDTO
	for i, rec := range entries {
		entryDTOs[i] = entryRecordToDTO(rec)
		if rec.BodyHTML != "" {
			attachments = append(attachments, mailhtml.ExtractAttachments(rec.ID, rec.BodyHTML)...)
		}
	}
	if attachments == nil {
		attachments = []mailhtml.AttachmentDTO{}
	}

	return ThreadDTO{
		TopicID:     topicID,
		Subject:     subject,
		Posting:     pDTO,
		Entries:     entryDTOs,
		Labels:      labels,
		Attachments: attachments,
	}, nil
}

// RenderThreadHTML builds the single-WebView Ledger HTML document for topicID.
func (e *Engine) RenderThreadHTML(ctx context.Context, req ThreadHTMLRequest) (mailhtml.RenderedDocument, error) {
	if !e.identityVerified.Load() {
		return mailhtml.RenderedDocument{}, apierr.ErrAuth("verifying account identity")
	}
	if req.TopicID == 0 {
		return mailhtml.RenderedDocument{}, apierr.ErrUsage("invalid topic ID")
	}

	posting, hasPosting, err := e.store.PostingByTopicID(ctx, req.TopicID)
	if err != nil {
		return mailhtml.RenderedDocument{}, err
	}
	entries, err := e.entriesForTopic(ctx, req.TopicID)
	if err != nil {
		return mailhtml.RenderedDocument{}, err
	}
	if req.TopicID > 0 && (!hasPosting || !posting.Hydrated || len(entries) == 0) && e.sdk() != nil {
		if _, hErr := e.HydrateTopic(ctx, req.TopicID, true); hErr == nil {
			if p2, ok2, _ := e.store.PostingByTopicID(ctx, req.TopicID); ok2 {
				posting = p2
			}
			if e2, eErr := e.entriesForTopic(ctx, req.TopicID); eErr == nil {
				entries = e2
			}
		} else if len(entries) == 0 && !hasPosting {
			return mailhtml.RenderedDocument{}, hErr
		}
	}

	subject := posting.Subject
	if subject == "" && len(entries) > 0 {
		subject = entries[0].Subject
	}
	labels, _ := e.GetThreadLabels(ctx, req.TopicID)

	return mailhtml.RenderThreadHTML(mailhtml.ThreadRenderRequest{
		TopicID:           req.TopicID,
		Subject:           subject,
		Entries:           entries,
		Labels:            labels,
		Palette:           req.Palette,
		AllowRemoteImages: req.AllowRemoteImages,
		AvatarBaseURL:     defaultAvatarBase,
		ExpandedEntryIDs:  req.ExpandedEntryIDs,
		ExpandedQuoteIDs:  req.ExpandedQuoteIDs,
	}), nil
}

// RenderFeedHTML renders The Feed newsletters HTML document from cached feedbox postings.
func (e *Engine) RenderFeedHTML(ctx context.Context, palette mailhtml.ThemeTokens, limit int, allowRemoteImages bool) (mailhtml.RenderedDocument, error) {
	if !e.identityVerified.Load() {
		return mailhtml.RenderedDocument{}, apierr.ErrAuth("verifying account identity")
	}
	if limit <= 0 {
		limit = 25
	}
	var totalCount int
	acct := e.accountArgs(ctx)
	feedWhere := `box_kind = 'feedbox' AND ` + matchAccount
	_ = e.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM postings WHERE `+feedWhere, acct...).Scan(&totalCount)

	postings, err := e.queryPostingRecords(ctx, `SELECT `+postingSelectCols+` FROM postings WHERE `+feedWhere+` ORDER BY active_at DESC, id DESC LIMIT ?`, append(acct, limit)...)
	if err != nil {
		return mailhtml.RenderedDocument{}, err
	}

	items := make([]mailhtml.FeedItemDTO, 0, len(postings))
	for _, p := range postings {
		var bodyHTML, bodyText, toList string
		if p.TopicID > 0 {
			_ = e.readDB.QueryRowContext(ctx, `
				SELECT body_html, body_text, to_list
				FROM entries
				WHERE topic_id = ?
				ORDER BY created_at DESC, id DESC
				LIMIT 1
			`, p.TopicID).Scan(&bodyHTML, &bodyText, &toList)
		}
		items = append(items, mailhtml.FeedItemDTO{
			Posting:  p,
			BodyHTML: bodyHTML,
			BodyText: bodyText,
			ToList:   toList,
		})
	}

	return mailhtml.RenderFeedHTML(mailhtml.FeedRenderRequest{
		Items:             items,
		TotalCount:        totalCount,
		Palette:           palette,
		AllowRemoteImages: allowRemoteImages,
		AvatarBaseURL:     defaultAvatarBase,
	}), nil
}

// ListScreener returns pending Screener clearances with sanitized plain-text excerpts,
// triggering bounded partial (complete=false) hydration for previews lacking entry bodies.
func (e *Engine) ListScreener(ctx context.Context, limit int) ([]ClearanceDTO, error) {
	if !e.identityVerified.Load() {
		return nil, apierr.ErrAuth("verifying account identity")
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := e.readDB.QueryContext(ctx, `
		SELECT id, account_id, topic_id, sender_name, sender_email, sender_avatar_url,
			sender_avatar_color, sender_avatar_path, subject, summary, created_at
		FROM clearances
		WHERE `+matchAccount+`
		ORDER BY created_at DESC, id DESC
		LIMIT ?
	`, append(e.accountArgs(ctx), limit)...)
	if err != nil {
		return nil, fmt.Errorf("query clearances: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type rowItem struct {
		rec store.ClearanceRecord
	}
	var raw []rowItem
	for rows.Next() {
		var c store.ClearanceRecord
		if scanErr := rows.Scan(
			&c.ID, &c.AccountID, &c.TopicID, &c.SenderName, &c.SenderEmail,
			&c.SenderAvatarURL, &c.SenderAvatarColor, &c.SenderAvatarPath,
			&c.Subject, &c.Summary, &c.CreatedAt,
		); scanErr != nil {
			return nil, scanErr
		}
		raw = append(raw, rowItem{rec: c})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]ClearanceDTO, 0, len(raw))
	hydratedPreviews := 0
	for _, item := range raw {
		c := item.rec
		var bodyText, bodyHTML string
		if c.TopicID > 0 {
			_ = e.readDB.QueryRowContext(ctx, `
				SELECT body_text, body_html
				FROM entries
				WHERE topic_id = ? AND has_body = 1
				ORDER BY created_at DESC, id DESC
				LIMIT 1
			`, c.TopicID).Scan(&bodyText, &bodyHTML)

			if bodyText == "" && bodyHTML == "" && e.sdk() != nil && hydratedPreviews < 5 {
				hydratedPreviews++
				if _, hErr := e.HydrateTopic(ctx, c.TopicID, false); hErr == nil {
					_ = e.readDB.QueryRowContext(ctx, `
						SELECT body_text, body_html
						FROM entries
						WHERE topic_id = ? AND has_body = 1
						ORDER BY created_at DESC, id DESC
						LIMIT 1
					`, c.TopicID).Scan(&bodyText, &bodyHTML)
				}
			}
		}

		rawSource := bodyText
		if rawSource == "" {
			rawSource = c.Summary
		}
		excerpt := mailhtml.ScreenerExcerpt(rawSource, 280)
		out = append(out, ClearanceDTO{
			ID:                c.ID,
			AccountID:         c.AccountID,
			TopicID:           c.TopicID,
			SenderName:        c.SenderName,
			SenderEmail:       c.SenderEmail,
			SenderAvatarPath:  c.SenderAvatarPath,
			SenderAvatarColor: mailhtml.ResolveAvatarColor(c.SenderAvatarColor, nonEmpty(c.SenderEmail, c.SenderName)),
			SenderInitials:    mailhtml.InitialsFor(c.SenderName, c.SenderEmail),
			Subject:           c.Subject,
			Summary:           c.Summary,
			ScreenerExcerpt:   excerpt,
			CreatedAt:         c.CreatedAt,
		})
	}
	return out, nil
}

// ListLabels returns labels from SDK navigation (persisting into SQLite folders)
// and merges/falls back to local SQLite folders (including offline-created temp labels).
func (e *Engine) ListLabels(ctx context.Context) ([]mailhtml.LabelDTO, error) {
	if !e.identityVerified.Load() {
		return nil, apierr.ErrAuth("verifying account identity")
	}

	localFolders, _ := e.store.Folders(ctx)
	mergeWithOffline := func(base []mailhtml.LabelDTO) []mailhtml.LabelDTO {
		seen := make(map[int64]bool, len(base))
		out := make([]mailhtml.LabelDTO, 0, len(base)+len(localFolders))
		for _, l := range base {
			seen[l.ID] = true
			out = append(out, l)
		}
		for _, f := range localFolders {
			if !seen[f.ID] && f.ID < 0 {
				out = append(out, mailhtml.LabelDTO{ID: f.ID, Name: f.Name})
			}
		}
		return out
	}

	e.cacheMu.Lock()
	startEpoch := e.cacheEpoch
	if len(e.labelsCache) > 0 && time.Since(e.labelsCachedAt) < directoryCacheTTL {
		cached := append([]mailhtml.LabelDTO(nil), e.labelsCache...)
		e.cacheMu.Unlock()
		return mergeWithOffline(cached), nil
	}
	e.cacheMu.Unlock()

	sdk := e.sdk()
	if sdk != nil {
		if listed, err := internalfolders.List(ctx, sdk); err == nil {
			out := make([]mailhtml.LabelDTO, len(listed))
			records := make([]store.FolderRecord, len(listed))
			for i, l := range listed {
				out[i] = mailhtml.LabelDTO{ID: l.ID, Name: l.Name}
				records[i] = store.FolderRecord{ID: l.ID, Name: l.Name}
			}
			if e.store != nil && len(records) > 0 {
				_ = e.store.UpsertFolders(ctx, records)
			}
			e.cacheMu.Lock()
			if e.cacheEpoch == startEpoch {
				e.labelsCache = append([]mailhtml.LabelDTO(nil), out...)
				e.labelsCachedAt = time.Now()
			}
			e.cacheMu.Unlock()
			return mergeWithOffline(out), nil
		}
	}

	// Offline fallback: return all folders from local SQLite folders table.
	out := make([]mailhtml.LabelDTO, 0, len(localFolders))
	for _, f := range localFolders {
		out = append(out, mailhtml.LabelDTO{ID: f.ID, Name: f.Name})
	}
	return out, nil
}

// ListLabelPostings returns paginated postings filed under folderID from SQLite.
func (e *Engine) ListLabelPostings(ctx context.Context, folderID int64, limit, offset int) (BoxListDTO, error) {
	if !e.identityVerified.Load() {
		return BoxListDTO{}, apierr.ErrAuth("verifying account identity")
	}
	if folderID == 0 {
		return BoxListDTO{}, apierr.ErrUsage("folder_id is required")
	}
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	out := BoxListDTO{BoxKind: fmt.Sprintf("label:%d", folderID), Items: []PostingDTO{}}
	acct := e.accountArgs(ctx)
	if err := e.readDB.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM posting_folders pf
		JOIN postings p ON p.id = pf.posting_id
		WHERE pf.folder_id = ? AND `+matchPostingAccount+`
	`, append([]any{folderID}, acct...)...).Scan(&out.TotalCount); err != nil {
		return out, err
	}
	items, err := e.queryPostings(ctx, `
		SELECT p.id, p.account_id, p.box_id, p.box_kind, p.topic_id, p.kind, p.subject, p.summary,
			p.sender_name, p.alternative_sender_name, p.sender_email, p.sender_contact_id, p.sender_avatar_url,
			p.sender_avatar_color, p.sender_avatar_path, p.seen, p.bubbled_up, p.bubble_up_at, p.bubble_up_surprise, p.active_at,
			p.created_at, p.entry_count, p.has_attachments, p.blocked_trackers, p.app_url, p.hydrated
		FROM posting_folders pf
		JOIN postings p ON p.id = pf.posting_id
		WHERE pf.folder_id = ? AND `+matchPostingAccount+`
		ORDER BY p.active_at DESC, p.id DESC
		LIMIT ? OFFSET ?
	`, append([]any{folderID}, append(acct, limit, offset)...)...)
	if err != nil {
		return out, err
	}
	out.Items = items
	return out, nil
}

// GetThreadLabels returns labels attached to topicID's posting.
func (e *Engine) GetThreadLabels(ctx context.Context, topicID int64) ([]mailhtml.LabelDTO, error) {
	if !e.identityVerified.Load() {
		return nil, apierr.ErrAuth("verifying account identity")
	}
	posting, ok, err := e.store.PostingByTopicID(ctx, topicID)
	if err != nil || !ok {
		return []mailhtml.LabelDTO{}, err
	}
	folderIDs, err := e.localPostingFolderIDs(ctx, posting.ID)
	if err != nil {
		return []mailhtml.LabelDTO{}, err
	}
	if len(folderIDs) == 0 {
		return []mailhtml.LabelDTO{}, nil
	}

	byID := make(map[int64]string)
	if localFolders, fErr := e.store.Folders(ctx); fErr == nil {
		for _, f := range localFolders {
			byID[f.ID] = f.Name
		}
	}
	missingName := false
	for _, fid := range folderIDs {
		if byID[fid] == "" {
			missingName = true
			break
		}
	}
	if missingName {
		if allLabels, lErr := e.ListLabels(ctx); lErr == nil {
			for _, lbl := range allLabels {
				if byID[lbl.ID] == "" {
					byID[lbl.ID] = lbl.Name
				}
			}
		}
	}

	out := make([]mailhtml.LabelDTO, 0, len(folderIDs))
	for _, fid := range folderIDs {
		name := byID[fid]
		if name == "" {
			name, _ = e.store.GetMeta(ctx, "folder_name:"+strconv.FormatInt(fid, 10))
		}
		if name == "" {
			name = strconv.FormatInt(fid, 10)
		}
		out = append(out, mailhtml.LabelDTO{ID: fid, Name: name})
	}
	return out, nil
}

// ListContacts searches the full HEY directory via SDK Q parameter when query is
// non-empty, using the TTL cache only for unfiltered listing, with SQLite fallback.
func (e *Engine) ListContacts(ctx context.Context, query string) ([]ContactDTO, error) {
	return e.SearchContacts(ctx, query, 0)
}

// SearchContacts pages through the HEY contacts directory up to limit (or all
// directory pages within a safe cap when limit <= 0), filtering by query.
func (e *Engine) SearchContacts(ctx context.Context, query string, limit int) ([]ContactDTO, error) {
	if !e.identityVerified.Load() {
		return nil, apierr.ErrAuth("verifying account identity")
	}
	trimmed := strings.TrimSpace(query)
	filter := strings.ToLower(trimmed)

	var base []ContactDTO
	e.cacheMu.Lock()
	startEpoch := e.cacheEpoch
	if filter == "" && len(e.contactsCache) > 0 && time.Since(e.contactsCachedAt) < directoryCacheTTL {
		base = append([]ContactDTO(nil), e.contactsCache...)
	}
	e.cacheMu.Unlock()

	if base == nil {
		if sdk := e.sdk(); sdk != nil {
			const maxContactPages = 20
			seen := make(map[int64]bool)
			collected := make([]ContactDTO, 0)
			matchedCount := 0
			allPagesLoaded := false

			for pageNum := 1; pageNum <= maxContactPages; pageNum++ {
				page := strconv.Itoa(pageNum)
				params := &generated.ListContactsParams{Page: &page}
				if trimmed != "" {
					params.Q = &trimmed
				}
				listed, err := sdk.Contacts().List(ctx, params)
				if err != nil {
					break
				}
				if listed == nil || len(*listed) == 0 {
					allPagesLoaded = true
					break
				}
				added := 0
				for _, c := range *listed {
					if c.Id > 0 && seen[c.Id] {
						continue
					}
					if c.Id > 0 {
						seen[c.Id] = true
					}
					added++
					dto := ContactDTO{
						ID:           c.Id,
						Name:         c.Name,
						EmailAddress: c.EmailAddress,
						AvatarColor:  mailhtml.ResolveAvatarColor(c.AvatarBackgroundColor, nonEmpty(c.EmailAddress, c.Name)),
						Initials:     mailhtml.InitialsFor(c.Name, c.EmailAddress),
					}
					collected = append(collected, dto)
					if filter == "" || strings.Contains(strings.ToLower(dto.Name), filter) || strings.Contains(strings.ToLower(dto.EmailAddress), filter) {
						matchedCount++
					}
				}
				if added == 0 {
					allPagesLoaded = true
					break
				}
				if limit > 0 && matchedCount >= limit {
					break
				}
			}

			if len(collected) > 0 {
				base = collected
				if e.store != nil {
					storeContacts := make([]store.ContactRecord, 0, len(collected))
					for _, dto := range collected {
						if dto.ID > 0 {
							storeContacts = append(storeContacts, store.ContactRecord{
								ID:                    dto.ID,
								Name:                  dto.Name,
								EmailAddress:          dto.EmailAddress,
								AvatarBackgroundColor: dto.AvatarColor,
								Initials:              dto.Initials,
							})
						}
					}
					_ = e.store.UpsertContacts(ctx, storeContacts)
				}
				if filter == "" && allPagesLoaded {
					e.cacheMu.Lock()
					if e.cacheEpoch == startEpoch {
						e.contactsCache = append([]ContactDTO(nil), base...)
						e.contactsCachedAt = time.Now()
					}
					e.cacheMu.Unlock()
				}
			}
		}
	}

	if len(base) == 0 {
		fbLimit := 200
		if limit > fbLimit {
			fbLimit = limit
		}
		base = e.localContactsFallback(ctx, filter, fbLimit)
	}
	var out []ContactDTO
	if filter == "" {
		out = base
	} else {
		out = make([]ContactDTO, 0, len(base))
		for _, c := range base {
			if strings.Contains(strings.ToLower(c.Name), filter) || strings.Contains(strings.ToLower(c.EmailAddress), filter) {
				out = append(out, c)
			}
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// SuggestContacts performs fast offline-first contact autocomplete from the local
// contacts table and postings history without blocking on network requests.
func (e *Engine) SuggestContacts(ctx context.Context, query string, limit int) ([]ContactDTO, error) {
	if !e.identityVerified.Load() {
		return nil, apierr.ErrAuth("verifying account identity")
	}
	if limit <= 0 {
		limit = 20
	}
	filter := strings.ToLower(strings.TrimSpace(query))
	return e.localContactsFallback(ctx, filter, limit), nil
}

// GetContactDetail returns a contact's profile, local/cached preferences, threads,
// and shared files. Works offline from SQLite and enriches from SDK if available.
func (e *Engine) GetContactDetail(ctx context.Context, contactID int64) (ContactDetailDTO, error) {
	if !e.identityVerified.Load() {
		return ContactDetailDTO{}, apierr.ErrAuth("verifying account identity")
	}
	if contactID <= 0 {
		return ContactDetailDTO{}, apierr.ErrUsage("invalid contact ID")
	}
	var cDTO ContactDTO
	var found bool
	if e.store != nil {
		if rec, ok, err := e.store.ContactByID(ctx, contactID); err == nil && ok {
			found = true
			cDTO = ContactDTO{
				ID:           rec.ID,
				Name:         rec.Name,
				EmailAddress: rec.EmailAddress,
				AvatarPath:   rec.AvatarPath,
				AvatarColor:  mailhtml.ResolveAvatarColor(rec.AvatarBackgroundColor, nonEmpty(rec.EmailAddress, rec.Name)),
				Initials:     nonEmpty(rec.Initials, mailhtml.InitialsFor(rec.Name, rec.EmailAddress)),
			}
		}
	}
	if !found {
		var name, email, avatarPath, avatarColor string
		if err := e.readDB.QueryRowContext(ctx, `
			SELECT sender_name, sender_email, sender_avatar_path, sender_avatar_color
			FROM postings WHERE sender_contact_id = ? LIMIT 1
		`, contactID).Scan(&name, &email, &avatarPath, &avatarColor); err == nil {
			found = true
			cDTO = ContactDTO{
				ID:           contactID,
				Name:         name,
				EmailAddress: email,
				AvatarPath:   avatarPath,
				AvatarColor:  mailhtml.ResolveAvatarColor(avatarColor, nonEmpty(email, name)),
				Initials:     mailhtml.InitialsFor(name, email),
			}
		}
	}
	if !found {
		if sdk := e.sdk(); sdk != nil {
			if c, err := sdk.Contacts().Get(ctx, contactID); err == nil && c != nil {
				found = true
				cDTO = ContactDTO{
					ID:           c.Id,
					Name:         c.Name,
					EmailAddress: c.EmailAddress,
					AvatarColor:  mailhtml.ResolveAvatarColor(c.AvatarBackgroundColor, nonEmpty(c.EmailAddress, c.Name)),
					Initials:     mailhtml.InitialsFor(c.Name, c.EmailAddress),
				}
				if e.store != nil {
					_ = e.store.UpsertContacts(ctx, []store.ContactRecord{{
						ID: c.Id, Name: c.Name, EmailAddress: c.EmailAddress,
						AvatarBackgroundColor: c.AvatarBackgroundColor, Initials: c.Initials,
					}})
				}
			}
		}
	}
	if !found {
		cDTO.ID = contactID
	}

	dest, _ := e.store.GetMeta(ctx, fmt.Sprintf("contact_delivery:%d", contactID))
	bundledStr, _ := e.store.GetMeta(ctx, fmt.Sprintf("contact_bundled:%d", contactID))
	noteHTML, _ := e.store.GetMeta(ctx, fmt.Sprintf("contact_note:%d", contactID))
	if noteHTML == "" {
		if sdk := e.sdk(); sdk != nil {
			if note, nErr := sdk.Contacts().Note(ctx, contactID); nErr == nil && note != nil {
				noteHTML = note.NoteHtml
			}
		}
	}

	var threads []PostingDTO
	if cDTO.EmailAddress != "" {
		targetEmail := strings.ToLower(strings.TrimSpace(cDTO.EmailAddress))
		likePat := "%" + targetEmail + "%"
		topicMap := make(map[int64]bool)
		if eRows, eErr := e.readDB.QueryContext(ctx, `
			SELECT topic_id, sender_email, to_list, cc_list
			FROM entries
			WHERE topic_id > 0
			  AND (lower(sender_email) = ? OR lower(to_list) LIKE ? OR lower(cc_list) LIKE ?)
		`, targetEmail, likePat, likePat); eErr == nil {
			defer func() { _ = eRows.Close() }()
			for eRows.Next() {
				var tid int64
				var sEmail, toList, ccList string
				if eRows.Scan(&tid, &sEmail, &toList, &ccList) == nil && tid > 0 {
					if strings.EqualFold(strings.TrimSpace(sEmail), targetEmail) ||
						headerContainsEmail(toList, targetEmail) ||
						headerContainsEmail(ccList, targetEmail) {
						topicMap[tid] = true
					}
				}
			}
		}

		var topicClause strings.Builder
		args := []any{contactID, targetEmail}
		if len(topicMap) > 0 {
			topicClause.WriteString(" OR topic_id IN (")
			first := true
			for tid := range topicMap {
				if !first {
					topicClause.WriteByte(',')
				}
				first = false
				topicClause.WriteByte('?')
				args = append(args, tid)
			}
			topicClause.WriteByte(')')
		}
		threads, _ = e.queryPostings(ctx, `
			SELECT `+postingSelectCols+` FROM postings
			WHERE (sender_contact_id = ? OR lower(sender_email) = ?`+topicClause.String()+`)
			  AND (box_kind <> 'sentbox' OR NOT EXISTS (SELECT 1 FROM postings p2 WHERE p2.topic_id = postings.topic_id AND p2.box_kind <> 'sentbox'))
			ORDER BY active_at DESC, id DESC LIMIT 100
		`, args...)
	} else {
		threads, _ = e.queryPostings(ctx, `
			SELECT `+postingSelectCols+` FROM postings
			WHERE sender_contact_id = ?
			  AND (box_kind <> 'sentbox' OR NOT EXISTS (SELECT 1 FROM postings p2 WHERE p2.topic_id = postings.topic_id AND p2.box_kind <> 'sentbox'))
			ORDER BY active_at DESC, id DESC LIMIT 100
		`, contactID)
	}
	if threads == nil {
		threads = []PostingDTO{}
	}

	var files []FileItemDTO
	if cDTO.EmailAddress != "" {
		files, _ = e.SearchFiles(ctx, cDTO.EmailAddress, 50)
	}
	if files == nil {
		files = []FileItemDTO{}
	}

	return ContactDetailDTO{
		Contact:     cDTO,
		Destination: dest,
		Bundled:     bundledStr == "1",
		NoteHTML:    noteHTML,
		NoteText:    htmlutil.ToText(noteHTML),
		Threads:     threads,
		Files:       files,
	}, nil
}

// ListCollections returns collections from SDK (caching in meta for offline fallback).
func (e *Engine) ListCollections(ctx context.Context) ([]CollectionDTO, error) {
	if !e.identityVerified.Load() {
		return nil, apierr.ErrAuth("verifying account identity")
	}
	if sdk := e.sdk(); sdk != nil {
		if listed, err := sdk.Collections().List(ctx); err == nil && listed != nil {
			out := make([]CollectionDTO, len(*listed))
			for i, c := range *listed {
				out[i] = CollectionDTO{ID: c.Id, Name: c.Name}
			}
			if e.store != nil {
				if raw, mErr := json.Marshal(out); mErr == nil {
					_ = e.store.SetMeta(ctx, "cached_collections", string(raw))
				}
			}
			return out, nil
		}
	}
	if e.store != nil {
		if raw, err := e.store.GetMeta(ctx, "cached_collections"); err == nil && raw != "" {
			var cached []CollectionDTO
			if json.Unmarshal([]byte(raw), &cached) == nil {
				return cached, nil
			}
		}
	}
	return []CollectionDTO{}, nil
}

// GetBundle returns a bundle posting's contained postings via SDK (with local fallback).
func (e *Engine) GetBundle(ctx context.Context, bundlePostingID int64) (BundleDTO, error) {
	if !e.identityVerified.Load() {
		return BundleDTO{}, apierr.ErrAuth("verifying account identity")
	}
	if bundlePostingID <= 0 {
		return BundleDTO{}, apierr.ErrUsage("invalid bundle posting ID")
	}
	var accID int64
	_ = e.readDB.QueryRowContext(ctx, `SELECT account_id FROM postings WHERE id = ? LIMIT 1`, bundlePostingID).Scan(&accID)
	client, err := e.syncer.ClientForAccount(ctx, accID)
	if err != nil {
		return BundleDTO{}, err
	}
	resp, err := client.Postings().BundleUnseenPage(ctx, bundlePostingID, "")
	if err != nil {
		return BundleDTO{}, apierr.FromSDK(err)
	}
	out := BundleDTO{
		BundlePostingID: bundlePostingID,
		Postings:        []PostingDTO{},
	}
	if resp != nil {
		out.Contact = ContactDTO{
			ID:           resp.Contact.Id,
			Name:         resp.Contact.Name,
			EmailAddress: resp.Contact.EmailAddress,
			AvatarColor:  mailhtml.ResolveAvatarColor(resp.Contact.AvatarBackgroundColor, nonEmpty(resp.Contact.EmailAddress, resp.Contact.Name)),
			Initials:     mailhtml.InitialsFor(resp.Contact.Name, resp.Contact.EmailAddress),
		}
		for _, p := range resp.Postings {
			rec := PostingToStoreRecord(p, p.BoxId, "", accID)
			out.Postings = append(out.Postings, postingRecordToDTO(rec))
		}
	}
	return out, nil
}

func (e *Engine) localContactsFallback(ctx context.Context, filter string, limit int) []ContactDTO {
	out := make([]ContactDTO, 0)
	seenEmail := make(map[string]bool)

	// 1. Check contacts table first.
	if e.store != nil {
		if recs, err := e.store.Contacts(ctx, filter, limit); err == nil {
			for _, rec := range recs {
				key := strings.ToLower(strings.TrimSpace(rec.EmailAddress))
				if key != "" {
					seenEmail[key] = true
				}
				out = append(out, ContactDTO{
					ID:           rec.ID,
					Name:         rec.Name,
					EmailAddress: rec.EmailAddress,
					AvatarPath:   rec.AvatarPath,
					AvatarColor:  mailhtml.ResolveAvatarColor(rec.AvatarBackgroundColor, nonEmpty(rec.EmailAddress, rec.Name)),
					Initials:     nonEmpty(rec.Initials, mailhtml.InitialsFor(rec.Name, rec.EmailAddress)),
				})
			}
		}
	}
	if len(out) >= limit {
		return out[:limit]
	}

	var query string
	var args []any
	if filter == "" {
		query = `
			SELECT sender_contact_id, sender_name, sender_email, MAX(sender_avatar_path), MAX(sender_avatar_color)
			FROM postings
			WHERE trim(sender_email) <> '' AND box_kind <> 'sentbox'
			GROUP BY lower(sender_email)
			ORDER BY MAX(active_at) DESC
			LIMIT ?
		`
		args = []any{limit}
	} else {
		like := "%" + escapeSQLiteLike(filter) + "%"
		query = `
			SELECT sender_contact_id, sender_name, sender_email, MAX(sender_avatar_path), MAX(sender_avatar_color)
			FROM postings
			WHERE trim(sender_email) <> '' AND box_kind <> 'sentbox'
			  AND (lower(sender_name) LIKE ? ESCAPE '\' OR lower(sender_email) LIKE ? ESCAPE '\')
			GROUP BY lower(sender_email)
			ORDER BY MAX(active_at) DESC
			LIMIT ?
		`
		args = []any{like, like, limit}
	}
	rows, err := e.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return out
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var c ContactDTO
		if scanErr := rows.Scan(&c.ID, &c.Name, &c.EmailAddress, &c.AvatarPath, &c.AvatarColor); scanErr != nil {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(c.EmailAddress))
		if key != "" && seenEmail[key] {
			continue
		}
		if key != "" {
			seenEmail[key] = true
		}
		c.AvatarColor = mailhtml.ResolveAvatarColor(c.AvatarColor, nonEmpty(c.EmailAddress, c.Name))
		c.Initials = mailhtml.InitialsFor(c.Name, c.EmailAddress)
		out = append(out, c)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// ListFiles returns extracted attachments across locally hydrated entries, newest first.
func (e *Engine) ListFiles(ctx context.Context, limit int) ([]FileItemDTO, error) {
	return e.SearchFiles(ctx, "", limit)
}

// SearchFiles returns extracted attachments matching query across locally hydrated entries,
// newest first, paging through candidate rows until limit matches are collected or candidates end.
func (e *Engine) SearchFiles(ctx context.Context, query string, limit int) ([]FileItemDTO, error) {
	if !e.identityVerified.Load() {
		return nil, apierr.ErrAuth("verifying account identity")
	}
	if limit <= 0 {
		limit = 200
	}
	filter := strings.ToLower(strings.TrimSpace(query))
	acct := e.accountArgs(ctx)
	batchSize := max(limit, 100)
	out := make([]FileItemDTO, 0)
	var cursorCreated string
	var cursorID int64
	hasCursor := false

	for len(out) < limit {
		var rowsQuery string
		var args []any
		if !hasCursor {
			rowsQuery = `
				SELECT e.id, e.topic_id, e.sender_name, e.alternative_sender_name, e.sender_email, e.subject, e.body_html, e.created_at,
					COALESCE((SELECT p.subject FROM postings p WHERE p.topic_id = e.topic_id ORDER BY p.active_at DESC LIMIT 1), e.subject)
				FROM entries e
				WHERE (e.body_html LIKE '%data-trix-attachment%' OR e.body_html LIKE '%action-text-attachment%')
					AND ` + matchEntryAccount + `
				ORDER BY e.created_at DESC, e.id DESC
				LIMIT ?
			`
			args = append(append([]any{}, acct...), batchSize)
		} else {
			rowsQuery = `
				SELECT e.id, e.topic_id, e.sender_name, e.alternative_sender_name, e.sender_email, e.subject, e.body_html, e.created_at,
					COALESCE((SELECT p.subject FROM postings p WHERE p.topic_id = e.topic_id ORDER BY p.active_at DESC LIMIT 1), e.subject)
				FROM entries e
				WHERE (e.body_html LIKE '%data-trix-attachment%' OR e.body_html LIKE '%action-text-attachment%')
					AND (e.created_at < ? OR (e.created_at = ? AND e.id < ?))
					AND ` + matchEntryAccount + `
				ORDER BY e.created_at DESC, e.id DESC
				LIMIT ?
			`
			args = append([]any{cursorCreated, cursorCreated, cursorID}, append(acct, batchSize)...)
		}

		rows, err := e.readDB.QueryContext(ctx, rowsQuery, args...)
		if err != nil {
			return nil, fmt.Errorf("query files: %w", err)
		}

		scanned := 0
		for rows.Next() {
			scanned++
			var entryID, topicID int64
			var senderName, altSenderName, senderEmail, entrySubj, bodyHTML, createdAt, postingSubj string
			if scanErr := rows.Scan(&entryID, &topicID, &senderName, &altSenderName, &senderEmail, &entrySubj, &bodyHTML, &createdAt, &postingSubj); scanErr != nil {
				_ = rows.Close()
				return nil, scanErr
			}
			cursorCreated = createdAt
			cursorID = entryID
			hasCursor = true

			displaySender := nonEmpty(strings.TrimSpace(altSenderName), senderName)
			subj := postingSubj
			if subj == "" {
				subj = entrySubj
			}
			for _, att := range mailhtml.ExtractAttachments(entryID, bodyHTML) {
				if filter != "" &&
					!strings.Contains(strings.ToLower(att.Filename), filter) &&
					!strings.Contains(strings.ToLower(att.ContentType), filter) &&
					!strings.Contains(strings.ToLower(subj), filter) &&
					!strings.Contains(strings.ToLower(displaySender), filter) &&
					!strings.Contains(strings.ToLower(senderName), filter) &&
					!strings.Contains(strings.ToLower(senderEmail), filter) {
					continue
				}
				out = append(out, FileItemDTO{
					AttachmentDTO: att,
					TopicID:       topicID,
					Subject:       subj,
					SenderName:    displaySender,
					SenderEmail:   senderEmail,
					CreatedAt:     createdAt,
				})
				if len(out) >= limit {
					_ = rows.Close()
					return out, nil
				}
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
		if scanned < batchSize {
			break
		}
	}
	return out, nil
}

func (e *Engine) entriesForTopic(ctx context.Context, topicID int64) ([]store.EntryRecord, error) {
	rows, err := e.readDB.QueryContext(ctx, `
		SELECT id, topic_id, account_id, kind, sender_name, alternative_sender_name, sender_email,
			sender_avatar_url, sender_avatar_color, sender_avatar_path,
			to_list, cc_list, subject, body_html, body_text, created_at, has_body
		FROM entries
		WHERE topic_id = ?
		ORDER BY created_at ASC, id ASC
	`, topicID)
	if err != nil {
		return nil, fmt.Errorf("query entries: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []store.EntryRecord
	for rows.Next() {
		var r store.EntryRecord
		var hasBody int
		if scanErr := rows.Scan(
			&r.ID, &r.TopicID, &r.AccountID, &r.Kind, &r.SenderName, &r.AlternativeSenderName, &r.SenderEmail,
			&r.SenderAvatarURL, &r.SenderAvatarColor, &r.SenderAvatarPath,
			&r.ToList, &r.CCList, &r.Subject, &r.BodyHTML, &r.BodyText, &r.CreatedAt, &hasBody,
		); scanErr != nil {
			return nil, scanErr
		}
		r.HasBody = hasBody != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

func (e *Engine) queryPostings(ctx context.Context, query string, args ...any) ([]PostingDTO, error) {
	recs, err := e.queryPostingRecords(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	out := make([]PostingDTO, len(recs))
	for i, r := range recs {
		out[i] = postingRecordToDTO(r)
	}
	return out, nil
}

func (e *Engine) queryPostingRecords(ctx context.Context, query string, args ...any) ([]store.PostingRecord, error) {
	rows, err := e.readDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []store.PostingRecord
	for rows.Next() {
		var p store.PostingRecord
		var seen, bubbled, bubbleSurprise, hasAtt, blocked, hydrated int
		if scanErr := rows.Scan(
			&p.ID, &p.AccountID, &p.BoxID, &p.BoxKind, &p.TopicID, &p.Kind, &p.Subject, &p.Summary,
			&p.SenderName, &p.AlternativeSenderName, &p.SenderEmail, &p.SenderContactID, &p.SenderAvatarURL,
			&p.SenderAvatarColor, &p.SenderAvatarPath, &seen, &bubbled, &p.BubbleUpAt, &bubbleSurprise, &p.ActiveAt,
			&p.CreatedAt, &p.EntryCount, &hasAtt, &blocked, &p.AppURL, &hydrated,
		); scanErr != nil {
			return nil, scanErr
		}
		p.Seen = seen != 0
		p.BubbledUp = bubbled != 0
		p.BubbleUpSurprise = bubbleSurprise != 0
		p.HasAttachments = hasAtt != 0
		p.BlockedTrackers = blocked != 0
		p.Hydrated = hydrated != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

func postingRecordToDTO(p store.PostingRecord) PostingDTO {
	key := nonEmpty(p.SenderEmail, p.SenderName)
	initialsName := p.DisplaySenderName()
	if p.BoxKind == store.BoxKindSent {
		if first, _, ok := strings.Cut(initialsName, ","); ok {
			initialsName = strings.TrimSpace(first)
		}
	}
	return PostingDTO{
		ID:                    p.ID,
		AccountID:             p.AccountID,
		BoxID:                 p.BoxID,
		BoxKind:               p.BoxKind,
		TopicID:               p.TopicID,
		Kind:                  p.Kind,
		Subject:               p.Subject,
		Summary:               p.Summary,
		SenderName:            p.SenderName,
		AlternativeSenderName: p.AlternativeSenderName,
		SenderEmail:           p.SenderEmail,
		SenderContactID:       p.SenderContactID,
		SenderAvatarPath:      p.SenderAvatarPath,
		SenderAvatarColor:     mailhtml.ResolveAvatarColor(p.SenderAvatarColor, key),
		SenderInitials:        mailhtml.InitialsFor(initialsName, p.SenderEmail),
		Seen:                  p.Seen,
		BubbledUp:             p.BubbledUp,
		BubbleUpAt:            p.BubbleUpAt,
		BubbleUpSurprise:      p.BubbleUpSurprise,
		ActiveAt:              p.ActiveAt,
		CreatedAt:             p.CreatedAt,
		EntryCount:            p.EntryCount,
		HasAttachments:        p.HasAttachments,
		BlockedTrackers:       p.BlockedTrackers,
		AppURL:                p.AppURL,
		Hydrated:              p.Hydrated,
	}
}

func entryRecordToDTO(e store.EntryRecord) EntryDTO {
	key := nonEmpty(e.SenderEmail, e.SenderName)
	return EntryDTO{
		ID:                    e.ID,
		TopicID:               e.TopicID,
		AccountID:             e.AccountID,
		Kind:                  e.Kind,
		SenderName:            e.SenderName,
		AlternativeSenderName: e.AlternativeSenderName,
		SenderEmail:           e.SenderEmail,
		SenderAvatarPath:      e.SenderAvatarPath,
		SenderAvatarColor:     mailhtml.ResolveAvatarColor(e.SenderAvatarColor, key),
		SenderInitials:        mailhtml.InitialsFor(e.DisplaySenderName(), e.SenderEmail),
		ToList:                e.ToList,
		CCList:                e.CCList,
		Subject:               e.Subject,
		BodyHTML:              e.BodyHTML,
		BodyText:              e.BodyText,
		CreatedAt:             e.CreatedAt,
		HasBody:               e.HasBody,
	}
}

func canonicalBoxKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "imbox":
		return "imbox"
	case "feed", "feedbox", "the feed":
		return "feedbox"
	case "trail", "papertrail", "trailbox", "paper trail":
		return "trailbox"
	case "later", "replylater", "reply_later", "laterbox", "reply later":
		return "laterbox"
	case "aside", "setaside", "set_aside", "asidebox", "set aside":
		return "asidebox"
	case "bubble", "bubbleup", "bubble_up", "bubblebox", "bubble up":
		return "bubblebox"
	case "sent", "sentbox", "sent mail":
		return store.BoxKindSent
	default:
		return ""
	}
}

func sanitizeFTSQuery(raw string) string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, `"`+strings.ReplaceAll(cur.String(), `"`, `""`)+`"*`)
			cur.Reset()
		}
	}
	for _, r := range raw {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return strings.Join(tokens, " ")
}

func escapeSQLiteLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func nonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func headerContainsEmail(header, targetEmail string) bool {
	target := strings.ToLower(strings.TrimSpace(targetEmail))
	if target == "" || strings.TrimSpace(header) == "" {
		return false
	}
	for _, addr := range extractHeaderEmails(header) {
		if strings.EqualFold(addr, target) {
			return true
		}
	}
	return false
}

func extractHeaderEmails(header string) []string {
	header = strings.TrimSpace(header)
	if header == "" {
		return nil
	}
	if parsed, err := stdmail.ParseAddressList(header); err == nil {
		out := make([]string, 0, len(parsed))
		for _, a := range parsed {
			if addr := strings.TrimSpace(a.Address); addr != "" {
				out = append(out, strings.ToLower(addr))
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	parts := strings.FieldsFunc(header, func(r rune) bool {
		return r == ',' || r == ';'
	})
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if a, err := stdmail.ParseAddress(part); err == nil && strings.TrimSpace(a.Address) != "" {
			out = append(out, strings.ToLower(strings.TrimSpace(a.Address)))
			continue
		}
		if start := strings.LastIndex(part, "<"); start >= 0 {
			if end := strings.Index(part[start+1:], ">"); end >= 0 {
				part = part[start+1 : start+1+end]
			}
		}
		part = strings.ToLower(strings.TrimSpace(part))
		if strings.Contains(part, "@") {
			out = append(out, part)
		}
	}
	return out
}
