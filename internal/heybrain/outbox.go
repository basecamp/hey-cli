package heybrain

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	internalfolders "github.com/basecamp/hey-cli/internal/folders"
	"github.com/basecamp/hey-cli/internal/htmlutil"
	"github.com/basecamp/hey-cli/internal/mail"
	"github.com/basecamp/hey-cli/internal/store"
)

const (
	outboxMinBackoff = 2 * time.Second
	outboxMaxBackoff = 60 * time.Second

	interruptedSendNotice = "Send status unconfirmed after interruption; moved to Drafts to prevent duplicate send"
)

func newClientOpID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "op-" + hex.EncodeToString(b[:])
}

func isSendMutationKind(kind string) bool {
	switch kind {
	case "send_compose", "send_reply", "send_forward":
		return true
	default:
		return false
	}
}

// PendingOutboxCount returns the number of active (pending + in_flight) outbox items.
func (e *Engine) PendingOutboxCount(ctx context.Context) (int, error) {
	if e == nil || e.store == nil {
		return 0, nil
	}
	return e.store.ActiveOutboxCount(ctx)
}

// OutboxStatus returns the full outbox status summary and queued items.
func (e *Engine) OutboxStatus(ctx context.Context) (store.OutboxStatusSummary, error) {
	if e == nil || e.store == nil {
		return store.OutboxStatusSummary{Items: []store.PendingMutationRecord{}}, nil
	}
	return e.store.OutboxStatus(ctx)
}

// ScheduleOutboxFlush wakes the background outbox worker to flush pending items.
func (e *Engine) ScheduleOutboxFlush() {
	if e == nil || e.closed.Load() || e.outboxWake == nil {
		return
	}
	select {
	case e.outboxWake <- struct{}{}:
	default:
	}
}

func (e *Engine) startOutboxWorker() {
	if e == nil || e.outboxWake == nil {
		return
	}
	e.bgWG.Add(1)
	go func() {
		defer e.bgWG.Done()
		var timer *time.Timer
		var timerC <-chan time.Time
		stopTimer := func() {
			if timer != nil {
				timer.Stop()
				timer = nil
				timerC = nil
			}
		}
		defer stopTimer()

		armNextRetry := func() {
			stopTimer()
			if e.store == nil || e.closed.Load() {
				return
			}
			items, err := e.store.PendingMutations(e.rootCtx, "pending")
			if err != nil || len(items) == 0 {
				return
			}
			now := time.Now().UTC()
			earliest := now.Add(outboxMaxBackoff)
			hasDue := false
			for _, m := range items {
				if m.NextRetryAt == "" {
					hasDue = true
					break
				}
				if t, pErr := time.Parse(time.RFC3339, m.NextRetryAt); pErr == nil {
					if !t.After(now) {
						hasDue = true
						break
					}
					if t.Before(earliest) {
						earliest = t
					}
				} else {
					hasDue = true
					break
				}
			}
			delay := earliest.Sub(now)
			if hasDue || delay < 50*time.Millisecond {
				delay = outboxMinBackoff
			}
			timer = time.NewTimer(delay)
			timerC = timer.C
		}

		armNextRetry()

		for {
			select {
			case <-e.shutdownCh:
				return
			case <-e.rootCtx.Done():
				return
			case <-e.outboxWake:
				stopTimer()
				if e.identityVerified.Load() {
					_, _ = e.flushOutbox(e.rootCtx, true)
				}
				armNextRetry()
			case <-timerC:
				timer = nil
				timerC = nil
				if e.identityVerified.Load() {
					_, _ = e.flushOutbox(e.rootCtx, true)
				}
				armNextRetry()
			}
		}
	}()
}

// RecoverStaleInFlightSends checks for interrupted in_flight sends from a prior
// crash/process kill, moves them safely to DraftStore instead of blind retrying,
// reverts their optimistic SQLite entries, and resets non-send in_flight rows to pending.
func (e *Engine) RecoverStaleInFlightSends(ctx context.Context) {
	if e == nil || e.store == nil {
		return
	}
	items, err := e.store.PendingMutations(ctx, "in_flight")
	if err != nil || len(items) == 0 {
		return
	}
	for _, m := range items {
		if isSendMutationKind(m.Kind) {
			var p store.OutboxPayload
			_ = json.Unmarshal([]byte(m.PayloadJSON), &p)
			e.moveSendToDraftsAndRevert(ctx, m, p, interruptedSendNotice, "send_interrupted")
			continue
		}
		_ = e.store.UpdateMutationRetry(ctx, m.ID, false, "", "")
	}
}

func (e *Engine) moveSendToDraftsAndRevert(ctx context.Context, m store.PendingMutationRecord, p store.OutboxPayload, notice, reason string) {
	kind := strings.TrimPrefix(m.Kind, "send_")
	if kind == "" {
		kind = "compose"
	}
	draft := DraftRecord{
		ID:              p.DraftID,
		Kind:            kind,
		TopicID:         p.TopicID,
		EntryID:         p.EntryID,
		To:              p.To,
		CC:              p.CC,
		BCC:             p.BCC,
		Subject:         p.Subject,
		BodyMarkdown:    p.BodyMarkdown,
		BodyHTML:        p.BodyHTML,
		AttachmentPaths: p.AttachmentPaths,
	}
	if e.draftStore != nil {
		_, _ = e.draftStore.Save(draft)
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_ = e.store.RevertOptimisticSend(dbCtx, m.ID, p, true, notice)
	e.scheduleNotify(ChangeEvent{Kind: "outbox", TopicID: p.TopicID, Reason: notice}, true)
	e.scheduleNotify(ChangeEvent{Kind: "mutation", TopicID: p.TopicID, Reason: reason}, true)
}

// EnqueueAndApplyMutation validates a mutation request, inserts it into pending_mutations,
// and projects optimistic state onto SQLite inside one atomic write transaction.
func (e *Engine) EnqueueAndApplyMutation(ctx context.Context, req MutationRequest) (MutationResult, error) {
	e.identityResetMu.RLock()
	verified := e.identityVerified.Load()
	e.identityResetMu.RUnlock()
	if !verified {
		return MutationResult{}, apierr.ErrAuth("verifying account identity")
	}

	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind == "" {
		return MutationResult{}, apierr.ErrUsage("mutation kind is required")
	}

	pids := make([]int64, 0, len(req.PostingIDs)+1)
	seenPID := make(map[int64]bool)
	for _, id := range req.PostingIDs {
		if id != 0 && !seenPID[id] {
			seenPID[id] = true
			pids = append(pids, id)
		}
	}
	if req.PostingID != 0 && !seenPID[req.PostingID] {
		pids = append(pids, req.PostingID)
	}

	clientOpID := strings.TrimSpace(req.ClientOpID)
	if clientOpID == "" {
		clientOpID = newClientOpID()
	}
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339)

	payload := store.OutboxPayload{
		PostingIDs:      pids,
		TopicID:         req.TopicID,
		ClearanceID:     req.ClearanceID,
		FolderID:        req.FolderID,
		ContactID:       req.ContactID,
		TargetBoxKind:   canonicalBoxKind(req.TargetBoxKind),
		Seen:            req.Seen,
		Slot:            strings.ToLower(strings.TrimSpace(req.Slot)),
		OnDate:          strings.TrimSpace(req.OnDate),
		Decision:        strings.TrimSpace(req.Decision),
		Name:            strings.TrimSpace(req.Name),
		EntryID:         req.EntryID,
		From:            strings.TrimSpace(req.From),
		ActingSenderID:  req.ActingSenderID,
		To:              req.To,
		CC:              req.CC,
		BCC:             req.BCC,
		Subject:         strings.TrimSpace(req.Subject),
		BodyMarkdown:    req.BodyMarkdown,
		BodyHTML:        req.BodyHTML,
		AttachmentPaths: req.AttachmentPaths,
		DraftID:         req.DraftID,
		NoNameTag:       req.NoNameTag,
		Destination:     strings.TrimSpace(req.Destination),
		Bundled:         req.Bundled,
		NoteMarkdown:    req.NoteMarkdown,
		NoteHTML:        req.NoteHTML,
		StickyID:        req.StickyID,
		StickyBody:      req.StickyBody,
		StickySize:      req.StickySize,
		StickyPosition:  req.StickyPosition,
		CreatedAt:       nowStr,
	}

	// Synchronous validation before writing to SQLite.
	switch kind {
	case "move":
		if len(pids) == 0 {
			return MutationResult{}, apierr.ErrUsage("posting_id is required for move")
		}
		if payload.TargetBoxKind == "" || payload.TargetBoxKind == "bubblebox" || payload.TargetBoxKind == store.BoxKindSent {
			return MutationResult{}, apierr.ErrUsage("invalid move destination box: " + req.TargetBoxKind)
		}
	case "seen", "trash", "pop_bubble":
		if len(pids) == 0 {
			return MutationResult{}, apierr.ErrUsage("posting_id is required")
		}
		if kind == "seen" && payload.Seen == nil {
			v := true
			payload.Seen = &v
		}
	case "bubble_up":
		if len(pids) == 0 {
			return MutationResult{}, apierr.ErrUsage("posting_id is required")
		}
		scheduledAt, err := bubbleUpAtForSlot(now, payload.Slot, payload.OnDate, e.bubbleUpFirstWeekDay(ctx))
		if err != nil {
			return MutationResult{}, err
		}
		if payload.Slot == "on_date" && payload.OnDate == now.UTC().Format("2006-01-02") {
			payload.Slot = "later_today"
			payload.OnDate = ""
		}
		payload.BubbleUpAt = scheduledAt
	case "screen":
		if payload.ClearanceID <= 0 {
			return MutationResult{}, apierr.ErrUsage("invalid clearance ID")
		}
		switch strings.ToLower(payload.Decision) {
		case "approved", "approve", "yes", "in":
			payload.Decision = hey.ClearanceApproved
		case "denied", "deny", "no", "out":
			payload.Decision = hey.ClearanceDenied
		default:
			return MutationResult{}, apierr.ErrUsage("invalid screener decision: " + req.Decision)
		}
		if req.TargetBoxKind != "" && (payload.TargetBoxKind == "" || payload.TargetBoxKind == store.BoxKindSent) {
			return MutationResult{}, apierr.ErrUsage("invalid screener destination box: " + req.TargetBoxKind)
		}
	case "label_add":
		if len(pids) == 0 || payload.FolderID == 0 {
			return MutationResult{}, apierr.ErrUsage("posting_id and folder_id are required")
		}
	case "label_remove":
		if len(pids) == 0 {
			return MutationResult{}, apierr.ErrUsage("posting_id is required")
		}
	case "label_create":
		if payload.Name == "" || len(pids) == 0 {
			return MutationResult{}, apierr.ErrUsage("label name and posting_id are required")
		}
	case "rename":
		if payload.TopicID <= 0 || payload.Name == "" {
			return MutationResult{}, apierr.ErrUsage("topic_id and name are required")
		}
	case "comment":
		if payload.TopicID <= 0 {
			return MutationResult{}, apierr.ErrUsage("topic_id is required for comment")
		}
		if payload.BodyHTML == "" {
			payload.BodyHTML = htmlutil.FromMarkdown(strings.TrimSpace(payload.BodyMarkdown))
		}
		if strings.TrimSpace(payload.BodyHTML) == "" {
			return MutationResult{}, apierr.ErrUsage("comment body is required")
		}
		payload.BodyText = htmlutil.ToText(payload.BodyHTML)
	case "send_compose":
		if payload.Subject == "" {
			return MutationResult{}, apierr.ErrUsage("subject is required")
		}
		if len(payload.To)+len(payload.CC)+len(payload.BCC) == 0 {
			return MutationResult{}, apierr.ErrUsage("at least one recipient is required")
		}
		if addr := mail.InvalidAddress(payload.To, payload.CC, payload.BCC); addr != "" {
			return MutationResult{}, apierr.ErrUsage("not a valid email address: " + addr)
		}
		if payload.BodyHTML == "" {
			payload.BodyHTML = htmlutil.FromMarkdown(payload.BodyMarkdown)
		}
		payload.BodyText = htmlutil.ToText(payload.BodyHTML)
		payload.Kind = "compose"
	case "send_reply":
		if payload.TopicID <= 0 {
			return MutationResult{}, apierr.ErrUsage("topic_id is required for reply")
		}
		if addr := mail.InvalidAddress(payload.To, payload.CC, payload.BCC); addr != "" {
			return MutationResult{}, apierr.ErrUsage("not a valid email address: " + addr)
		}
		if payload.BodyHTML == "" {
			payload.BodyHTML = htmlutil.FromMarkdown(payload.BodyMarkdown)
		}
		payload.BodyText = htmlutil.ToText(payload.BodyHTML)
		payload.Kind = "reply"
	case "send_forward":
		if payload.TopicID <= 0 || len(payload.To)+len(payload.CC)+len(payload.BCC) == 0 {
			return MutationResult{}, apierr.ErrUsage("topic_id and at least one recipient are required for forward")
		}
		if addr := mail.InvalidAddress(payload.To, payload.CC, payload.BCC); addr != "" {
			return MutationResult{}, apierr.ErrUsage("not a valid email address: " + addr)
		}
		if payload.BodyHTML == "" {
			payload.BodyHTML = htmlutil.FromMarkdown(payload.BodyMarkdown)
		}
		payload.BodyText = htmlutil.ToText(payload.BodyHTML)
		payload.Kind = "forward"
	case "contact_deliver":
		if payload.ContactID <= 0 {
			return MutationResult{}, apierr.ErrUsage("contact_id is required")
		}
		switch payload.Destination {
		case "imbox", "feed", "papertrail", "screened-out":
		default:
			return MutationResult{}, apierr.ErrUsage("invalid delivery destination: " + payload.Destination)
		}
	case "contact_bundle":
		if payload.ContactID <= 0 {
			return MutationResult{}, apierr.ErrUsage("contact_id is required")
		}
		if payload.Bundled == nil {
			b := true
			payload.Bundled = &b
		}
	case "contact_note":
		if payload.ContactID <= 0 {
			return MutationResult{}, apierr.ErrUsage("contact_id is required")
		}
	case "sticky_create":
		size, err := normalizeStickySize(payload.StickySize, false)
		if err != nil {
			return MutationResult{}, err
		}
		if err := validateStickyBody(payload.StickyBody); err != nil {
			return MutationResult{}, err
		}
		payload.StickySize = size
	case "sticky_update":
		if payload.StickyID == 0 {
			return MutationResult{}, apierr.ErrUsage("sticky_id is required")
		}
		size, err := normalizeStickySize(payload.StickySize, true)
		if err != nil {
			return MutationResult{}, err
		}
		if err := validateStickyBody(payload.StickyBody); err != nil {
			return MutationResult{}, err
		}
		payload.StickySize = size
	case "sticky_delete":
		if payload.StickyID == 0 {
			return MutationResult{}, apierr.ErrUsage("sticky_id is required")
		}
	case "sticky_move":
		if payload.StickyID == 0 {
			return MutationResult{}, apierr.ErrUsage("sticky_id is required")
		}
		if payload.StickyPosition == nil || *payload.StickyPosition < 0 || *payload.StickyPosition > hey.MaxStickyPosition {
			return MutationResult{}, apierr.ErrUsage("sticky_position out of range")
		}
	default:
		return MutationResult{}, apierr.ErrUsage("unknown mutation kind: " + kind)
	}

	var res MutationResult
	var primaryPostingID int64
	if len(pids) > 0 {
		primaryPostingID = pids[0]
	}

	txErr := e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if kind == "bubble_up" && payload.Slot != "now" {
			for _, pid := range pids {
				var pkind string
				if err := tx.QueryRowContext(ctx, `SELECT kind FROM postings WHERE id = ? LIMIT 1`, pid).Scan(&pkind); err == nil && pkind == "bundle" {
					return apierr.ErrUsage("Bundles can't be scheduled to Bubble Up")
				}
			}
		}
		// Resolve local metadata inside tx for optimistic rendering.
		if payload.TargetBoxKind != "" {
			var accID int64
			if primaryPostingID != 0 {
				_ = tx.QueryRowContext(ctx, `SELECT account_id FROM postings WHERE id = ? LIMIT 1`, primaryPostingID).Scan(&accID)
			} else if payload.ClearanceID > 0 {
				_ = tx.QueryRowContext(ctx, `SELECT account_id FROM clearances WHERE id = ? LIMIT 1`, payload.ClearanceID).Scan(&accID)
			}
			_ = tx.QueryRowContext(ctx, `SELECT id FROM boxes WHERE kind = ? AND (? = 0 OR account_id = ?) ORDER BY id ASC LIMIT 1`,
				payload.TargetBoxKind, accID, accID).Scan(&payload.TargetBoxID)
		}

		if isSendMutationKind(kind) || kind == "comment" {
			_ = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'user_name'`).Scan(&payload.SenderName)
			_ = tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'user_email'`).Scan(&payload.SenderEmail)
			if payload.TopicID > 0 {
				_ = tx.QueryRowContext(ctx, `SELECT account_id FROM postings WHERE topic_id = ? LIMIT 1`, payload.TopicID).Scan(&payload.AccountID)
			}
			if payload.AccountID == 0 {
				_ = tx.QueryRowContext(ctx, `SELECT account_id FROM boxes WHERE account_id > 0 ORDER BY id ASC LIMIT 1`).Scan(&payload.AccountID)
			}
		}

		// Allocate negative temporary IDs as needed.
		switch kind {
		case "label_create":
			fid, err := store.NextTempIDTx(ctx, tx)
			if err != nil {
				return err
			}
			payload.TempFolderID = fid
			payload.FolderID = fid
		case "send_compose":
			pid, err := store.NextTempIDTx(ctx, tx)
			if err != nil {
				return err
			}
			tid, err := store.NextTempIDTx(ctx, tx)
			if err != nil {
				return err
			}
			eid, err := store.NextTempIDTx(ctx, tx)
			if err != nil {
				return err
			}
			payload.TempPostingID = pid
			payload.TempTopicID = tid
			payload.TempEntryID = eid
			_ = tx.QueryRowContext(ctx, `SELECT id FROM boxes WHERE kind = 'imbox' ORDER BY id ASC LIMIT 1`).Scan(&payload.BoxID)
			primaryPostingID = pid
		case "send_reply", "send_forward", "comment":
			eid, err := store.NextTempIDTx(ctx, tx)
			if err != nil {
				return err
			}
			payload.TempEntryID = eid
		case "sticky_create":
			sid, err := store.NextTempIDTx(ctx, tx)
			if err != nil {
				return err
			}
			payload.TempStickyID = sid
			payload.StickyID = sid
		case "sticky_update", "sticky_delete", "sticky_move":
			payload.StickyID = resolveMappedStickyIDTx(ctx, tx, payload.StickyID)
		}

		encoded, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		rec := store.PendingMutationRecord{
			ClientOpID:  clientOpID,
			Kind:        kind,
			PostingID:   primaryPostingID,
			TopicID:     payload.TopicID,
			ClearanceID: payload.ClearanceID,
			FolderID:    payload.FolderID,
			ContactID:   payload.ContactID,
			PayloadJSON: string(encoded),
			CreatedAt:   nowStr,
			Status:      "pending",
		}
		inserted, err := store.InsertPendingMutationTx(ctx, tx, &rec)
		if err != nil {
			return err
		}
		if !inserted && rec.PayloadJSON != "" {
			var existingPayload store.OutboxPayload
			if json.Unmarshal([]byte(rec.PayloadJSON), &existingPayload) == nil {
				payload = existingPayload
			}
		}
		if inserted {
			if err := store.ApplyOutboxOverlayTx(ctx, tx, rec); err != nil {
				return err
			}
		}
		// Keep local contact note/bundle/delivery hints in meta for immediate offline detail display.
		switch kind {
		case "contact_deliver":
			_, _ = tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES(?, ?)`,
				fmt.Sprintf("contact_delivery:%d", payload.ContactID), payload.Destination)
		case "contact_bundle":
			val := "0"
			if payload.Bundled != nil && *payload.Bundled {
				val = "1"
			}
			_, _ = tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES(?, ?)`,
				fmt.Sprintf("contact_bundled:%d", payload.ContactID), val)
		case "contact_note":
			noteVal := payload.NoteHTML
			if noteVal == "" {
				noteVal = htmlutil.FromMarkdown(strings.TrimSpace(payload.NoteMarkdown))
			}
			_, _ = tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES(?, ?)`,
				fmt.Sprintf("contact_note:%d", payload.ContactID), noteVal)
		case "sticky_create", "sticky_update", "sticky_delete", "sticky_move":
			if inserted {
				cached := loadCachedStickiesTx(ctx, tx)
				updated := applyStickyMutationToList(cached, kind, payload)
				if err := saveCachedStickiesTx(ctx, tx, updated); err != nil {
					return err
				}
			}
		}

		var cnt int
		_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_mutations WHERE status IN ('pending', 'in_flight')`).Scan(&cnt)
		res = MutationResult{
			OutboxID:      rec.ID,
			ClientOpID:    rec.ClientOpID,
			Kind:          kind,
			TempPostingID: payload.TempPostingID,
			TempTopicID:   payload.TempTopicID,
			TempEntryID:   payload.TempEntryID,
			TempFolderID:  payload.TempFolderID,
			TempStickyID:  payload.TempStickyID,
			PendingCount:  cnt,
		}
		return nil
	})
	if txErr != nil {
		return MutationResult{}, txErr
	}

	if isSendMutationKind(kind) && req.DraftID != "" && e.draftStore != nil {
		_ = e.draftStore.Delete(req.DraftID)
	}

	notifyBox := payload.TargetBoxKind
	if notifyBox == "" {
		switch kind {
		case "bubble_up":
			if payload.Slot == "now" {
				notifyBox = "imbox"
			} else {
				notifyBox = "bubblebox"
			}
		case "pop_bubble":
			notifyBox = "imbox"
		}
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", TopicID: payload.TopicID, BoxKind: notifyBox, Reason: kind}, true)
	e.scheduleNotify(ChangeEvent{Kind: "outbox", TopicID: payload.TopicID, Reason: "queued"}, true)
	return res, nil
}

// FlushOutbox processes pending mutations strictly FIFO (id ASC), coalescing safe
// redundant operations, remapping temp IDs, and reconciling conflicts/errors.
func (e *Engine) FlushOutbox(ctx context.Context) (OutboxFlushResult, error) {
	return e.flushOutbox(ctx, false)
}

func (e *Engine) flushOutbox(ctx context.Context, respectBackoff bool) (OutboxFlushResult, error) {
	if e == nil || e.store == nil || e.closed.Load() {
		return OutboxFlushResult{}, nil
	}
	res, sentSucceeded, err := e.flushOutboxLocked(ctx, respectBackoff)
	if sentSucceeded && e.syncer != nil && ctx.Err() == nil && !e.closed.Load() {
		refreshCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		e.syncer.SyncSentBestEffort(refreshCtx, false)
		cancel()
	}
	return res, err
}

func (e *Engine) flushOutboxLocked(ctx context.Context, respectBackoff bool) (OutboxFlushResult, bool, error) {
	e.outboxMu.Lock()
	defer e.outboxMu.Unlock()

	if e.closed.Load() || ctx.Err() != nil {
		return OutboxFlushResult{}, false, ctx.Err()
	}

	e.RecoverStaleInFlightSends(ctx)

	items, err := e.store.PendingMutations(ctx, "pending")
	if err != nil {
		return OutboxFlushResult{}, false, err
	}
	var result OutboxFlushResult
	if len(items) == 0 {
		return result, false, nil
	}

	sentSucceeded := false
	coalescedIDs := make(map[int64]bool)
	now := time.Now().UTC()

	for idx := 0; idx < len(items); idx++ {
		if ctx.Err() != nil || e.closed.Load() {
			break
		}
		// Reload latest row state in case an earlier RemapTempFolderID updated payload/folder_id.
		latestItems, lErr := e.store.PendingMutations(ctx, "pending")
		if lErr != nil {
			return result, sentSucceeded, lErr
		}
		var m *store.PendingMutationRecord
		for i := range latestItems {
			if latestItems[i].ID == items[idx].ID {
				m = &latestItems[i]
				break
			}
		}
		if m == nil || coalescedIDs[m.ID] {
			continue
		}

		if respectBackoff && m.NextRetryAt != "" {
			if retryAt, pErr := time.Parse(time.RFC3339, m.NextRetryAt); pErr == nil && retryAt.After(now) {
				result.Deferred++
				continue
			}
		}

		var p store.OutboxPayload
		_ = json.Unmarshal([]byte(m.PayloadJSON), &p)

		// Defer dependent sticky mutations while an earlier sticky_create for that temp ID is still pending.
		if (m.Kind == "sticky_update" || m.Kind == "sticky_delete" || m.Kind == "sticky_move") && p.StickyID < 0 {
			blockedByCreate := false
			for _, other := range latestItems {
				if other.ID >= m.ID || other.Kind != "sticky_create" {
					continue
				}
				var op store.OutboxPayload
				if json.Unmarshal([]byte(other.PayloadJSON), &op) == nil && (op.TempStickyID == p.StickyID || op.StickyID == p.StickyID) {
					blockedByCreate = true
					break
				}
			}
			if blockedByCreate {
				result.Deferred++
				continue
			}
		}

		// Safe local coalescing checks.
		if coalesced := e.tryCoalesceMutation(ctx, *m, p, latestItems, coalescedIDs); coalesced {
			result.Coalesced++
			result.Processed++
			continue
		}

		result.Processed++
		if isSendMutationKind(m.Kind) {
			if err := e.store.MarkMutationInFlight(ctx, m.ID); err != nil {
				return result, sentSucceeded, err
			}
			sendRes, sendErr := e.executeOutboxSend(ctx, p)
			if sendErr == nil {
				realTopicID := sendRes.TopicID
				if realTopicID == 0 {
					realTopicID = p.TopicID
				}
				_ = e.store.ReconcileOptimisticSendSuccess(ctx, m.ID, p, realTopicID)
				if realTopicID > 0 {
					_ = e.InvalidateTopic(ctx, realTopicID, "")
				}
				result.Succeeded++
				sentSucceeded = true
				e.scheduleNotify(ChangeEvent{Kind: "outbox", TopicID: realTopicID, Reason: "flushed"}, true)
				e.scheduleNotify(ChangeEvent{Kind: "mutation", TopicID: realTopicID, Reason: "send"}, true)
				continue
			}

			// Classify send error carefully to prevent both silent drops and duplicate sends:
			// 1) Pre-transmit local/dial error or clean caller/engine shutdown cancellation:
			//    zero HTTP bytes left the host (or engine stopped cleanly), so revert status
			//    back to 'pending' safely without duplicating into DraftStore.
			if isPreTransmitDialError(sendErr) || errors.Is(ctx.Err(), context.Canceled) || errors.Is(sendErr, context.Canceled) {
				dbCtx, cancelDB := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
				nextRetry := ""
				if ctx.Err() == nil && !errors.Is(sendErr, context.Canceled) {
					backoff := outboxBackoffForAttempt(m.Attempts + 1)
					nextRetry = time.Now().UTC().Add(backoff).Format(time.RFC3339)
				}
				_ = e.store.UpdateMutationRetry(dbCtx, m.ID, false, nextRetry, sendErr.Error())
				cancelDB()
				result.Deferred++
				if ctx.Err() == nil {
					e.scheduleNotify(ChangeEvent{Kind: "outbox", Reason: "retry_scheduled"}, false)
				}
				break
			}
			// 2) True post-write ambiguous timeout: move to DraftStore to avoid duplicate send.
			if ctx.Err() != nil || isAmbiguousSendTimeout(sendErr) {
				e.moveSendToDraftsAndRevert(ctx, *m, p, interruptedSendNotice, "send_interrupted")
				result.Failed++
				continue
			}
			if isRemoteNotFoundError(sendErr) {
				dbCtx, cancelDB := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
				_ = e.store.RevertOptimisticSend(dbCtx, m.ID, p, true, sendErr.Error())
				cancelDB()
				result.Succeeded++
				e.scheduleNotify(ChangeEvent{Kind: "outbox", TopicID: p.TopicID, Reason: "reconciled_deleted"}, true)
				continue
			}
			if isTransientOutboxError(sendErr) {
				// Note: MarkMutationInFlight already incremented attempts by 1.
				backoff := outboxBackoffForAttempt(m.Attempts + 1)
				nextRetry := time.Now().UTC().Add(backoff).Format(time.RFC3339)
				dbCtx, cancelDB := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
				_ = e.store.UpdateMutationRetry(dbCtx, m.ID, false, nextRetry, sendErr.Error())
				cancelDB()
				result.Deferred++
				e.scheduleNotify(ChangeEvent{Kind: "outbox", Reason: "retry_scheduled"}, false)
				// Preserve strict FIFO ordering when offline/transient error hits.
				break
			}
			// Permanent 4xx / CodeNotDelivered: move to DraftStore, revert optimistic entry, emit UI notice.
			errMsg := apierr.AsError(sendErr).Message
			e.moveSendToDraftsAndRevert(ctx, *m, p, fmt.Sprintf("Send failed (%s); moved to Drafts", errMsg), "send_failed")
			result.Failed++
			continue
		}

		// Non-send mutations.
		execErr := e.executeOutboxNonSend(ctx, *m, p)
		if execErr == nil {
			if m.Kind != "label_create" {
				// label_create already deleted its outbox row inside RemapTempFolderID.
				_ = e.store.DeletePendingMutation(ctx, m.ID)
			}
			result.Succeeded++
			e.scheduleNotify(ChangeEvent{Kind: "outbox", TopicID: p.TopicID, Reason: "flushed"}, true)
			continue
		}

		if isRemoteNotFoundError(execErr) {
			e.reconcileNonSendRemoteDelete(ctx, *m, p)
			_ = e.store.DeletePendingMutation(ctx, m.ID)
			result.Succeeded++
			e.scheduleNotify(ChangeEvent{Kind: "outbox", TopicID: p.TopicID, Reason: "reconciled_deleted"}, true)
			continue
		}

		if isTransientOutboxError(execErr) {
			backoff := outboxBackoffForAttempt(m.Attempts + 1)
			nextRetry := time.Now().UTC().Add(backoff).Format(time.RFC3339)
			_ = e.store.UpdateMutationRetry(ctx, m.ID, true, nextRetry, execErr.Error())
			result.Deferred++
			e.scheduleNotify(ChangeEvent{Kind: "outbox", Reason: "retry_scheduled"}, false)
			break
		}

		// Permanent 4xx error.
		errMsg := apierr.AsError(execErr).Message
		_ = e.store.MarkMutationFailedPermanent(ctx, m.ID, errMsg)
		result.Failed++
		e.scheduleNotify(ChangeEvent{Kind: "outbox", TopicID: p.TopicID, Reason: "error:" + errMsg}, true)
	}

	remaining, _ := e.store.ActiveOutboxCount(ctx)
	result.Remaining = remaining
	return result, sentSucceeded, nil
}

func (e *Engine) tryCoalesceMutation(ctx context.Context, m store.PendingMutationRecord, p store.OutboxPayload, all []store.PendingMutationRecord, coalescedIDs map[int64]bool) bool {
	switch m.Kind {
	case "label_create":
		fid := m.FolderID
		if fid == 0 {
			fid = p.TempFolderID
		}
		if fid < 0 {
			hasRefs, err := e.store.HasPostingFolderRefs(ctx, fid)
			if err == nil && !hasRefs {
				_ = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
					_, _ = tx.ExecContext(ctx, `DELETE FROM folders WHERE id = ?`, fid)
					_, _ = tx.ExecContext(ctx, `DELETE FROM pending_mutations WHERE id = ?`, m.ID)
					return nil
				})
				// Also coalesce any label_add/label_remove rows referencing this dead temp folder.
				for _, other := range all {
					if other.ID > m.ID && other.FolderID == fid && (other.Kind == "label_add" || other.Kind == "label_remove") {
						coalescedIDs[other.ID] = true
						_ = e.store.DeletePendingMutation(ctx, other.ID)
					}
				}
				return true
			}
		}

	case "sticky_create":
		sid := p.TempStickyID
		if sid == 0 {
			sid = p.StickyID
		}
		if sid < 0 {
			var deleteRowID int64
			for _, other := range all {
				if other.ID <= m.ID || other.Kind != "sticky_delete" {
					continue
				}
				var op store.OutboxPayload
				if json.Unmarshal([]byte(other.PayloadJSON), &op) == nil && op.StickyID == sid {
					deleteRowID = other.ID
					break
				}
			}
			interveningOtherMove := false
			if deleteRowID > 0 {
				for _, other := range all {
					if other.ID <= m.ID || other.ID >= deleteRowID || other.Kind != "sticky_move" {
						continue
					}
					var op store.OutboxPayload
					if json.Unmarshal([]byte(other.PayloadJSON), &op) == nil && op.StickyID != sid {
						interveningOtherMove = true
						break
					}
				}
			}
			if deleteRowID > 0 && !interveningOtherMove {
				_ = e.store.DeletePendingMutation(ctx, m.ID)
				for _, other := range all {
					if other.ID <= m.ID || other.ID > deleteRowID {
						continue
					}
					switch other.Kind {
					case "sticky_update", "sticky_delete", "sticky_move":
						var op store.OutboxPayload
						if json.Unmarshal([]byte(other.PayloadJSON), &op) == nil && op.StickyID == sid {
							coalescedIDs[other.ID] = true
							_ = e.store.DeletePendingMutation(ctx, other.ID)
						}
					}
				}
				return true
			}
		}

	case "seen":
		// If a subsequent seen or trash on the exact same single posting exists, drop this superseded row.
		if len(p.PostingIDs) == 1 {
			pid := p.PostingIDs[0]
			for _, other := range all {
				if other.ID <= m.ID {
					continue
				}
				if other.Kind != "seen" && other.Kind != "trash" {
					continue
				}
				var op store.OutboxPayload
				if json.Unmarshal([]byte(other.PayloadJSON), &op) == nil {
					if containsID(op.PostingIDs, pid) && (other.Kind == "trash" || len(op.PostingIDs) == 1) {
						_ = e.store.DeletePendingMutation(ctx, m.ID)
						return true
					}
				}
			}
		}

	case "label_add":
		if len(p.PostingIDs) == 1 && m.ID > 0 {
			pid := p.PostingIDs[0]
			for _, other := range all {
				if other.ID <= m.ID || coalescedIDs[other.ID] {
					continue
				}
				if other.Kind == "label_remove" {
					var op store.OutboxPayload
					if json.Unmarshal([]byte(other.PayloadJSON), &op) == nil {
						if len(op.PostingIDs) == 1 && op.PostingIDs[0] == pid && op.FolderID == p.FolderID {
							coalescedIDs[other.ID] = true
							_ = e.store.DeletePendingMutation(ctx, m.ID)
							_ = e.store.DeletePendingMutation(ctx, other.ID)
							return true
						}
					}
				}
				// Stop scanning if another label_add/remove touches same pair.
				if other.Kind == "label_add" && other.FolderID == p.FolderID {
					break
				}
			}
		}
	}
	return false
}

func (e *Engine) executeOutboxSend(ctx context.Context, p store.OutboxPayload) (SendMessageResult, error) {
	return e.SendMessage(ctx, SendMessageRequest{
		Kind:            p.Kind,
		TopicID:         p.TopicID,
		EntryID:         p.EntryID,
		From:            p.From,
		ActingSenderID:  p.ActingSenderID,
		To:              p.To,
		CC:              p.CC,
		BCC:             p.BCC,
		Subject:         p.Subject,
		BodyMarkdown:    p.BodyMarkdown,
		BodyHTML:        p.BodyHTML,
		AttachmentPaths: p.AttachmentPaths,
		DraftID:         "", // Draft already managed by outbox
		NoNameTag:       p.NoNameTag,
	})
}

func (e *Engine) executeOutboxNonSend(ctx context.Context, m store.PendingMutationRecord, p store.OutboxPayload) error {
	switch m.Kind {
	case "seen":
		seen := true
		if p.Seen != nil {
			seen = *p.Seen
		}
		client, err := e.clientForPostings(ctx, p.PostingIDs)
		if err != nil {
			return err
		}
		if seen {
			return apierr.FromSDK(client.Postings().MarkSeen(ctx, p.PostingIDs))
		}
		return apierr.FromSDK(client.Postings().MarkUnseen(ctx, p.PostingIDs))

	case "move":
		client, err := e.clientForPostings(ctx, p.PostingIDs)
		if err != nil {
			return err
		}
		boxID := p.TargetBoxID
		if boxID <= 0 {
			boxID, err = e.resolveBoxID(ctx, client, p.PostingIDs[0], p.TargetBoxKind)
			if err != nil {
				return err
			}
		}
		return apierr.FromSDK(client.Postings().Move(ctx, boxID, p.PostingIDs...))

	case "trash":
		client, err := e.clientForPostings(ctx, p.PostingIDs)
		if err != nil {
			return err
		}
		return apierr.FromSDK(client.Postings().MoveToTrash(ctx, p.PostingIDs...))

	case "bubble_up":
		client, err := e.clientForPostings(ctx, p.PostingIDs)
		if err != nil {
			return err
		}
		replayDay := time.Now().UTC().Format("2006-01-02")
		if p.Slot != "now" && p.Slot != "on_date" && p.BubbleUpAt != "" {
			if createdAt, cErr := time.Parse(time.RFC3339, p.CreatedAt); cErr == nil &&
				createdAt.UTC().Format("2006-01-02") != replayDay {
				if scheduledAt, sErr := time.Parse(time.RFC3339, p.BubbleUpAt); sErr == nil {
					return apierr.FromSDK(client.Postings().ScheduleBubbleUp(ctx, scheduledAt.UTC().Format("2006-01-02"), p.PostingIDs...))
				}
			}
		}
		switch p.Slot {
		case "now":
			return apierr.FromSDK(client.Postings().BubbleUpNow(ctx, p.PostingIDs...))
		case "later_today":
			return apierr.FromSDK(client.Postings().ScheduleBubbleUpFor(ctx, hey.BubbleUpLaterToday, p.PostingIDs...))
		case "tomorrow":
			return apierr.FromSDK(client.Postings().ScheduleBubbleUpFor(ctx, hey.BubbleUpTomorrow, p.PostingIDs...))
		case "weekend":
			return apierr.FromSDK(client.Postings().ScheduleBubbleUpFor(ctx, hey.BubbleUpThisWeekend, p.PostingIDs...))
		case "next_week":
			return apierr.FromSDK(client.Postings().ScheduleBubbleUpFor(ctx, hey.BubbleUpNextWeek, p.PostingIDs...))
		case "on_date":
			return apierr.FromSDK(client.Postings().ScheduleBubbleUp(ctx, p.OnDate, p.PostingIDs...))
		}
		return apierr.ErrUsage("unknown bubble_up slot: " + p.Slot)

	case "pop_bubble":
		client, err := e.clientForPostings(ctx, p.PostingIDs)
		if err != nil {
			return err
		}
		return apierr.FromSDK(client.Postings().CancelBubbleUp(ctx, p.PostingIDs...))

	case "screen":
		var accID int64
		if e.readDB != nil {
			_ = e.readDB.QueryRowContext(ctx, `SELECT account_id FROM clearances WHERE id = ? LIMIT 1`, p.ClearanceID).Scan(&accID)
		}
		client, err := e.syncer.ClientForAccount(ctx, accID)
		if err != nil {
			return err
		}
		var opts hey.ScreenOptions
		if p.Decision == hey.ClearanceApproved && p.TargetBoxKind != "" {
			boxID := p.TargetBoxID
			if boxID <= 0 {
				boxID, err = e.resolveBoxIDForAccount(ctx, client, accID, p.TargetBoxKind)
				if err != nil {
					return err
				}
			}
			opts.DesignationBoxID = boxID
		}
		_, err = client.Clearances().Screen(ctx, p.ClearanceID, p.Decision, opts)
		return apierr.FromSDK(err)

	case "label_add":
		if p.FolderID <= 0 {
			return apierr.ErrUsage("unresolved folder_id for label_add")
		}
		client, err := e.clientForPostings(ctx, p.PostingIDs)
		if err != nil {
			return err
		}
		return apierr.FromSDK(client.Postings().File(ctx, p.FolderID, p.PostingIDs...))

	case "label_remove":
		if p.FolderID < 0 {
			return nil
		}
		client, err := e.clientForPostings(ctx, p.PostingIDs)
		if err != nil {
			return err
		}
		return apierr.FromSDK(client.Postings().Unfile(ctx, p.FolderID, p.PostingIDs...))

	case "label_create":
		client, err := e.clientForPostings(ctx, p.PostingIDs)
		if err != nil {
			return err
		}
		// Only pass positive posting IDs that still exist on server.
		var validPIDs []int64
		for _, pid := range p.PostingIDs {
			if pid > 0 {
				validPIDs = append(validPIDs, pid)
			}
		}
		if len(validPIDs) == 0 {
			return apierr.ErrUsage("label_create requires at least one synced posting")
		}
		createErr := client.Postings().CreateFolder(ctx, p.Name, validPIDs...)
		if createErr != nil {
			cliErr := apierr.FromSDK(createErr)
			var ae *apierr.Error
			if !errors.As(cliErr, &ae) || ae.HTTPStatus != http.StatusUnprocessableEntity {
				return cliErr
			}
			// 422 duplicate label name: look up existing label case-insensitively and file under it.
			listed, listErr := internalfolders.List(ctx, client)
			if listErr != nil {
				return apierr.FromSDK(listErr)
			}
			var existingID int64
			var existingName string
			for _, f := range listed {
				if strings.EqualFold(f.Name, p.Name) {
					existingID = f.ID
					existingName = f.Name
					break
				}
			}
			if existingID <= 0 {
				return cliErr
			}
			if fileErr := client.Postings().File(ctx, existingID, validPIDs...); fileErr != nil {
				return apierr.FromSDK(fileErr)
			}
			e.clearDirectoryCaches()
			return e.store.RemapTempFolderID(ctx, p.TempFolderID, existingID, existingName, m.ID)
		}

		// Created successfully -> resolve server folder ID via folders.List and remap temp ID.
		e.clearDirectoryCaches()
		listed, listErr := internalfolders.List(ctx, client)
		if listErr != nil {
			return apierr.FromSDK(listErr)
		}
		var realID int64
		var realName string
		records := make([]store.FolderRecord, 0, len(listed))
		for _, f := range listed {
			records = append(records, store.FolderRecord{ID: f.ID, Name: f.Name})
			if strings.EqualFold(f.Name, p.Name) {
				realID = f.ID
				realName = f.Name
			}
		}
		if len(records) > 0 {
			_ = e.store.UpsertFolders(ctx, records)
		}
		if realID <= 0 {
			return fmt.Errorf("created label %q not returned by folders list", p.Name)
		}
		return e.store.RemapTempFolderID(ctx, p.TempFolderID, realID, realName, m.ID)

	case "rename":
		sdk := e.sdk()
		if sdk == nil {
			return errors.New("SDK client is not initialized")
		}
		return apierr.FromSDK(sdk.Topics().Rename(ctx, p.TopicID, p.Name))

	case "comment":
		sdk := e.sdk()
		if sdk == nil {
			return errors.New("SDK client is not initialized")
		}
		var accID int64
		if e.readDB != nil {
			_ = e.readDB.QueryRowContext(ctx, `SELECT account_id FROM postings WHERE topic_id = ? LIMIT 1`, p.TopicID).Scan(&accID)
		}
		client, err := e.syncer.ClientForAccount(ctx, accID)
		if err != nil {
			return err
		}
		if _, err := client.Topics().CreateComment(ctx, p.TopicID, p.BodyHTML); err != nil {
			return apierr.FromSDK(err)
		}
		// Remove optimistic negative entry and invalidate topic so real comment hydrates.
		_ = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
			if p.TempEntryID < 0 {
				_, _ = tx.ExecContext(ctx, `DELETE FROM entries WHERE id = ?`, p.TempEntryID)
			}
			_, _ = tx.ExecContext(ctx, `UPDATE postings SET hydrated = 0 WHERE topic_id = ?`, p.TopicID)
			return nil
		})
		return nil

	case "contact_deliver":
		sdk := e.sdk()
		if sdk == nil {
			return errors.New("SDK client is not initialized")
		}
		if p.Destination == "screened-out" {
			return apierr.FromSDK(sdk.Contacts().Screen(ctx, p.ContactID, hey.ClearanceDenied))
		}
		boxKind := canonicalBoxKind(p.Destination)
		boxID, err := e.resolveBoxIDForAccount(ctx, sdk, 0, boxKind)
		if err != nil {
			return err
		}
		return apierr.FromSDK(sdk.Designations().Create(ctx, boxID, p.ContactID))

	case "contact_bundle":
		sdk := e.sdk()
		if sdk == nil {
			return errors.New("SDK client is not initialized")
		}
		if p.Bundled == nil || *p.Bundled {
			return apierr.FromSDK(sdk.Contacts().Bundle(ctx, p.ContactID))
		}
		return apierr.FromSDK(sdk.Contacts().Unbundle(ctx, p.ContactID))

	case "contact_note":
		sdk := e.sdk()
		if sdk == nil {
			return errors.New("SDK client is not initialized")
		}
		content := p.NoteHTML
		if content == "" {
			content = htmlutil.FromMarkdown(strings.TrimSpace(p.NoteMarkdown))
		} else {
			content = htmlutil.UnwrapTrixContent(strings.TrimSpace(content))
		}
		if content == "" {
			return apierr.FromSDK(sdk.Contacts().DeleteNote(ctx, p.ContactID))
		}
		_, err := sdk.Contacts().SetNote(ctx, p.ContactID, content)
		return apierr.FromSDK(err)

	case "sticky_create":
		sdk := e.sdk()
		if sdk == nil {
			return errors.New("SDK client is not initialized")
		}
		created, err := sdk.Stickies().Create(ctx, p.StickyBody, p.StickySize)
		if err != nil {
			return apierr.FromSDK(err)
		}
		if created != nil && created.Id > 0 && p.TempStickyID < 0 {
			dto := stickyFromGenerated(*created)
			if remapErr := e.store.RemapTempStickyID(ctx, p.TempStickyID, created.Id, dto.CreatedAt, dto.UpdatedAt, m.ID); remapErr != nil {
				return remapErr
			}
			e.scheduleNotify(ChangeEvent{Kind: "stickies", Reason: "sticky_create"}, false)
		}
		return nil

	case "sticky_update":
		sdk := e.sdk()
		if sdk == nil {
			return errors.New("SDK client is not initialized")
		}
		if p.StickyID <= 0 {
			return apierr.ErrUsage("sticky_update requires a synced sticky_id")
		}
		updated, err := sdk.Stickies().Update(ctx, p.StickyID, p.StickyBody, p.StickySize)
		if err != nil {
			return apierr.FromSDK(err)
		}
		if updated != nil && updated.Id > 0 {
			dto := stickyFromGenerated(*updated)
			_ = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
				cached := loadCachedStickiesTx(ctx, tx)
				for i := range cached {
					if cached[i].ID == dto.ID {
						if dto.UpdatedAt != "" {
							cached[i].UpdatedAt = dto.UpdatedAt
						}
						return saveCachedStickiesTx(ctx, tx, cached)
					}
				}
				return nil
			})
		}
		return nil

	case "sticky_delete":
		sdk := e.sdk()
		if sdk == nil {
			return errors.New("SDK client is not initialized")
		}
		if p.StickyID <= 0 {
			return nil
		}
		return apierr.FromSDK(sdk.Stickies().Delete(ctx, p.StickyID))

	case "sticky_move":
		sdk := e.sdk()
		if sdk == nil {
			return errors.New("SDK client is not initialized")
		}
		if p.StickyID <= 0 || p.StickyPosition == nil {
			return apierr.ErrUsage("sticky_move requires a synced sticky_id and position")
		}
		return apierr.FromSDK(sdk.Stickies().Move(ctx, p.StickyID, *p.StickyPosition))

	default:
		return apierr.ErrUsage("unknown mutation kind: " + m.Kind)
	}
}

func (e *Engine) reconcileNonSendRemoteDelete(ctx context.Context, m store.PendingMutationRecord, p store.OutboxPayload) {
	switch m.Kind {
	case "screen":
		if p.ClearanceID > 0 {
			_ = e.store.DeleteClearances(ctx, []int64{p.ClearanceID})
		}
	case "move", "seen", "trash", "bubble_up", "pop_bubble", "label_add", "label_remove":
		if len(p.PostingIDs) > 0 {
			_ = e.store.DeletePostings(ctx, p.PostingIDs)
		}
	case "comment":
		if p.TempEntryID < 0 {
			_ = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
				_, _ = tx.ExecContext(ctx, `DELETE FROM entries WHERE id = ?`, p.TempEntryID)
				return nil
			})
		}
	case "sticky_update", "sticky_delete", "sticky_move":
		if p.StickyID != 0 {
			_ = e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
				cached := loadCachedStickiesTx(ctx, tx)
				updated := applyStickyMutationToList(cached, "sticky_delete", store.OutboxPayload{StickyID: p.StickyID})
				return saveCachedStickiesTx(ctx, tx, updated)
			})
			e.scheduleNotify(ChangeEvent{Kind: "stickies", Reason: "remote_delete"}, false)
		}
	}
}

func outboxBackoffForAttempt(attempt int) time.Duration {
	if attempt <= 1 {
		return outboxMinBackoff
	}
	d := outboxMinBackoff
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= outboxMaxBackoff {
			return outboxMaxBackoff
		}
	}
	return d
}

func isRemoteNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	var ae *apierr.Error
	if errors.As(err, &ae) {
		return ae.Code == apierr.CodeNotFound || ae.HTTPStatus == http.StatusNotFound || ae.HTTPStatus == http.StatusGone
	}
	return false
}

func isPreTransmitDialError(err error) bool {
	if err == nil {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.EHOSTUNREACH)
}

func isAmbiguousSendTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func isTransientOutboxError(err error) bool {
	if err == nil {
		return false
	}
	var ae *apierr.Error
	if errors.As(err, &ae) {
		if ae.Code == apierr.CodeNetwork {
			return true
		}
		if ae.HTTPStatus == http.StatusTooManyRequests || ae.HTTPStatus >= 500 {
			return true
		}
		if ae.Code == apierr.CodeUsage || ae.Code == apierr.CodeAuth || ae.Code == apierr.CodeNotDelivered {
			return false
		}
		if ae.HTTPStatus >= 400 && ae.HTTPStatus < 500 {
			return false
		}
	}
	var ne net.Error
	return errors.As(err, &ne)
}

func containsID(ids []int64, target int64) bool {
	for _, id := range ids {
		if id == target {
			return true
		}
	}
	return false
}
