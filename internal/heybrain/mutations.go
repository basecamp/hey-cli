package heybrain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	stdhtml "html"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	attachmentfiles "github.com/basecamp/hey-cli/internal/attachments"
	internalfolders "github.com/basecamp/hey-cli/internal/folders"
	"github.com/basecamp/hey-cli/internal/htmlutil"
	"github.com/basecamp/hey-cli/internal/mail"
	"github.com/basecamp/hey-cli/internal/mailhtml"
	"github.com/basecamp/hey-cli/internal/store"
)

// MarkSeen marks postingIDs seen or unseen on HEY and writes through to SQLite.
func (e *Engine) MarkSeen(ctx context.Context, postingIDs []int64, seen bool) error {
	if len(postingIDs) == 0 {
		return nil
	}
	client, err := e.clientForPostings(ctx, postingIDs)
	if err != nil {
		return err
	}
	if seen {
		if err := client.Postings().MarkSeen(ctx, postingIDs); err != nil {
			return apierr.FromSDK(err)
		}
		if err := e.store.MarkSeen(ctx, postingIDs); err != nil {
			return err
		}
	} else {
		if err := client.Postings().MarkUnseen(ctx, postingIDs); err != nil {
			return apierr.FromSDK(err)
		}
		if err := e.store.MarkUnseen(ctx, postingIDs); err != nil {
			return err
		}
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", Reason: "mark_seen"}, true)
	return nil
}

// MovePostings moves postingIDs to targetBoxKind (imbox, laterbox, asidebox, feedbox, trailbox).
func (e *Engine) MovePostings(ctx context.Context, postingIDs []int64, targetBoxKind string) error {
	if len(postingIDs) == 0 {
		return nil
	}
	canonical := canonicalBoxKind(targetBoxKind)
	if canonical == "" || canonical == "bubblebox" || canonical == store.BoxKindSent {
		return apierr.ErrUsage("invalid move destination box: " + targetBoxKind)
	}
	client, err := e.clientForPostings(ctx, postingIDs)
	if err != nil {
		return err
	}
	boxID, err := e.resolveBoxID(ctx, client, postingIDs[0], canonical)
	if err != nil {
		return err
	}
	if err := client.Postings().Move(ctx, boxID, postingIDs...); err != nil {
		return apierr.FromSDK(err)
	}
	if err := e.store.MovePostings(ctx, postingIDs, boxID, canonical); err != nil {
		return err
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", BoxKind: canonical, Reason: "move"}, true)
	return nil
}

// TrashPostings moves postingIDs to Trash on HEY and removes them from SQLite.
func (e *Engine) TrashPostings(ctx context.Context, postingIDs []int64) error {
	if len(postingIDs) == 0 {
		return nil
	}
	client, err := e.clientForPostings(ctx, postingIDs)
	if err != nil {
		return err
	}
	if err := client.Postings().MoveToTrash(ctx, postingIDs...); err != nil {
		return apierr.FromSDK(err)
	}
	if err := e.store.DeletePostings(ctx, postingIDs); err != nil {
		return err
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", Reason: "trash"}, true)
	return nil
}

func (e *Engine) bubbleUpFirstWeekDay(ctx context.Context) time.Weekday {
	if e != nil && e.store != nil {
		if rawDay, err := e.store.GetMeta(ctx, "user_first_week_day"); err == nil && rawDay != "" {
			if n, pErr := strconv.Atoi(rawDay); pErr == nil && n >= int(time.Sunday) && n <= int(time.Saturday) {
				return time.Weekday(n)
			}
		}
	}
	return time.Sunday
}

func bubbleUpAtForSlot(now time.Time, slot, onDate string, firstWeekDay time.Weekday) (string, error) {
	utc := now.UTC()
	dayStart := time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
	switch strings.ToLower(strings.TrimSpace(slot)) {
	case "now":
		return "", nil
	case "later_today":
		return dayStart.Add(18 * time.Hour).Format(time.RFC3339), nil
	case "tomorrow":
		return dayStart.AddDate(0, 0, 1).Add(8 * time.Hour).Format(time.RFC3339), nil
	case "weekend":
		daysUntilSat := (int(time.Saturday) - int(utc.Weekday()) + 7) % 7
		if daysUntilSat == 0 {
			daysUntilSat = 7
		}
		return dayStart.AddDate(0, 0, daysUntilSat).Add(8 * time.Hour).Format(time.RFC3339), nil
	case "next_week":
		daysSinceWeekStart := (int(utc.Weekday()) - int(firstWeekDay) + 7) % 7
		daysUntilNextWeek := 7 - daysSinceWeekStart
		return dayStart.AddDate(0, 0, daysUntilNextWeek).Add(8 * time.Hour).Format(time.RFC3339), nil
	case "on_date":
		parsed, err := time.Parse("2006-01-02", strings.TrimSpace(onDate))
		if err != nil {
			return "", apierr.ErrUsage("invalid bubble_on date (expected YYYY-MM-DD)")
		}
		if parsed.Format("2006-01-02") == dayStart.Format("2006-01-02") {
			return dayStart.Add(18 * time.Hour).Format(time.RFC3339), nil
		}
		return time.Date(parsed.Year(), parsed.Month(), parsed.Day(), 8, 0, 0, 0, time.UTC).Format(time.RFC3339), nil
	default:
		return "", apierr.ErrUsage("unknown bubble_up slot: " + slot)
	}
}

func (e *Engine) BubbleUp(ctx context.Context, postingIDs []int64, slot string, onDate string) error {
	if len(postingIDs) == 0 {
		return nil
	}
	normalizedSlot := strings.ToLower(strings.TrimSpace(slot))
	now := time.Now().UTC()
	scheduledAt, err := bubbleUpAtForSlot(now, normalizedSlot, onDate, e.bubbleUpFirstWeekDay(ctx))
	if err != nil {
		return err
	}
	client, err := e.clientForPostings(ctx, postingIDs)
	if err != nil {
		return err
	}

	boxKind := "bubblebox"
	switch normalizedSlot {
	case "now":
		if err := client.Postings().BubbleUpNow(ctx, postingIDs...); err != nil {
			return apierr.FromSDK(err)
		}
		if err := e.store.SetBubble(ctx, postingIDs, true); err != nil {
			return err
		}
		boxKind = "imbox"
	case "later_today":
		if err := client.Postings().ScheduleBubbleUpFor(ctx, hey.BubbleUpLaterToday, postingIDs...); err != nil {
			return apierr.FromSDK(err)
		}
		if err := e.store.ScheduleBubble(ctx, postingIDs, scheduledAt); err != nil {
			return err
		}
	case "tomorrow":
		if err := client.Postings().ScheduleBubbleUpFor(ctx, hey.BubbleUpTomorrow, postingIDs...); err != nil {
			return apierr.FromSDK(err)
		}
		if err := e.store.ScheduleBubble(ctx, postingIDs, scheduledAt); err != nil {
			return err
		}
	case "weekend":
		if err := client.Postings().ScheduleBubbleUpFor(ctx, hey.BubbleUpThisWeekend, postingIDs...); err != nil {
			return apierr.FromSDK(err)
		}
		if err := e.store.ScheduleBubble(ctx, postingIDs, scheduledAt); err != nil {
			return err
		}
	case "next_week":
		if err := client.Postings().ScheduleBubbleUpFor(ctx, hey.BubbleUpNextWeek, postingIDs...); err != nil {
			return apierr.FromSDK(err)
		}
		if err := e.store.ScheduleBubble(ctx, postingIDs, scheduledAt); err != nil {
			return err
		}
	case "on_date":
		dateStr := strings.TrimSpace(onDate)
		if dateStr == now.Format("2006-01-02") {
			if err := client.Postings().ScheduleBubbleUpFor(ctx, hey.BubbleUpLaterToday, postingIDs...); err != nil {
				return apierr.FromSDK(err)
			}
		} else {
			if err := client.Postings().ScheduleBubbleUp(ctx, dateStr, postingIDs...); err != nil {
				return apierr.FromSDK(err)
			}
		}
		if err := e.store.ScheduleBubble(ctx, postingIDs, scheduledAt); err != nil {
			return err
		}
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", BoxKind: boxKind, Reason: "bubble_up"}, true)
	return nil
}

// PopBubble cancels bubble-up on postingIDs and writes through to SQLite.
func (e *Engine) PopBubble(ctx context.Context, postingIDs []int64) error {
	if len(postingIDs) == 0 {
		return nil
	}
	client, err := e.clientForPostings(ctx, postingIDs)
	if err != nil {
		return err
	}
	if err := client.Postings().CancelBubbleUp(ctx, postingIDs...); err != nil {
		return apierr.FromSDK(err)
	}
	if err := e.store.SetBubble(ctx, postingIDs, false); err != nil {
		return err
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", BoxKind: "imbox", Reason: "bubble_pop"}, true)
	return nil
}

// ScreenSender approves or denies a Screener clearance, routing approved senders
// optionally to imbox, feedbox, or trailbox.
func (e *Engine) ScreenSender(ctx context.Context, clearanceID int64, decision string, targetBoxKind string) error {
	if clearanceID <= 0 {
		return apierr.ErrUsage("invalid clearance ID")
	}
	var status string
	switch strings.ToLower(strings.TrimSpace(decision)) {
	case "approved", "approve", "yes", "in":
		status = hey.ClearanceApproved
	case "denied", "deny", "no", "out":
		status = hey.ClearanceDenied
	default:
		return apierr.ErrUsage("invalid screener decision: " + decision)
	}

	var accID int64
	_ = e.readDB.QueryRowContext(ctx, `SELECT account_id FROM clearances WHERE id = ? LIMIT 1`, clearanceID).Scan(&accID)
	client, err := e.syncer.ClientForAccount(ctx, accID)
	if err != nil {
		return err
	}

	var opts hey.ScreenOptions
	if status == hey.ClearanceApproved && strings.TrimSpace(targetBoxKind) != "" {
		canonical := canonicalBoxKind(targetBoxKind)
		if canonical == "" || canonical == store.BoxKindSent {
			return apierr.ErrUsage("invalid screener destination box: " + targetBoxKind)
		}
		boxID, bErr := e.resolveBoxIDForAccount(ctx, client, accID, canonical)
		if bErr != nil {
			return bErr
		}
		opts.DesignationBoxID = boxID
	}

	if _, err := client.Clearances().Screen(ctx, clearanceID, status, opts); err != nil {
		return apierr.FromSDK(err)
	}
	if err := e.store.DeleteClearances(ctx, []int64{clearanceID}); err != nil {
		return err
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", Reason: "screener"}, true)
	return nil
}

// AddLabel files postingID under folderID and records the label in SQLite.
func (e *Engine) AddLabel(ctx context.Context, postingID, folderID int64) error {
	if postingID <= 0 || folderID <= 0 {
		return apierr.ErrUsage("posting_id and folder_id are required")
	}
	client, err := e.clientForPostings(ctx, []int64{postingID})
	if err != nil {
		return err
	}
	if err := client.Postings().File(ctx, folderID, postingID); err != nil {
		return apierr.FromSDK(err)
	}
	if err := e.addLocalPostingFolder(ctx, postingID, folderID); err != nil {
		return err
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", Reason: "label_add"}, true)
	return nil
}

// RemoveLabel removes folderID (or 0 for all labels) from postingID.
func (e *Engine) RemoveLabel(ctx context.Context, postingID, folderID int64) error {
	if postingID <= 0 || folderID < 0 {
		return apierr.ErrUsage("invalid posting_id or folder_id")
	}
	client, err := e.clientForPostings(ctx, []int64{postingID})
	if err != nil {
		return err
	}
	if err := client.Postings().Unfile(ctx, folderID, postingID); err != nil {
		return apierr.FromSDK(err)
	}
	if err := e.removeLocalPostingFolder(ctx, postingID, folderID); err != nil {
		return err
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", Reason: "label_remove"}, true)
	return nil
}

// CreateLabel creates a new label on HEY, files postingID under it, and refreshes cached labels.
func (e *Engine) CreateLabel(ctx context.Context, name string, postingID int64) error {
	name = strings.TrimSpace(name)
	if name == "" || postingID <= 0 {
		return apierr.ErrUsage("label name and posting_id are required")
	}
	client, err := e.clientForPostings(ctx, []int64{postingID})
	if err != nil {
		return err
	}
	if err := client.Postings().CreateFolder(ctx, name, postingID); err != nil {
		return apierr.FromSDK(err)
	}
	e.clearDirectoryCaches()
	if listed, lErr := internalfolders.List(ctx, client); lErr == nil && len(listed) > 0 {
		records := make([]store.FolderRecord, 0, len(listed))
		var createdID int64
		for _, f := range listed {
			records = append(records, store.FolderRecord{ID: f.ID, Name: f.Name})
			if strings.EqualFold(f.Name, name) {
				createdID = f.ID
			}
		}
		if e.store != nil {
			_ = e.store.UpsertFolders(ctx, records)
		}
		if createdID > 0 {
			_ = e.addLocalPostingFolder(ctx, postingID, createdID)
		}
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", Reason: "label_create"}, true)
	return nil
}

// RenameThread renames a topic on HEY and updates the local store.
func (e *Engine) RenameThread(ctx context.Context, topicID int64, name string) error {
	name = strings.TrimSpace(name)
	if topicID <= 0 || name == "" {
		return apierr.ErrUsage("topic_id and name are required")
	}
	sdk := e.sdk()
	if sdk == nil {
		return errors.New("SDK client is not initialized")
	}
	if err := sdk.Topics().Rename(ctx, topicID, name); err != nil {
		return apierr.FromSDK(err)
	}
	_ = e.InvalidateTopic(ctx, topicID, name)
	e.scheduleNotify(ChangeEvent{Kind: "mutation", TopicID: topicID, Reason: "rename"}, true)
	return nil
}

// CommentThread adds an internal comment to topicID on HEY and invalidates local topic hydration.
func (e *Engine) CommentThread(ctx context.Context, topicID int64, markdown, rawHTML string) error {
	if topicID <= 0 {
		return apierr.ErrUsage("topic_id is required")
	}
	content := strings.TrimSpace(rawHTML)
	if content == "" && strings.TrimSpace(markdown) != "" {
		content = htmlutil.FromMarkdown(strings.TrimSpace(markdown))
	}
	if content == "" {
		return apierr.ErrUsage("comment body is required")
	}
	var accID int64
	if e.readDB != nil {
		_ = e.readDB.QueryRowContext(ctx, `SELECT account_id FROM postings WHERE topic_id = ? LIMIT 1`, topicID).Scan(&accID)
	}
	client, err := e.syncer.ClientForAccount(ctx, accID)
	if err != nil {
		return err
	}
	if _, err := client.Topics().CreateComment(ctx, topicID, content); err != nil {
		return apierr.FromSDK(err)
	}
	_ = e.InvalidateTopic(ctx, topicID, "")
	e.scheduleNotify(ChangeEvent{Kind: "mutation", TopicID: topicID, Reason: "comment"}, true)
	return nil
}

// IgnorePostings mutes or unmutes postingIDs on HEY.
func (e *Engine) IgnorePostings(ctx context.Context, postingIDs []int64, ignore bool) error {
	if len(postingIDs) == 0 {
		return apierr.ErrUsage("posting_id is required")
	}
	client, err := e.clientForPostings(ctx, postingIDs)
	if err != nil {
		return err
	}
	if ignore {
		if err := client.Postings().Mute(ctx, postingIDs...); err != nil {
			return apierr.FromSDK(err)
		}
		_ = e.store.MarkSeen(ctx, postingIDs)
	} else {
		if err := client.Postings().Unmute(ctx, postingIDs...); err != nil {
			return apierr.FromSDK(err)
		}
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", Reason: "ignore"}, true)
	return nil
}

// AddToCollection adds topicID to collectionID.
func (e *Engine) AddToCollection(ctx context.Context, topicID, collectionID int64) error {
	if topicID <= 0 || collectionID <= 0 {
		return apierr.ErrUsage("topic_id and collection_id are required")
	}
	sdk := e.sdk()
	if sdk == nil {
		return errors.New("SDK client is not initialized")
	}
	if err := sdk.Collections().AddTopic(ctx, collectionID, topicID); err != nil {
		return apierr.FromSDK(err)
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", TopicID: topicID, Reason: "collection_add"}, true)
	return nil
}

// RemoveFromCollection removes topicID from collectionID.
func (e *Engine) RemoveFromCollection(ctx context.Context, topicID, collectionID int64) error {
	if topicID <= 0 || collectionID <= 0 {
		return apierr.ErrUsage("topic_id and collection_id are required")
	}
	sdk := e.sdk()
	if sdk == nil {
		return errors.New("SDK client is not initialized")
	}
	if err := sdk.Collections().RemoveTopic(ctx, collectionID, topicID); err != nil {
		return apierr.FromSDK(err)
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", TopicID: topicID, Reason: "collection_remove"}, true)
	return nil
}

// UpdateContact updates a contact's name, primary email, or comma-separated aliases on HEY
// and syncs the updated record into the local contacts table.
func (e *Engine) UpdateContact(ctx context.Context, contactID int64, name, email, aliasesCSV string) error {
	if contactID <= 0 {
		return apierr.ErrUsage("invalid contact ID")
	}
	sdk := e.sdk()
	if sdk == nil {
		return apierr.ErrNetwork(errors.New("SDK client is not initialized"))
	}
	params := hey.ContactParams{
		Name:         strings.TrimSpace(name),
		EmailAddress: strings.TrimSpace(email),
	}
	if strings.TrimSpace(aliasesCSV) != "" {
		parts := strings.Split(aliasesCSV, ",")
		aliases := make([]string, 0, len(parts))
		seen := make(map[string]bool)
		for _, part := range parts {
			a := strings.TrimSpace(part)
			if a == "" {
				continue
			}
			lower := strings.ToLower(a)
			if !seen[lower] {
				seen[lower] = true
				aliases = append(aliases, a)
			}
		}
		params.AliasEmailAddresses = aliases
	}
	if params.Name == "" && params.EmailAddress == "" && params.AliasEmailAddresses == nil {
		return apierr.ErrUsage("provide name, email, or aliases to update")
	}

	contact, err := sdk.Contacts().Update(ctx, contactID, params)
	if err != nil {
		return apierr.FromSDK(err)
	}
	if contact != nil && e.store != nil {
		_ = e.store.UpsertContacts(ctx, []store.ContactRecord{{
			ID:                    contact.Id,
			AccountID:             contact.AccountId,
			Name:                  contact.Name,
			EmailAddress:          contact.EmailAddress,
			AvatarURL:             contact.AvatarUrl,
			AvatarBackgroundColor: contact.AvatarBackgroundColor,
		}})
	}
	e.clearDirectoryCaches()
	e.scheduleNotify(ChangeEvent{Kind: "mutation", Reason: "contact_update"}, true)
	return nil
}

// ReplyPrefill resolves the reply envelope for topicID using HEY's server prefill
// with local SQLite message fallback when offline.
func (e *Engine) ReplyPrefill(ctx context.Context, topicID int64) (ReplyPrefillDTO, error) {
	if topicID <= 0 {
		return ReplyPrefillDTO{}, apierr.ErrUsage("invalid topic ID")
	}
	topic, client, err := e.topicAndClient(ctx, topicID)
	if err != nil {
		if localDTO, ok := e.replyPrefillLocal(ctx, topicID); ok {
			return localDTO, nil
		}
		return ReplyPrefillDTO{}, err
	}
	entry, err := mail.ReplyTarget(ctx, client, topic)
	if err != nil {
		if localDTO, ok := e.replyPrefillLocal(ctx, topicID); ok {
			return localDTO, nil
		}
		return ReplyPrefillDTO{}, apierr.FromSDK(err)
	}

	dto := ReplyPrefillDTO{
		TopicID:   topicID,
		EntryID:   entry.Id,
		AccountID: topic.AccountId,
		To:        []string{},
		CC:        []string{},
		BCC:       []string{},
	}

	prefill, ok := mail.ReplyPrefillFromServer(ctx, client, entry.Id)
	dto.Subject = prefill.Subject
	dto.ActingSenderID = prefill.ActingSenderID
	dto.From = prefill.Sender
	if ok {
		dto.To = nonNilStrs(prefill.Addressed.To)
		dto.CC = nonNilStrs(prefill.Addressed.CC)
		dto.BCC = nonNilStrs(prefill.Addressed.BCC)
		if len(dto.To)+len(dto.CC)+len(dto.BCC) > 0 {
			return dto, nil
		}
	}

	msg, mErr := client.Messages().Get(ctx, entry.Id)
	if mErr != nil {
		if localDTO, localOK := e.replyPrefillLocal(ctx, topicID); localOK {
			return localDTO, nil
		}
		return ReplyPrefillDTO{}, apierr.FromSDK(mErr)
	}
	if msg != nil {
		if dto.Subject == "" {
			dto.Subject = deriveReplySubject(nonEmpty(msg.Subject, nonEmpty(entry.Subject, topic.Name)))
		}
		rec := mail.ReplyRecipientsFor(*msg)
		dto.To = nonNilStrs(rec.To)
		dto.CC = nonNilStrs(rec.CC)
		dto.BCC = nonNilStrs(rec.BCC)
	}
	return dto, nil
}

func (e *Engine) replyPrefillLocal(ctx context.Context, topicID int64) (ReplyPrefillDTO, bool) {
	if e == nil || e.readDB == nil || e.store == nil {
		return ReplyPrefillDTO{}, false
	}
	p, foundPosting, err := e.store.PostingByTopicID(ctx, topicID)
	if err != nil && !foundPosting {
		return ReplyPrefillDTO{}, false
	}

	status, _ := e.AuthStatus(ctx)
	selfEmail := strings.ToLower(strings.TrimSpace(status.UserEmail))

	var (
		latestEntryID int64
		latestSubject string
		chosenTo      string
		fallbackTo    string
		fallbackCC    []string
	)
	rows, qErr := e.readDB.QueryContext(ctx, `
		SELECT id, sender_email, to_list, cc_list, subject
		FROM entries
		WHERE topic_id = ?
		ORDER BY created_at DESC, id DESC
	`, topicID)
	if qErr == nil {
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var eid int64
			var sEmail, toList, ccList, subj string
			if rows.Scan(&eid, &sEmail, &toList, &ccList, &subj) != nil {
				continue
			}
			if latestEntryID == 0 {
				latestEntryID = eid
			}
			if latestSubject == "" && strings.TrimSpace(subj) != "" {
				latestSubject = subj
			}
			sTrim := strings.TrimSpace(sEmail)
			if sTrim != "" && !strings.EqualFold(sTrim, selfEmail) {
				chosenTo = sTrim
				for _, cc := range extractHeaderEmails(ccList) {
					if !strings.EqualFold(cc, selfEmail) && !strings.EqualFold(cc, sTrim) {
						fallbackCC = append(fallbackCC, cc)
					}
				}
				break
			}
			if fallbackTo == "" {
				for _, cand := range extractHeaderEmails(toList) {
					if !strings.EqualFold(cand, selfEmail) {
						fallbackTo = cand
						break
					}
				}
			}
		}
	}

	if !foundPosting && latestEntryID == 0 {
		return ReplyPrefillDTO{}, false
	}
	if chosenTo == "" {
		if p.SenderEmail != "" && !strings.EqualFold(strings.TrimSpace(p.SenderEmail), selfEmail) {
			chosenTo = strings.TrimSpace(p.SenderEmail)
		} else if fallbackTo != "" {
			chosenTo = fallbackTo
		} else if p.SenderEmail != "" {
			chosenTo = strings.TrimSpace(p.SenderEmail)
		}
	}
	toList := []string{}
	if chosenTo != "" {
		toList = []string{chosenTo}
	}
	if fallbackCC == nil {
		fallbackCC = []string{}
	}
	return ReplyPrefillDTO{
		TopicID:   topicID,
		EntryID:   latestEntryID,
		AccountID: p.AccountID,
		Subject:   deriveReplySubject(nonEmpty(latestSubject, p.Subject)),
		From:      mail.ReplySender{Name: status.UserName, EmailAddress: status.UserEmail},
		To:        toList,
		CC:        fallbackCC,
		BCC:       []string{},
	}, true
}

// SendMessage executes a reply, compose, or forward request, uploading any local
// attachments and removing any associated local draft upon success.
func (e *Engine) SendMessage(ctx context.Context, req SendMessageRequest) (SendMessageResult, error) {
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind == "" {
		if req.TopicID > 0 {
			kind = "reply"
		} else {
			kind = "compose"
		}
	}

	if addr := mail.InvalidAddress(req.To, req.CC, req.BCC); addr != "" {
		return SendMessageResult{}, apierr.ErrUsage("not a valid email address: " + addr)
	}

	htmlBody := req.BodyHTML
	if htmlBody == "" {
		htmlBody = htmlutil.FromMarkdown(req.BodyMarkdown)
	}

	var sent *generated.SentMessage
	var sendClient *hey.Client
	switch kind {
	case "reply":
		if req.TopicID <= 0 {
			return SendMessageResult{}, apierr.ErrUsage("topic_id is required for reply")
		}
		topic, client, err := e.topicAndClient(ctx, req.TopicID)
		if err != nil {
			return SendMessageResult{}, err
		}
		sendClient = client
		entry, err := resolveReplyEntry(ctx, client, topic, req.EntryID)
		if err != nil {
			return SendMessageResult{}, err
		}
		prefill, ok := mail.ReplyPrefillFromServer(ctx, client, entry.Id)
		subject := strings.TrimSpace(req.Subject)
		if subject == "" {
			subject = nonEmpty(prefill.Subject, deriveReplySubject(nonEmpty(entry.Subject, topic.Name)))
		}
		actingSenderID := req.ActingSenderID
		if req.From != "" {
			sClient, sender, sErr := e.resolveSendSender(ctx, req.From, req.ActingSenderID, topic.AccountId)
			if sErr != nil {
				return SendMessageResult{}, sErr
			}
			sendClient = sClient
			actingSenderID = sender.Id
		} else if actingSenderID == 0 {
			actingSenderID = prefill.ActingSenderID
		}
		to, cc, bcc := req.To, req.CC, req.BCC
		if len(to)+len(cc)+len(bcc) == 0 {
			if ok && len(prefill.Addressed.To)+len(prefill.Addressed.CC)+len(prefill.Addressed.BCC) > 0 {
				to, cc, bcc = prefill.Addressed.To, prefill.Addressed.CC, prefill.Addressed.BCC
			} else if msg, mErr := sendClient.Messages().Get(ctx, entry.Id); mErr == nil && msg != nil {
				rec := mail.ReplyRecipientsFor(*msg)
				to, cc, bcc = rec.To, rec.CC, rec.BCC
			}
		}
		if len(to)+len(cc)+len(bcc) == 0 {
			return SendMessageResult{}, apierr.ErrUsage("reply requires at least one recipient")
		}
		withAtts, err := uploadAndAppendAttachments(ctx, sendClient, htmlBody, req.AttachmentPaths)
		if err != nil {
			return SendMessageResult{}, err
		}
		sent, err = sendClient.Entries().CreateReply(ctx, entry.Id, actingSenderID, subject, withAtts, to, cc, bcc)
		if err != nil {
			return SendMessageResult{}, apierr.FromSDK(err)
		}

	case "compose":
		if strings.TrimSpace(req.Subject) == "" {
			return SendMessageResult{}, apierr.ErrUsage("subject is required")
		}
		if len(req.To)+len(req.CC)+len(req.BCC) == 0 {
			return SendMessageResult{}, apierr.ErrUsage("at least one recipient is required")
		}
		client, sender, err := e.resolveSendSender(ctx, req.From, req.ActingSenderID, 0)
		if err != nil {
			return SendMessageResult{}, err
		}
		sendClient = client
		withAtts, err := uploadAndAppendAttachments(ctx, sendClient, htmlBody, req.AttachmentPaths)
		if err != nil {
			return SendMessageResult{}, err
		}
		if !req.NoNameTag {
			if sender.NameTag != "" {
				withAtts += "<br>" + sender.NameTag
			} else {
				withAtts = e.appendDefaultNameTag(ctx, sendClient, withAtts)
			}
		}
		actingSenderID := sender.Id
		if actingSenderID == 0 {
			actingSenderID = req.ActingSenderID
		}
		if actingSenderID > 0 {
			sent, err = sendClient.Messages().Send(ctx, hey.MessageContent{
				Subject:        req.Subject,
				Content:        withAtts,
				To:             req.To,
				CC:             req.CC,
				BCC:            req.BCC,
				ActingSenderID: actingSenderID,
			})
		} else {
			sent, err = sendClient.Messages().Create(ctx, req.Subject, withAtts, req.To, req.CC, req.BCC)
		}
		if err != nil {
			return SendMessageResult{}, apierr.FromSDK(err)
		}

	case "forward":
		if req.TopicID <= 0 {
			return SendMessageResult{}, apierr.ErrUsage("topic_id is required for forward")
		}
		if len(req.To)+len(req.CC)+len(req.BCC) == 0 {
			return SendMessageResult{}, apierr.ErrUsage("at least one recipient is required")
		}
		topic, client, err := e.topicAndClient(ctx, req.TopicID)
		if err != nil {
			return SendMessageResult{}, err
		}
		sendClient = client
		var actingSenderID int64
		if req.From != "" || req.ActingSenderID > 0 {
			sClient, sender, sErr := e.resolveSendSender(ctx, req.From, req.ActingSenderID, topic.AccountId)
			if sErr != nil {
				return SendMessageResult{}, sErr
			}
			sendClient = sClient
			actingSenderID = sender.Id
			if actingSenderID == 0 {
				actingSenderID = req.ActingSenderID
			}
		}
		entry, err := resolveReplyEntry(ctx, client, topic, req.EntryID)
		if err != nil {
			return SendMessageResult{}, err
		}
		draft, err := sendClient.Entries().NewForward(ctx, entry.Id)
		if err != nil {
			return SendMessageResult{}, apierr.FromSDK(err)
		}
		if draft == nil {
			return SendMessageResult{}, apierr.ErrNotFound("forward draft", strconv.FormatInt(req.TopicID, 10))
		}
		withAtts, err := uploadAndAppendAttachments(ctx, sendClient, htmlBody, req.AttachmentPaths)
		if err != nil {
			return SendMessageResult{}, err
		}
		content := htmlutil.PrependHTML(draft.Content, withAtts)
		if actingSenderID > 0 {
			sent, err = sendClient.Messages().Send(ctx, hey.MessageContent{
				Subject:        draft.Subject,
				Content:        content,
				To:             req.To,
				CC:             req.CC,
				BCC:            req.BCC,
				ActingSenderID: actingSenderID,
			})
		} else {
			sent, err = sendClient.Messages().Create(ctx, draft.Subject, content, req.To, req.CC, req.BCC)
		}
		if err != nil {
			return SendMessageResult{}, apierr.FromSDK(err)
		}

	default:
		return SendMessageResult{}, apierr.ErrUsage("unknown send kind: " + kind)
	}

	var refused *mail.NotDeliveredError
	if cErr := mail.ConfirmDelivered(ctx, sendClient, sent); errors.As(cErr, &refused) {
		return SendMessageResult{}, &apierr.Error{
			Code:    apierr.CodeNotDelivered,
			Message: refused.Error(),
			Hint:    fmt.Sprintf("hey draft send %d", refused.DraftID),
			Meta:    map[string]any{"draft_id": refused.DraftID},
		}
	}

	if req.TopicID > 0 {
		_ = e.InvalidateTopic(ctx, req.TopicID, "")
	}
	if sent != nil && sent.TopicId > 0 && sent.TopicId != req.TopicID {
		_ = e.InvalidateTopic(ctx, sent.TopicId, "")
	}
	if req.DraftID != "" {
		_ = e.DeleteLocalDraft(req.DraftID)
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", TopicID: req.TopicID, Reason: "send"}, true)

	var res SendMessageResult
	if sent != nil {
		res.MessageID = sent.Id
		res.TopicID = sent.TopicId
		res.Delayed = sent.Delayed
	}
	if res.TopicID == 0 {
		res.TopicID = req.TopicID
	}
	return res, nil
}

// SaveLocalDraft persists an unsent draft outside mail.db, fenced against concurrent logout/switch.
func (e *Engine) SaveLocalDraft(draft DraftRecord) (DraftRecord, error) {
	startEpoch := e.currentIdentityEpoch()
	if e.beforeDraftSaveHook != nil {
		e.beforeDraftSaveHook()
	}
	e.identityResetMu.RLock()
	defer e.identityResetMu.RUnlock()
	if !e.identityVerified.Load() || e.currentIdentityEpoch() != startEpoch {
		return DraftRecord{}, apierr.ErrAuth("verifying account identity")
	}
	return e.draftStore.Save(draft)
}

// ListLocalDrafts returns all locally persisted unsent drafts.
func (e *Engine) ListLocalDrafts() ([]DraftRecord, error) {
	e.identityResetMu.RLock()
	defer e.identityResetMu.RUnlock()
	if !e.identityVerified.Load() {
		return nil, apierr.ErrAuth("verifying account identity")
	}
	return e.draftStore.List()
}

// DeleteLocalDraft deletes a local draft by ID.
func (e *Engine) DeleteLocalDraft(id string) error {
	e.identityResetMu.RLock()
	defer e.identityResetMu.RUnlock()
	if !e.identityVerified.Load() {
		return apierr.ErrAuth("verifying account identity")
	}
	return e.draftStore.Delete(id)
}

// DownloadAttachment downloads an attachment to a path-traversal-safe destination
// inside the app's cache or files directory.
func (e *Engine) DownloadAttachment(ctx context.Context, entryID int64, selector string, destPath string) (AttachmentResultDTO, error) {
	startEpoch := e.currentIdentityEpoch()
	e.identityResetMu.RLock()
	verified := e.identityVerified.Load()
	e.identityResetMu.RUnlock()
	if !verified {
		return AttachmentResultDTO{}, apierr.ErrAuth("verifying account identity")
	}
	selector = strings.TrimSpace(selector)
	if entryID <= 0 || selector == "" || strings.ContainsAny(selector, `/\`) || strings.Contains(selector, "..") {
		return AttachmentResultDTO{}, apierr.ErrUsage("invalid attachment selector")
	}

	var accID int64
	var bodyHTML string
	_ = e.readDB.QueryRowContext(ctx, `SELECT account_id, body_html FROM entries WHERE id = ? LIMIT 1`, entryID).Scan(&accID, &bodyHTML)

	client, err := e.syncer.ClientForAccount(ctx, accID)
	if err != nil {
		return AttachmentResultDTO{}, err
	}
	if bodyHTML == "" {
		msg, mErr := client.Messages().Get(ctx, entryID)
		if mErr != nil {
			return AttachmentResultDTO{}, apierr.FromSDK(mErr)
		}
		if msg == nil {
			return AttachmentResultDTO{}, apierr.ErrNotFound("message", strconv.FormatInt(entryID, 10))
		}
		bodyHTML = msg.Content
	}

	targetID := fmt.Sprintf("%d:%s", entryID, selector)
	atts := mailhtml.ExtractAttachments(entryID, bodyHTML)
	var matched *mailhtml.AttachmentDTO
	for i := range atts {
		if atts[i].ID == targetID {
			matched = &atts[i]
			break
		}
	}
	if matched == nil {
		return AttachmentResultDTO{}, apierr.ErrNotFound("attachment", targetID)
	}
	if !attachmentfiles.IsHEYBlobURL(matched.URL) {
		return AttachmentResultDTO{}, apierr.ErrAPI(0, "attachment URL does not identify a HEY blob")
	}

	safeFilename, err := attachmentfiles.PortableFilename(matched.Filename)
	if err != nil {
		return AttachmentResultDTO{}, err
	}

	finalDest, err := e.resolveSafeAttachmentDest(entryID, selector, safeFilename, destPath)
	if err != nil {
		return AttachmentResultDTO{}, err
	}
	customDest := strings.TrimSpace(destPath) != ""
	if customDest {
		if _, statErr := os.Lstat(finalDest); statErr == nil && !e.isManagedDownloadPath(ctx, finalDest) {
			return AttachmentResultDTO{}, apierr.ErrUsage("destination file already exists")
		}
	}

	stageBase := e.attachmentsDir()
	if stageBase == "" {
		stageBase = filepath.Dir(finalDest)
	}
	stageDir := filepath.Join(stageBase, ".staging")
	if mkdirErr := os.MkdirAll(stageDir, 0o700); mkdirErr != nil {
		return AttachmentResultDTO{}, mkdirErr
	}
	stagePath := filepath.Join(stageDir, fmt.Sprintf("%d-%s-%d", entryID, sanitizeAttachmentSelector(selector), time.Now().UnixNano()))
	defer func() { _ = os.Remove(stagePath) }()

	written, err := attachmentfiles.Save(ctx, client, stagePath, matched.URL, true)
	if err != nil {
		return AttachmentResultDTO{}, err
	}

	if e.beforeAttachmentPublishHook != nil {
		e.beforeAttachmentPublishHook()
	}

	e.identityResetMu.RLock()
	defer e.identityResetMu.RUnlock()
	if !e.identityVerified.Load() || e.currentIdentityEpoch() != startEpoch {
		return AttachmentResultDTO{}, apierr.ErrAuth("verifying account identity")
	}
	if customDest {
		if _, statErr := os.Lstat(finalDest); statErr == nil && !e.isManagedDownloadPath(ctx, finalDest) {
			return AttachmentResultDTO{}, apierr.ErrUsage("destination file already exists")
		}
	}
	if mkdirErr := os.MkdirAll(filepath.Dir(finalDest), 0o700); mkdirErr != nil {
		return AttachmentResultDTO{}, mkdirErr
	}
	if pubErr := publishStagedFile(stagePath, finalDest); pubErr != nil {
		return AttachmentResultDTO{}, pubErr
	}
	if customDest {
		if attDir := e.attachmentsDir(); attDir == "" || !isPathWithinBasesReal(finalDest, attDir) {
			if recErr := e.recordManagedAttachmentPath(ctx, finalDest); recErr != nil {
				return AttachmentResultDTO{}, recErr
			}
		}
	}

	return AttachmentResultDTO{
		ID:          matched.ID,
		Filename:    matched.Filename,
		Path:        finalDest,
		ByteSize:    written,
		ContentType: matched.ContentType,
	}, nil
}

func (e *Engine) isManagedDownloadPath(ctx context.Context, path string) bool {
	if attDir := e.attachmentsDir(); attDir != "" && isPathWithinBasesReal(path, attDir) {
		return true
	}
	if e.store == nil || path == "" {
		return false
	}
	e.downloadMetaMu.Lock()
	defer e.downloadMetaMu.Unlock()
	raw, err := e.store.GetMeta(ctx, managedAttachmentsMetaKey)
	if err != nil || strings.TrimSpace(raw) == "" {
		return false
	}
	var paths []string
	if err := json.Unmarshal([]byte(raw), &paths); err != nil {
		return false
	}
	for _, p := range paths {
		if p == path {
			return true
		}
	}
	return false
}

func publishStagedFile(stagePath, finalDest string) error {
	if err := os.Rename(stagePath, finalDest); err == nil {
		return nil
	}
	src, err := os.Open(stagePath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	tmpFile, err := os.CreateTemp(filepath.Dir(finalDest), ".publish-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath) //nolint:gosec // G703: path from os.CreateTemp
	}
	if _, err := io.Copy(tmpFile, src); err != nil {
		cleanupTmp()
		return err
	}
	if err := tmpFile.Chmod(0o600); err != nil {
		cleanupTmp()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		cleanupTmp()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath) //nolint:gosec // G703: path from os.CreateTemp
		return err
	}
	if err := os.Rename(tmpPath, finalDest); err != nil { //nolint:gosec // G703: destination validated under app storage
		_ = os.Remove(tmpPath) //nolint:gosec // G703: path from os.CreateTemp
		return err
	}
	_ = os.Remove(stagePath)
	return nil
}

func (e *Engine) recordManagedAttachmentPath(ctx context.Context, path string) error {
	if e.store == nil || path == "" {
		return nil
	}
	e.downloadMetaMu.Lock()
	defer e.downloadMetaMu.Unlock()

	paths := make([]string, 0, 1)
	raw, err := e.store.GetMeta(ctx, managedAttachmentsMetaKey)
	if err != nil {
		return err
	}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &paths)
	}
	for _, existing := range paths {
		if existing == path {
			return nil
		}
	}
	paths = append(paths, path)
	encoded, err := json.Marshal(paths)
	if err != nil {
		return err
	}
	return e.store.SetMeta(ctx, managedAttachmentsMetaKey, string(encoded))
}

func sanitizeAttachmentSelector(selector string) string {
	var b strings.Builder
	for i := 0; i < len(selector); i++ {
		c := selector[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "0"
	}
	return b.String()
}

func (e *Engine) resolveSafeAttachmentDest(entryID int64, selector, safeFilename, destPath string) (string, error) {
	defaultBase := e.attachmentsDir()
	if strings.TrimSpace(destPath) == "" {
		candidate := filepath.Join(defaultBase, fmt.Sprintf("%d-%s", entryID, sanitizeAttachmentSelector(selector)), safeFilename)
		if !isPathWithinBasesReal(candidate, e.cfg.CacheDir, e.cfg.FilesDir) {
			return "", apierr.ErrUsage("destination path must stay within app storage")
		}
		return candidate, nil
	}

	absDest, err := filepath.Abs(filepath.Clean(destPath))
	if err != nil {
		return "", apierr.ErrUsage("invalid destination path")
	}
	if !isPathWithinBasesReal(absDest, e.cfg.CacheDir, e.cfg.FilesDir) {
		return "", apierr.ErrUsage("destination path must stay within app storage")
	}
	if lInfo, lErr := os.Lstat(absDest); lErr == nil {
		if lInfo.Mode()&os.ModeSymlink != 0 {
			return "", apierr.ErrUsage("destination path must not traverse symlinks outside app storage")
		}
		if lInfo.IsDir() {
			child := filepath.Join(absDest, safeFilename)
			if !isPathWithinBasesReal(child, e.cfg.CacheDir, e.cfg.FilesDir) {
				return "", apierr.ErrUsage("destination path must stay within app storage")
			}
			return child, nil
		}
	}
	return absDest, nil
}

func resolveRealPath(absPath string) (string, bool) {
	cur := filepath.Clean(absPath)
	var suffix []string
	for {
		if _, err := os.Lstat(cur); err == nil {
			resolved, rErr := filepath.EvalSymlinks(cur)
			if rErr != nil {
				return "", false
			}
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return resolved, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

func isPathWithinBasesReal(targetAbs string, bases ...string) bool {
	realTarget, ok := resolveRealPath(targetAbs)
	if !ok {
		return false
	}
	if lInfo, lErr := os.Lstat(targetAbs); lErr == nil && lInfo.Mode()&os.ModeSymlink != 0 {
		resolved, rErr := filepath.EvalSymlinks(targetAbs)
		if rErr != nil {
			return false
		}
		realTarget = resolved
	}
	hasBase := false
	for _, b := range bases {
		if strings.TrimSpace(b) == "" {
			continue
		}
		hasBase = true
		baseAbs, err := filepath.Abs(filepath.Clean(b))
		if err != nil {
			continue
		}
		realBase, bOK := resolveRealPath(baseAbs)
		if !bOK {
			continue
		}
		rel, err := filepath.Rel(realBase, realTarget)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return !hasBase
}

func (e *Engine) clientForPostings(ctx context.Context, postingIDs []int64) (*hey.Client, error) {
	var accID int64
	if len(postingIDs) > 0 {
		_ = e.readDB.QueryRowContext(ctx, `SELECT account_id FROM postings WHERE id = ? LIMIT 1`, postingIDs[0]).Scan(&accID)
	}
	return e.syncer.ClientForAccount(ctx, accID)
}

func (e *Engine) resolveBoxID(ctx context.Context, client *hey.Client, postingID int64, canonicalKind string) (int64, error) {
	var accID int64
	_ = e.readDB.QueryRowContext(ctx, `SELECT account_id FROM postings WHERE id = ? LIMIT 1`, postingID).Scan(&accID)
	return e.resolveBoxIDForAccount(ctx, client, accID, canonicalKind)
}

func (e *Engine) resolveBoxIDForAccount(ctx context.Context, client *hey.Client, accID int64, canonicalKind string) (int64, error) {
	if boxes, err := e.store.Boxes(ctx, accID); err == nil {
		for _, b := range boxes {
			if strings.EqualFold(b.Kind, canonicalKind) {
				return b.ID, nil
			}
		}
	}
	listed, err := client.Boxes().List(ctx)
	if err != nil {
		return 0, apierr.FromSDK(err)
	}
	if listed != nil {
		for _, b := range *listed {
			if strings.EqualFold(b.Kind, canonicalKind) {
				return b.Id, nil
			}
		}
	}
	return 0, apierr.ErrNotFound("box", canonicalKind)
}

func (e *Engine) resolveSendSender(ctx context.Context, from string, actingSenderID, accountID int64) (*hey.Client, generated.Sender, error) {
	from = strings.TrimSpace(from)
	if from == "" && actingSenderID <= 0 {
		client, err := e.syncer.ClientForAccount(ctx, accountID)
		return client, generated.Sender{}, err
	}
	sdk := e.sdk()
	if sdk == nil {
		return nil, generated.Sender{}, errors.New("SDK client is not initialized")
	}
	identity, err := sdk.Identity().GetIdentity(ctx)
	if err != nil {
		if from == "" && actingSenderID > 0 {
			client, cErr := e.syncer.ClientForAccount(ctx, accountID)
			return client, generated.Sender{Id: actingSenderID}, cErr
		}
		return nil, generated.Sender{}, apierr.FromSDK(err)
	}
	if identity == nil {
		return nil, generated.Sender{}, apierr.ErrAPI(0, "HEY returned no identity data")
	}

	isAccessible := func(accID int64) bool {
		for _, a := range identity.Accounts {
			if a.Id == accID {
				return a.Status == "" || strings.EqualFold(a.Status, "active") ||
					(strings.EqualFold(a.Status, "inactive") && (a.Purpose == "work" || a.Purpose == "domains"))
			}
		}
		return true
	}

	var configured []generated.Sender
	for _, s := range identity.Senders {
		if s.Id <= 0 || s.AccountId <= 0 || strings.TrimSpace(s.EmailAddress) == "" {
			continue
		}
		if accountID > 0 && s.AccountId != accountID {
			continue
		}
		if !isAccessible(s.AccountId) {
			continue
		}
		configured = append(configured, s)
	}

	var matched []generated.Sender
	fromID, _ := strconv.ParseInt(from, 10, 64)
	for _, s := range configured {
		if from != "" {
			if (fromID > 0 && s.Id == fromID) || strings.EqualFold(s.EmailAddress, from) {
				matched = append(matched, s)
			}
		} else if actingSenderID > 0 && s.Id == actingSenderID {
			matched = append(matched, s)
		}
	}

	if from != "" && len(matched) != 1 {
		return nil, generated.Sender{}, apierr.ErrUsage("from must identify exactly one configured sender")
	}
	if len(matched) == 1 {
		chosen := matched[0]
		if actingSenderID > 0 && chosen.Id != actingSenderID {
			return nil, generated.Sender{}, apierr.ErrUsage("from conflicts with acting_sender_id")
		}
		client, cErr := e.syncer.ClientForAccount(ctx, chosen.AccountId)
		return client, chosen, cErr
	}

	client, cErr := e.syncer.ClientForAccount(ctx, accountID)
	return client, generated.Sender{Id: actingSenderID}, cErr
}

func resolveReplyEntry(ctx context.Context, client *hey.Client, topic *generated.Topic, requestedEntryID int64) (generated.Entry, error) {
	if requestedEntryID <= 0 {
		entry, err := mail.ReplyTarget(ctx, client, topic)
		if err != nil {
			return generated.Entry{}, apierr.FromSDK(err)
		}
		return entry, nil
	}

	for _, e := range topic.Entries {
		if e.Id == requestedEntryID {
			if !mail.ReplyableEntry(e.Kind) {
				return generated.Entry{}, apierr.ErrUsage("entry is not replyable")
			}
			return e, nil
		}
	}

	cursor := ""
	var indexErr error
	for range 20 {
		page, err := client.Topics().GetEntriesPage(ctx, topic.Id, cursor)
		if err != nil {
			indexErr = err
			break
		}
		if page == nil || len(page.Entries) == 0 {
			return generated.Entry{}, apierr.ErrUsage("entry_id does not belong to topic")
		}
		for _, e := range page.Entries {
			if e.Id == requestedEntryID {
				if !mail.ReplyableEntry(e.Kind) {
					return generated.Entry{}, apierr.ErrUsage("entry is not replyable")
				}
				return e, nil
			}
		}
		if page.NextPage == "" {
			return generated.Entry{}, apierr.ErrUsage("entry_id does not belong to topic")
		}
		cursor = page.NextPage
	}

	if indexErr != nil {
		msg, mErr := client.Messages().Get(ctx, requestedEntryID)
		if mErr == nil && msg != nil {
			if msg.TopicId == topic.Id {
				return generated.Entry{Id: msg.Id, TopicId: msg.TopicId, Subject: msg.Subject}, nil
			}
			if msg.TopicId > 0 && msg.TopicId != topic.Id {
				return generated.Entry{}, apierr.ErrUsage("entry_id does not belong to topic")
			}
		}
		return generated.Entry{}, apierr.FromSDK(indexErr)
	}
	return generated.Entry{}, apierr.ErrUsage("entry_id does not belong to topic")
}

func (e *Engine) topicAndClient(ctx context.Context, topicID int64) (*generated.Topic, *hey.Client, error) {
	sdk := e.sdk()
	if sdk == nil {
		return nil, nil, errors.New("SDK client is not initialized")
	}
	topic, err := sdk.Topics().Get(ctx, topicID)
	if err != nil {
		return nil, nil, apierr.FromSDK(err)
	}
	if topic == nil || len(topic.Entries) == 0 {
		return nil, nil, apierr.ErrNotFound("entries for thread", strconv.FormatInt(topicID, 10))
	}
	client, err := e.syncer.ClientForAccount(ctx, topic.AccountId)
	if err != nil {
		return nil, nil, err
	}
	return topic, client, nil
}

func (e *Engine) appendDefaultNameTag(ctx context.Context, client *hey.Client, htmlBody string) string {
	senderID, err := client.DefaultSenderID(ctx)
	if err != nil {
		return htmlBody
	}
	sdk := e.sdk()
	if sdk == nil {
		return htmlBody
	}
	identity, err := sdk.Identity().GetIdentity(ctx)
	if err != nil || identity == nil {
		return htmlBody
	}
	for _, s := range identity.Senders {
		if s.Id == senderID && s.NameTag != "" {
			return htmlBody + "<br>" + s.NameTag
		}
	}
	return htmlBody
}

func uploadAndAppendAttachments(ctx context.Context, client *hey.Client, htmlBody string, paths []string) (string, error) {
	if len(paths) == 0 {
		return htmlBody, nil
	}
	var b strings.Builder
	b.WriteString(htmlBody)
	if htmlBody != "" {
		b.WriteString("<br>")
	}
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			return "", apierr.ErrUsage(fmt.Sprintf("could not inspect attachment %q: %v", p, err))
		}
		if !info.Mode().IsRegular() {
			return "", apierr.ErrUsage(fmt.Sprintf("attachment %q is not a regular file", p))
		}
		f, err := os.Open(p)
		if err != nil {
			return "", apierr.ErrUsage(fmt.Sprintf("could not open attachment %q: %v", p, err))
		}
		ct, ctErr := detectAttachmentContentType(f, p)
		if ctErr != nil {
			_ = f.Close()
			return "", ctErr
		}
		up, uErr := client.Attachments().Upload(ctx, filepath.Base(p), ct, f)
		_ = f.Close()
		if uErr != nil {
			return "", apierr.FromSDK(uErr)
		}
		if up == nil || up.AttachableSgid == "" {
			return "", fmt.Errorf("empty attachment sgid for %q", p)
		}
		fmt.Fprintf(&b,
			`<action-text-attachment sgid="%s" content-type="%s" filename="%s" filesize="%d"></action-text-attachment>`,
			stdhtml.EscapeString(up.AttachableSgid),
			stdhtml.EscapeString(ct),
			stdhtml.EscapeString(filepath.Base(p)),
			info.Size(),
		)
	}
	return b.String(), nil
}

func detectAttachmentContentType(r io.ReadSeeker, path string) (string, error) {
	if ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(path))); ct != "" {
		if mt, _, err := mime.ParseMediaType(ct); err == nil {
			return mt, nil
		}
		return ct, nil
	}
	buf := make([]byte, 512)
	n, err := r.Read(buf)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	ct := http.DetectContentType(buf[:n])
	if mt, _, err := mime.ParseMediaType(ct); err == nil {
		return mt, nil
	}
	return ct, nil
}

func deriveReplySubject(subject string) string {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return ""
	}
	rest := subject
	if len(rest) >= 3 && strings.EqualFold(rest[:3], "Re:") {
		rest = strings.TrimPrefix(rest[3:], " ")
	}
	return strings.TrimRight("Re: "+rest, " ")
}

func nonNilStrs(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func postingFoldersMetaKey(postingID int64) string {
	return "posting_folders:" + strconv.FormatInt(postingID, 10)
}

func (e *Engine) localPostingFolderIDs(ctx context.Context, postingID int64) ([]int64, error) {
	if e.store == nil || postingID == 0 {
		return nil, nil
	}
	if ids, err := e.store.PostingFolderIDs(ctx, postingID); err == nil && len(ids) > 0 {
		return ids, nil
	}
	raw, err := e.store.GetMeta(ctx, postingFoldersMetaKey(postingID))
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, err
	}
	parts := strings.Split(raw, ",")
	out := make([]int64, 0, len(parts))
	seen := make(map[int64]struct{}, len(parts))
	for _, p := range parts {
		id, pErr := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if pErr != nil || id == 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

func (e *Engine) addLocalPostingFolder(ctx context.Context, postingID, folderID int64) error {
	if e.store == nil || postingID == 0 || folderID == 0 {
		return nil
	}
	return e.store.AddPostingFolder(ctx, []int64{postingID}, folderID)
}

func (e *Engine) removeLocalPostingFolder(ctx context.Context, postingID, folderID int64) error {
	if e.store == nil || postingID == 0 {
		return nil
	}
	return e.store.RemovePostingFolder(ctx, []int64{postingID}, folderID)
}
