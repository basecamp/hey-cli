package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

func (s *Store) UpsertBoxes(ctx context.Context, boxes []BoxRecord) error {
	if len(boxes) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO boxes(id, account_id, kind, name, next_history_url, next_incremental_url, feed_since, feed_version, sync_gen, fully_synced, synced_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				account_id = excluded.account_id, kind = excluded.kind, name = excluded.name,
				next_history_url = COALESCE(NULLIF(excluded.next_history_url, ''), boxes.next_history_url),
				next_incremental_url = COALESCE(NULLIF(excluded.next_incremental_url, ''), boxes.next_incremental_url),
				feed_since = COALESCE(NULLIF(excluded.feed_since, ''), boxes.feed_since),
				feed_version = COALESCE(NULLIF(excluded.feed_version, ''), boxes.feed_version),
				sync_gen = MAX(boxes.sync_gen, excluded.sync_gen),
				fully_synced = MAX(boxes.fully_synced, excluded.fully_synced),
				synced_at = COALESCE(NULLIF(excluded.synced_at, ''), boxes.synced_at)
		`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for _, b := range boxes {
			if _, execErr := stmt.ExecContext(ctx,
				b.ID, b.AccountID, b.Kind, b.Name, b.NextHistoryURL, b.NextIncrementalURL,
				b.FeedSince, b.FeedVersion, b.SyncGen, boolToInt(b.FullySynced), b.SyncedAt,
			); execErr != nil {
				return fmt.Errorf("upsert box %d: %w", b.ID, execErr)
			}
		}
		return nil
	})
}

func (s *Store) ResetBoxSync(ctx context.Context, boxID int64) (int64, error) {
	var newGen int64
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if _, execErr := tx.ExecContext(ctx, `UPDATE boxes SET fully_synced = 0, next_history_url = '', sync_gen = sync_gen + 1 WHERE id = ?`, boxID); execErr != nil {
			return execErr
		}
		if scanErr := tx.QueryRowContext(ctx, `SELECT sync_gen FROM boxes WHERE id = ?`, boxID).Scan(&newGen); scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
			return scanErr
		}
		return nil
	})
	return newGen, err
}

func (s *Store) CommitBoxPage(ctx context.Context, c BoxPageCommit) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		active, err := loadActiveOutboxTx(ctx, tx)
		if err != nil {
			return err
		}
		syncGen := c.SyncGen
		if syncGen == 0 && c.BoxID > 0 {
			if scanErr := tx.QueryRowContext(ctx, `SELECT sync_gen FROM boxes WHERE id = ?`, c.BoxID).Scan(&syncGen); scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
				return scanErr
			}
		}
		touched, err := upsertPostingsTx(ctx, tx, c.Postings, syncGen)
		if err != nil {
			return err
		}
		if c.BoxID > 0 {
			if _, execErr := tx.ExecContext(ctx, `
				UPDATE boxes SET
					next_history_url = ?,
					next_incremental_url = COALESCE(NULLIF(?, ''), next_incremental_url),
					feed_since = CASE WHEN ? = 1 AND ? <> '' THEN ? ELSE feed_since END,
					feed_version = CASE WHEN ? = 1 AND ? <> '' THEN ? ELSE feed_version END,
					fully_synced = MAX(fully_synced, ?),
					synced_at = COALESCE(NULLIF(?, ''), synced_at)
				WHERE id = ?
			`, c.NextHistoryURL, c.NextIncrementalURL,
				boolToInt(c.SetFeedCheckpoint), c.FeedSince, c.FeedSince,
				boolToInt(c.SetFeedCheckpoint), c.FeedVersion, c.FeedVersion,
				boolToInt(c.FullySynced), c.SyncedAt, c.BoxID); execErr != nil {
				return execErr
			}
		}
		if c.Reconcile && c.BoxID > 0 && syncGen > 0 {
			where := `box_id = ? AND resync_gen < ? AND id > 0`
			if inList := formatIDInList(active.postingIDs); inList != "" {
				where += ` AND id NOT IN (` + inList + `)`
			}
			pruned, qErr := queryInt64sTx(ctx, tx, `SELECT DISTINCT topic_id FROM postings WHERE `+where+` AND topic_id > 0`, c.BoxID, syncGen)
			if qErr != nil {
				return qErr
			}
			if _, pfErr := tx.ExecContext(ctx, `DELETE FROM posting_folders WHERE posting_id IN (SELECT id FROM postings WHERE `+where+`)`, c.BoxID, syncGen); pfErr != nil {
				return pfErr
			}
			if _, delErr := tx.ExecContext(ctx, `DELETE FROM postings WHERE `+where, c.BoxID, syncGen); delErr != nil {
				return delErr
			}
			if pruneErr := pruneOrphanedFTSTx(ctx, tx, pruned); pruneErr != nil {
				return pruneErr
			}
		}
		if overlayErr := reapplyOutboxOverlaysTx(ctx, tx, active); overlayErr != nil {
			return overlayErr
		}
		return rebuildFTSSetTx(ctx, tx, touched)
	})
}

// CommitSentPage atomically upserts the synthetic sentbox row in boxes, upserts
// Sent postings (preserving existing Imbox/Trailbox rows for shared topic_ids),
// marks already-hydrated topics hydrated=1, optionally reconciles stale sentbox
// rows on full sync completion, re-applies active outbox overlays, and updates FTS.
func (s *Store) CommitSentPage(ctx context.Context, c SentPageCommit) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		active, err := loadActiveOutboxTx(ctx, tx)
		if err != nil {
			return err
		}
		syncGen := c.SyncGen
		if syncGen == 0 {
			if scanErr := tx.QueryRowContext(ctx, `SELECT sync_gen FROM boxes WHERE id = ?`, SentBoxID).Scan(&syncGen); scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
				return scanErr
			}
		}
		if _, execErr := tx.ExecContext(ctx, `
			INSERT INTO boxes(id, account_id, kind, name, next_history_url, next_incremental_url, feed_since, feed_version, sync_gen, fully_synced, synced_at)
			VALUES(?, 0, ?, 'Sent', ?, '', '', '', ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				kind = excluded.kind,
				name = excluded.name,
				next_history_url = excluded.next_history_url,
				sync_gen = MAX(boxes.sync_gen, excluded.sync_gen),
				fully_synced = excluded.fully_synced,
				synced_at = COALESCE(NULLIF(excluded.synced_at, ''), boxes.synced_at)
		`, SentBoxID, BoxKindSent, c.NextHistoryURL, syncGen, boolToInt(c.FullySynced), c.SyncedAt); execErr != nil {
			return fmt.Errorf("upsert sentbox: %w", execErr)
		}

		touched, err := upsertPostingsTx(ctx, tx, c.Postings, syncGen)
		if err != nil {
			return err
		}
		if len(c.Postings) > 0 {
			updStmt, updErr := tx.PrepareContext(ctx, `UPDATE postings SET updated_at = ? WHERE id = ? AND updated_at <> ?`)
			if updErr != nil {
				return updErr
			}
			for _, p := range c.Postings {
				if p.ActiveAt != "" {
					if _, execErr := updStmt.ExecContext(ctx, p.ActiveAt, p.ID, p.ActiveAt); execErr != nil {
						_ = updStmt.Close()
						return execErr
					}
				}
			}
			_ = updStmt.Close()

			if _, hErr := tx.ExecContext(ctx, `
				UPDATE postings SET hydrated = 1
				WHERE box_kind = 'sentbox' AND hydrated = 0 AND topic_id > 0
				  AND EXISTS (SELECT 1 FROM entries e WHERE e.topic_id = postings.topic_id AND e.has_body = 1)
			`); hErr != nil {
				return hErr
			}
		}

		if c.Reconcile && syncGen > 0 {
			where := `box_kind = 'sentbox' AND box_id = ? AND resync_gen < ?`
			if inList := formatIDInList(active.postingIDs); inList != "" {
				where += ` AND id NOT IN (` + inList + `)`
			}
			pruned, qErr := queryInt64sTx(ctx, tx, `SELECT DISTINCT topic_id FROM postings WHERE `+where+` AND topic_id > 0`, SentBoxID, syncGen)
			if qErr != nil {
				return qErr
			}
			if _, delErr := tx.ExecContext(ctx, `DELETE FROM postings WHERE `+where, SentBoxID, syncGen); delErr != nil {
				return delErr
			}
			if pruneErr := pruneOrphanedFTSTx(ctx, tx, pruned); pruneErr != nil {
				return pruneErr
			}
		}

		if overlayErr := reapplyOutboxOverlaysTx(ctx, tx, active); overlayErr != nil {
			return overlayErr
		}
		return rebuildFTSSetTx(ctx, tx, touched)
	})
}

func (s *Store) ApplyFeedBatch(ctx context.Context, b FeedBatchCommit) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		active, err := loadActiveOutboxTx(ctx, tx)
		if err != nil {
			return err
		}
		var syncGen int64
		var storedFeedSince string
		if b.BoxID > 0 {
			if scanErr := tx.QueryRowContext(ctx, `SELECT sync_gen, feed_since FROM boxes WHERE id = ?`, b.BoxID).Scan(&syncGen, &storedFeedSince); scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
				return scanErr
			}
		}
		touched, err := upsertPostingsTx(ctx, tx, b.Upserts, syncGen)
		if err != nil {
			return err
		}
		deletes := filterProtectedIDs(b.Deletes, active.postingIDs)
		if len(deletes) > 0 {
			if delErr := deletePostingsTx(ctx, tx, deletes); delErr != nil {
				return delErr
			}
		}
		if b.BoxID > 0 && b.NextFeedSince != "" && (storedFeedSince == "" || b.BatchStartSince == "" || storedFeedSince >= b.BatchStartSince) {
			if _, execErr := tx.ExecContext(ctx, `
				UPDATE boxes SET feed_since = ?, feed_version = COALESCE(NULLIF(?, ''), feed_version), synced_at = COALESCE(NULLIF(?, ''), synced_at) WHERE id = ?
			`, b.NextFeedSince, b.NextFeedVersion, b.SyncedAt, b.BoxID); execErr != nil {
				return execErr
			}
		}
		if overlayErr := reapplyOutboxOverlaysTx(ctx, tx, active); overlayErr != nil {
			return overlayErr
		}
		return rebuildFTSSetTx(ctx, tx, touched)
	})
}

func upsertPostingsTx(ctx context.Context, tx *sql.Tx, postings []PostingRecord, syncGen int64) (map[int64]bool, error) {
	if len(postings) == 0 {
		return nil, nil
	}
	prevStmt, err := tx.PrepareContext(ctx, `SELECT topic_id, subject, sender_name, alternative_sender_name, sender_email, summary FROM postings WHERE id = ?`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = prevStmt.Close() }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO postings(
			id, account_id, box_id, box_kind, topic_id, kind, subject, summary,
			sender_name, alternative_sender_name, sender_email, sender_contact_id, sender_avatar_url,
			sender_avatar_color, sender_avatar_path, seen, bundled, bubbled_up, bubble_up_at, bubble_up_surprise, active_at,
			created_at, entry_count, has_attachments, blocked_trackers, app_url, hydrated, resync_gen
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			account_id = excluded.account_id, box_id = excluded.box_id, box_kind = excluded.box_kind,
			topic_id = excluded.topic_id, kind = excluded.kind, subject = excluded.subject, summary = excluded.summary,
			sender_name = excluded.sender_name, alternative_sender_name = excluded.alternative_sender_name, sender_email = excluded.sender_email,
			sender_contact_id = excluded.sender_contact_id, sender_avatar_url = excluded.sender_avatar_url,
			sender_avatar_color = excluded.sender_avatar_color,
			sender_avatar_path = CASE
				WHEN excluded.sender_avatar_path <> '' THEN excluded.sender_avatar_path
				WHEN excluded.sender_avatar_url <> '' AND excluded.sender_avatar_url <> postings.sender_avatar_url THEN ''
				ELSE postings.sender_avatar_path
			END,
			seen = excluded.seen, bundled = excluded.bundled, bubbled_up = excluded.bubbled_up, bubble_up_at = excluded.bubble_up_at,
			bubble_up_surprise = excluded.bubble_up_surprise, active_at = excluded.active_at,
			created_at = excluded.created_at, entry_count = excluded.entry_count,
			has_attachments = excluded.has_attachments, blocked_trackers = excluded.blocked_trackers, app_url = excluded.app_url,
			hydrated = CASE WHEN excluded.entry_count > postings.entry_count OR excluded.active_at > postings.active_at THEN 0 ELSE MAX(postings.hydrated, excluded.hydrated) END,
			resync_gen = MAX(postings.resync_gen, excluded.resync_gen)
		WHERE postings.account_id <> excluded.account_id
			OR postings.box_id <> excluded.box_id
			OR postings.box_kind <> excluded.box_kind
			OR postings.topic_id <> excluded.topic_id
			OR postings.kind <> excluded.kind
			OR postings.subject <> excluded.subject
			OR postings.summary <> excluded.summary
			OR postings.sender_name <> excluded.sender_name
			OR postings.alternative_sender_name <> excluded.alternative_sender_name
			OR postings.sender_email <> excluded.sender_email
			OR postings.sender_contact_id <> excluded.sender_contact_id
			OR postings.sender_avatar_url <> excluded.sender_avatar_url
			OR postings.sender_avatar_color <> excluded.sender_avatar_color
			OR (excluded.sender_avatar_path <> '' AND postings.sender_avatar_path <> excluded.sender_avatar_path)
			OR postings.seen <> excluded.seen
			OR postings.bundled <> excluded.bundled
			OR postings.bubbled_up <> excluded.bubbled_up
			OR postings.bubble_up_at <> excluded.bubble_up_at
			OR postings.bubble_up_surprise <> excluded.bubble_up_surprise
			OR postings.active_at <> excluded.active_at
			OR postings.created_at <> excluded.created_at
			OR postings.entry_count <> excluded.entry_count
			OR postings.has_attachments <> excluded.has_attachments
			OR postings.blocked_trackers <> excluded.blocked_trackers
			OR postings.app_url <> excluded.app_url
			OR (excluded.hydrated = 1 AND postings.hydrated = 0)
			OR excluded.resync_gen > postings.resync_gen
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close() }()

	touched := make(map[int64]bool, len(postings))
	for _, p := range postings {
		var oldTopicID int64
		var oldSubject, oldSenderName, oldAltSenderName, oldSenderEmail, oldSummary string
		scanErr := prevStmt.QueryRowContext(ctx, p.ID).Scan(&oldTopicID, &oldSubject, &oldSenderName, &oldAltSenderName, &oldSenderEmail, &oldSummary)
		var ftsDirty bool
		switch {
		case errors.Is(scanErr, sql.ErrNoRows):
			ftsDirty = true
		case scanErr != nil:
			return nil, fmt.Errorf("read existing posting %d: %w", p.ID, scanErr)
		default:
			ftsDirty = oldTopicID != p.TopicID || oldSubject != p.Subject ||
				oldSenderName != p.SenderName || oldAltSenderName != p.AlternativeSenderName || oldSenderEmail != p.SenderEmail || oldSummary != p.Summary
			if oldTopicID > 0 && oldTopicID != p.TopicID {
				touched[oldTopicID] = true
			}
		}

		if _, execErr := stmt.ExecContext(ctx,
			p.ID, p.AccountID, p.BoxID, p.BoxKind, p.TopicID, p.Kind, p.Subject, p.Summary,
			p.SenderName, p.AlternativeSenderName, p.SenderEmail, p.SenderContactID, p.SenderAvatarURL, p.SenderAvatarColor, p.SenderAvatarPath,
			boolToInt(p.Seen), boolToInt(p.Bundled), boolToInt(p.BubbledUp), p.BubbleUpAt, boolToInt(p.BubbleUpSurprise), p.ActiveAt, p.CreatedAt, p.EntryCount,
			boolToInt(p.HasAttachments), boolToInt(p.BlockedTrackers), p.AppURL, boolToInt(p.Hydrated), syncGen,
		); execErr != nil {
			return nil, fmt.Errorf("upsert posting %d: %w", p.ID, execErr)
		}
		if ftsDirty && p.TopicID > 0 {
			touched[p.TopicID] = true
		}
	}
	return touched, nil
}

func (s *Store) SaveTopicEntries(ctx context.Context, topicID int64, entries []EntryRecord, complete bool) error {
	if topicID <= 0 {
		return nil
	}
	return s.SaveTopicsEntriesBatch(ctx, []TopicEntriesBatch{{
		TopicID:  topicID,
		Entries:  entries,
		Complete: complete,
	}})
}

// SaveTopicsEntriesBatch saves entries for multiple topics atomically in a single transaction.
func (s *Store) SaveTopicsEntriesBatch(ctx context.Context, batches []TopicEntriesBatch) error {
	if len(batches) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		active, err := loadActiveOutboxTx(ctx, tx)
		if err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO entries(
				id, topic_id, account_id, kind, sender_name, alternative_sender_name, sender_email,
				sender_avatar_url, sender_avatar_color, sender_avatar_path,
				to_list, cc_list, subject, body_html, body_text, created_at, has_body
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				topic_id = excluded.topic_id, account_id = excluded.account_id, kind = excluded.kind,
				sender_name = excluded.sender_name, alternative_sender_name = excluded.alternative_sender_name, sender_email = excluded.sender_email,
				sender_avatar_url = excluded.sender_avatar_url, sender_avatar_color = excluded.sender_avatar_color,
				sender_avatar_path = CASE
					WHEN excluded.sender_avatar_path <> '' THEN excluded.sender_avatar_path
					WHEN excluded.sender_avatar_url <> '' AND excluded.sender_avatar_url <> entries.sender_avatar_url THEN ''
					ELSE entries.sender_avatar_path
				END,
				to_list = excluded.to_list, cc_list = excluded.cc_list, subject = excluded.subject,
				body_html = CASE WHEN excluded.has_body = 1 THEN excluded.body_html ELSE entries.body_html END,
				body_text = CASE WHEN excluded.has_body = 1 THEN excluded.body_text ELSE entries.body_text END,
				created_at = excluded.created_at, has_body = MAX(entries.has_body, excluded.has_body)
		`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()

		for _, b := range batches {
			if b.TopicID <= 0 {
				continue
			}
			keep := make(map[int64]bool, len(b.Entries))
			for _, e := range b.Entries {
				keep[e.ID] = true
				if _, execErr := stmt.ExecContext(ctx,
					e.ID, e.TopicID, e.AccountID, e.Kind, e.SenderName, e.AlternativeSenderName, e.SenderEmail,
					e.SenderAvatarURL, e.SenderAvatarColor, e.SenderAvatarPath,
					e.ToList, e.CCList, e.Subject, e.BodyHTML, e.BodyText, e.CreatedAt, boolToInt(e.HasBody),
				); execErr != nil {
					return fmt.Errorf("upsert entry %d: %w", e.ID, execErr)
				}
			}
			if b.Complete {
				existingIDs, qErr := queryInt64sTx(ctx, tx, `SELECT id FROM entries WHERE topic_id = ?`, b.TopicID)
				if qErr != nil {
					return qErr
				}
				for _, eid := range existingIDs {
					if !keep[eid] && eid > 0 && !active.entryIDs[eid] {
						if _, delErr := tx.ExecContext(ctx, `DELETE FROM entries WHERE id = ?`, eid); delErr != nil {
							return delErr
						}
					}
				}
				if _, updErr := tx.ExecContext(ctx, `UPDATE postings SET hydrated = 1 WHERE topic_id = ?`, b.TopicID); updErr != nil {
					return updErr
				}
			}
			if ftsErr := rebuildFTSForTopicTx(ctx, tx, b.TopicID); ftsErr != nil {
				return ftsErr
			}
		}
		return reapplyOutboxOverlaysTx(ctx, tx, active)
	})
}

func (s *Store) ReplaceClearances(ctx context.Context, accountID int64, clearances []ClearanceRecord) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		active, err := loadActiveOutboxTx(ctx, tx)
		if err != nil {
			return err
		}
		keepIDs := make([]int64, 0, len(clearances))
		filtered := make([]ClearanceRecord, 0, len(clearances))
		for _, c := range clearances {
			if active.clearanceIDs[c.ID] {
				continue
			}
			filtered = append(filtered, c)
			keepIDs = append(keepIDs, c.ID)
		}
		return syncClearancesDeltaTx(ctx, tx, accountID, filtered, keepIDs, true, active.clearanceIDs)
	})
}

func syncClearancesDeltaTx(ctx context.Context, tx *sql.Tx, accountID int64, upserts []ClearanceRecord, pendingIDs []int64, prune bool, protectedClearances map[int64]bool) error {
	existing, err := loadClearancesTx(ctx, tx, accountID)
	if err != nil {
		return err
	}

	var toUpsert []ClearanceRecord
	for _, c := range upserts {
		if protectedClearances[c.ID] {
			continue
		}
		if c.AccountID == 0 {
			c.AccountID = accountID
		}
		if prev, ok := existing[c.ID]; ok {
			if c.SenderAvatarPath == "" && c.SenderAvatarURL == prev.SenderAvatarURL {
				c.SenderAvatarPath = prev.SenderAvatarPath
			}
			if c != prev {
				toUpsert = append(toUpsert, c)
			}
		} else {
			toUpsert = append(toUpsert, c)
		}
	}

	var toDelete []int64
	if prune {
		keep := make(map[int64]bool, len(pendingIDs))
		for _, id := range pendingIDs {
			keep[id] = true
		}
		for id := range existing {
			if !keep[id] || protectedClearances[id] {
				toDelete = append(toDelete, id)
			}
		}
	}
	if len(toUpsert) == 0 && len(toDelete) == 0 {
		return nil
	}

	if len(toDelete) > 0 {
		delStmt, delErr := tx.PrepareContext(ctx, `DELETE FROM clearances WHERE id = ?`)
		if delErr != nil {
			return delErr
		}
		defer func() { _ = delStmt.Close() }()
		for _, id := range toDelete {
			if _, execErr := delStmt.ExecContext(ctx, id); execErr != nil {
				return execErr
			}
		}
	}
	if len(toUpsert) == 0 {
		return nil
	}

	stmt, err := tx.PrepareContext(ctx, `
		INSERT OR REPLACE INTO clearances(id, account_id, topic_id, sender_name, sender_email, sender_avatar_url, sender_avatar_color, sender_avatar_path, subject, summary, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, c := range toUpsert {
		if _, execErr := stmt.ExecContext(ctx,
			c.ID, c.AccountID, c.TopicID, c.SenderName, c.SenderEmail,
			c.SenderAvatarURL, c.SenderAvatarColor, c.SenderAvatarPath,
			c.Subject, c.Summary, c.CreatedAt,
		); execErr != nil {
			return execErr
		}
	}
	return nil
}

func loadClearancesTx(ctx context.Context, tx *sql.Tx, accountID int64) (map[int64]ClearanceRecord, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, account_id, topic_id, sender_name, sender_email, sender_avatar_url, sender_avatar_color, sender_avatar_path, subject, summary, created_at
		FROM clearances
		WHERE (? = 0 OR account_id = ?)
	`, accountID, accountID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(map[int64]ClearanceRecord)
	for rows.Next() {
		var c ClearanceRecord
		if scanErr := rows.Scan(
			&c.ID, &c.AccountID, &c.TopicID, &c.SenderName, &c.SenderEmail,
			&c.SenderAvatarURL, &c.SenderAvatarColor, &c.SenderAvatarPath,
			&c.Subject, &c.Summary, &c.CreatedAt,
		); scanErr != nil {
			return nil, scanErr
		}
		out[c.ID] = c
	}
	return out, rows.Err()
}

func rebuildFTSSetTx(ctx context.Context, tx *sql.Tx, topics map[int64]bool) error {
	for tid := range topics {
		if err := rebuildFTSForTopicTx(ctx, tx, tid); err != nil {
			return err
		}
	}
	return nil
}

// rebuildFTSForTopicTx maintains mail_fts keyed by rowid = topic_id (O(log N)
// lookup/delete) and skips writes when indexed text is unchanged.
func rebuildFTSForTopicTx(ctx context.Context, tx *sql.Tx, topicID int64) error {
	if topicID == 0 {
		return nil
	}
	var subject, senderName, altSenderName, senderEmail, summary string
	if err := tx.QueryRowContext(ctx, `SELECT subject, sender_name, alternative_sender_name, sender_email, summary FROM postings WHERE topic_id = ? ORDER BY CASE WHEN box_kind = 'sentbox' THEN 1 ELSE 0 END ASC, id DESC LIMIT 1`, topicID).Scan(&subject, &senderName, &altSenderName, &senderEmail, &summary); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	var senders, bodies []string
	if senderName != "" {
		senders = append(senders, senderName)
	}
	if altSenderName != "" && altSenderName != senderName {
		senders = append(senders, altSenderName)
	}
	if senderEmail != "" {
		senders = append(senders, senderEmail)
	}

	rows, err := tx.QueryContext(ctx, `SELECT sender_name, alternative_sender_name, sender_email, subject, body_text FROM entries WHERE topic_id = ? ORDER BY created_at ASC, id ASC`, topicID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var eName, eAltName, eEmail, eSubj, eBody string
		if scanErr := rows.Scan(&eName, &eAltName, &eEmail, &eSubj, &eBody); scanErr != nil {
			return scanErr
		}
		if eName != "" {
			senders = append(senders, eName)
		}
		if eAltName != "" && eAltName != eName {
			senders = append(senders, eAltName)
		}
		if eEmail != "" {
			senders = append(senders, eEmail)
		}
		if subject == "" {
			subject = eSubj
		}
		if eBody != "" {
			bodies = append(bodies, eBody)
		}
	}
	if iterErr := rows.Err(); iterErr != nil {
		return iterErr
	}

	newSender, newBody := strings.Join(senders, " "), strings.Join(bodies, "\n")
	var oldSubj, oldSender, oldSumm, oldBody string
	existErr := tx.QueryRowContext(ctx, `SELECT subject, sender, summary, body FROM mail_fts WHERE rowid = ?`, topicID).Scan(&oldSubj, &oldSender, &oldSumm, &oldBody)
	hasExisting := existErr == nil
	if existErr != nil && !errors.Is(existErr, sql.ErrNoRows) {
		return existErr
	}

	if subject == "" && summary == "" && newBody == "" {
		if !hasExisting {
			return nil
		}
		_, delErr := tx.ExecContext(ctx, `DELETE FROM mail_fts WHERE rowid = ?`, topicID)
		return delErr
	}
	if hasExisting && oldSubj == subject && oldSender == newSender && oldSumm == summary && oldBody == newBody {
		return nil
	}
	if hasExisting {
		if _, delErr := tx.ExecContext(ctx, `DELETE FROM mail_fts WHERE rowid = ?`, topicID); delErr != nil {
			return delErr
		}
	}
	_, insErr := tx.ExecContext(ctx, `INSERT INTO mail_fts(rowid, topic_id, subject, sender, summary, body) VALUES(?, ?, ?, ?, ?, ?)`,
		topicID, topicID, subject, newSender, summary, newBody)
	return insErr
}

func (s *Store) MarkSeen(ctx context.Context, ids []int64) error {
	return s.execForEachID(ctx, `UPDATE postings SET seen = 1, bubbled_up = 0 WHERE id = ?`, ids, func(id int64) []any { return []any{id} })
}

func (s *Store) MarkUnseen(ctx context.Context, ids []int64) error {
	return s.execForEachID(ctx, `UPDATE postings SET seen = 0 WHERE id = ?`, ids, func(id int64) []any { return []any{id} })
}

func (s *Store) MovePostings(ctx context.Context, ids []int64, targetBoxID int64, targetBoxKind string) error {
	return s.execForEachID(ctx, `
		UPDATE postings SET box_id = CASE WHEN ? > 0 THEN ? ELSE box_id END, box_kind = ?,
			seen = CASE WHEN ? <> 'imbox' THEN 1 ELSE seen END,
			bubbled_up = CASE WHEN ? <> 'imbox' THEN 0 ELSE bubbled_up END,
			bubble_up_at = CASE WHEN ? <> 'bubblebox' THEN '' ELSE bubble_up_at END,
			bubble_up_surprise = CASE WHEN ? <> 'bubblebox' THEN 0 ELSE bubble_up_surprise END
		WHERE id = ?
	`, ids, func(id int64) []any {
		return []any{targetBoxID, targetBoxID, targetBoxKind, targetBoxKind, targetBoxKind, targetBoxKind, targetBoxKind, id}
	})
}

func (s *Store) DeletePostings(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error { return deletePostingsTx(ctx, tx, ids) })
}

func deletePostingsTx(ctx context.Context, tx *sql.Tx, ids []int64) error {
	topicStmt, err := tx.PrepareContext(ctx, `SELECT topic_id FROM postings WHERE id = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = topicStmt.Close() }()
	delStmt, err := tx.PrepareContext(ctx, `DELETE FROM postings WHERE id = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = delStmt.Close() }()
	delFolderStmt, err := tx.PrepareContext(ctx, `DELETE FROM posting_folders WHERE posting_id = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = delFolderStmt.Close() }()

	var topics []int64
	seen := make(map[int64]bool)
	for _, id := range ids {
		var tid int64
		if scanErr := topicStmt.QueryRowContext(ctx, id).Scan(&tid); scanErr == nil && tid != 0 && !seen[tid] {
			seen[tid] = true
			topics = append(topics, tid)
		} else if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
			return scanErr
		}
		if _, delErr := delFolderStmt.ExecContext(ctx, id); delErr != nil {
			return delErr
		}
		if _, delErr := delStmt.ExecContext(ctx, id); delErr != nil {
			return delErr
		}
	}
	return pruneOrphanedFTSTx(ctx, tx, topics)
}

func pruneOrphanedFTSTx(ctx context.Context, tx *sql.Tx, topicIDs []int64) error {
	for _, tid := range topicIDs {
		var remaining int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM postings WHERE topic_id = ?`, tid).Scan(&remaining); err != nil {
			return err
		}
		if remaining == 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM mail_fts WHERE rowid = ?`, tid); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) SetBubble(ctx context.Context, ids []int64, bubbledUp bool) error {
	val := boolToInt(bubbledUp)
	return s.execForEachID(ctx, `
		UPDATE postings SET bubbled_up = ?, bubble_up_at = '', bubble_up_surprise = 0, seen = CASE WHEN ? = 0 THEN 1 ELSE seen END, box_kind = 'imbox',
			box_id = COALESCE((SELECT b.id FROM boxes b WHERE b.kind = 'imbox' AND (b.account_id = postings.account_id OR b.account_id = 0) ORDER BY CASE WHEN b.account_id = postings.account_id THEN 0 ELSE 1 END, b.id ASC LIMIT 1), box_id)
		WHERE id = ?
	`, ids, func(id int64) []any { return []any{val, val, id} })
}

func (s *Store) ScheduleBubble(ctx context.Context, ids []int64, bubbleUpAt string) error {
	return s.execForEachID(ctx, `
		UPDATE postings SET bubbled_up = 0, bubble_up_at = ?, bubble_up_surprise = 0, seen = 1, box_kind = 'bubblebox',
			box_id = COALESCE((SELECT b.id FROM boxes b WHERE b.kind = 'bubblebox' AND (b.account_id = postings.account_id OR b.account_id = 0) ORDER BY CASE WHEN b.account_id = postings.account_id THEN 0 ELSE 1 END, b.id ASC LIMIT 1), box_id)
		WHERE id = ?
	`, ids, func(id int64) []any { return []any{bubbleUpAt, id} })
}

func (s *Store) DeleteClearances(ctx context.Context, ids []int64) error {
	return s.execForEachID(ctx, `DELETE FROM clearances WHERE id = ?`, ids, func(id int64) []any { return []any{id} })
}

func (s *Store) InvalidateTopic(ctx context.Context, topicID int64, newSubject string) error {
	if topicID <= 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE postings SET hydrated = 0 WHERE topic_id = ?`, topicID); err != nil {
			return err
		}
		if newSubject != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE postings SET subject = ? WHERE topic_id = ?`, newSubject, topicID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE entries SET subject = ? WHERE topic_id = ?`, newSubject, topicID); err != nil {
				return err
			}
			return rebuildFTSForTopicTx(ctx, tx, topicID)
		}
		return nil
	})
}

func (s *Store) ReplaceFolders(ctx context.Context, folders []FolderRecord) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		active, err := loadActiveOutboxTx(ctx, tx)
		if err != nil {
			return err
		}
		allIDs := make([]int64, 0, len(folders))
		for _, f := range folders {
			allIDs = append(allIDs, f.ID)
		}
		return syncFoldersTx(ctx, tx, folders, allIDs, true, active.folderIDs)
	})
}

func (s *Store) UpsertFolders(ctx context.Context, folders []FolderRecord) error {
	if len(folders) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		return syncFoldersTx(ctx, tx, folders, nil, false, nil)
	})
}

func syncFoldersTx(ctx context.Context, tx *sql.Tx, upserts []FolderRecord, keepIDs []int64, prune bool, protectedFolders map[int64]bool) error {
	existing, err := loadFoldersTx(ctx, tx)
	if err != nil {
		return err
	}

	var toUpsert []FolderRecord
	for _, f := range upserts {
		if f.ID <= 0 {
			continue
		}
		if prev, ok := existing[f.ID]; !ok || prev != f {
			toUpsert = append(toUpsert, f)
		}
	}

	var toDelete []int64
	if prune {
		keep := make(map[int64]bool, len(keepIDs))
		for _, id := range keepIDs {
			keep[id] = true
		}
		for id := range existing {
			if id < 0 || protectedFolders[id] {
				continue
			}
			if !keep[id] {
				toDelete = append(toDelete, id)
			}
		}
	}
	if len(toUpsert) == 0 && len(toDelete) == 0 {
		return nil
	}

	if len(toDelete) > 0 {
		delFolderStmt, delErr := tx.PrepareContext(ctx, `DELETE FROM folders WHERE id = ?`)
		if delErr != nil {
			return delErr
		}
		defer func() { _ = delFolderStmt.Close() }()
		delJoinStmt, joinErr := tx.PrepareContext(ctx, `DELETE FROM posting_folders WHERE folder_id = ?`)
		if joinErr != nil {
			return joinErr
		}
		defer func() { _ = delJoinStmt.Close() }()
		for _, id := range toDelete {
			if _, execErr := delJoinStmt.ExecContext(ctx, id); execErr != nil {
				return execErr
			}
			if _, execErr := delFolderStmt.ExecContext(ctx, id); execErr != nil {
				return execErr
			}
		}
	}
	if len(toUpsert) == 0 {
		return nil
	}

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO folders(id, name, created_at, updated_at) VALUES(?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			created_at = COALESCE(NULLIF(excluded.created_at, ''), folders.created_at),
			updated_at = COALESCE(NULLIF(excluded.updated_at, ''), folders.updated_at)
	`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, f := range toUpsert {
		if _, execErr := stmt.ExecContext(ctx, f.ID, f.Name, f.CreatedAt, f.UpdatedAt); execErr != nil {
			return fmt.Errorf("upsert folder %d: %w", f.ID, execErr)
		}
	}
	return nil
}

func loadFoldersTx(ctx context.Context, tx *sql.Tx) (map[int64]FolderRecord, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, name, created_at, updated_at FROM folders`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[int64]FolderRecord)
	for rows.Next() {
		var f FolderRecord
		if scanErr := rows.Scan(&f.ID, &f.Name, &f.CreatedAt, &f.UpdatedAt); scanErr != nil {
			return nil, scanErr
		}
		out[f.ID] = f
	}
	return out, rows.Err()
}

func (s *Store) SetPostingFolders(ctx context.Context, postingID int64, folderIDs []int64) error {
	if postingID <= 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		active, err := loadActiveOutboxTx(ctx, tx)
		if err != nil {
			return err
		}
		if err := setPostingFoldersMapTx(ctx, tx, map[int64][]int64{postingID: folderIDs}); err != nil {
			return err
		}
		return reapplyOutboxOverlaysTx(ctx, tx, active)
	})
}

func (s *Store) SetPostingsFoldersMap(ctx context.Context, postingFolders map[int64][]int64) error {
	if len(postingFolders) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		active, err := loadActiveOutboxTx(ctx, tx)
		if err != nil {
			return err
		}
		if err := setPostingFoldersMapTx(ctx, tx, postingFolders); err != nil {
			return err
		}
		return reapplyOutboxOverlaysTx(ctx, tx, active)
	})
}

func (s *Store) AddPostingFolder(ctx context.Context, postingIDs []int64, folderID int64) error {
	if len(postingIDs) == 0 || folderID == 0 {
		return nil
	}
	return s.execForEachID(ctx, `INSERT OR IGNORE INTO posting_folders(posting_id, folder_id) VALUES(?, ?)`, postingIDs, func(id int64) []any {
		return []any{id, folderID}
	})
}

func (s *Store) RemovePostingFolder(ctx context.Context, postingIDs []int64, folderID int64) error {
	if len(postingIDs) == 0 {
		return nil
	}
	if folderID == 0 {
		return s.execForEachID(ctx, `DELETE FROM posting_folders WHERE posting_id = ?`, postingIDs, func(id int64) []any {
			return []any{id}
		})
	}
	return s.execForEachID(ctx, `DELETE FROM posting_folders WHERE posting_id = ? AND folder_id = ?`, postingIDs, func(id int64) []any {
		return []any{id, folderID}
	})
}

func setPostingFoldersMapTx(ctx context.Context, tx *sql.Tx, postingFolders map[int64][]int64) error {
	if len(postingFolders) == 0 {
		return nil
	}
	delStmt, err := tx.PrepareContext(ctx, `DELETE FROM posting_folders WHERE posting_id = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = delStmt.Close() }()
	insStmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO posting_folders(posting_id, folder_id) VALUES(?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = insStmt.Close() }()

	for pid, fids := range postingFolders {
		if pid <= 0 {
			continue
		}
		if _, execErr := delStmt.ExecContext(ctx, pid); execErr != nil {
			return execErr
		}
		for _, fid := range fids {
			if fid <= 0 {
				continue
			}
			if _, execErr := insStmt.ExecContext(ctx, pid, fid); execErr != nil {
				return execErr
			}
		}
	}
	return nil
}

// CommitPostingsWithFolders upserts postings, replaces their folder mappings,
// re-applies active outbox overlays, and refreshes mail_fts in a single transaction.
func (s *Store) CommitPostingsWithFolders(ctx context.Context, postings []PostingRecord, postingFolders map[int64][]int64) error {
	if len(postings) == 0 && len(postingFolders) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		active, err := loadActiveOutboxTx(ctx, tx)
		if err != nil {
			return err
		}
		touched, err := upsertPostingsTx(ctx, tx, postings, 0)
		if err != nil {
			return err
		}
		if err := setPostingFoldersMapTx(ctx, tx, postingFolders); err != nil {
			return err
		}
		if overlayErr := reapplyOutboxOverlaysTx(ctx, tx, active); overlayErr != nil {
			return overlayErr
		}
		return rebuildFTSSetTx(ctx, tx, touched)
	})
}

// ApplySyncChanges atomically applies a /sync/changes.json delta (postings, folders,
// clearances, checkpoints) while fencing against active outbox rows, and returns
// topic IDs that need body hydration.
func (s *Store) ApplySyncChanges(ctx context.Context, c SyncChangesCommit) ([]int64, error) {
	var needsHydration []int64
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		active, err := loadActiveOutboxTx(ctx, tx)
		if err != nil {
			return err
		}
		touched, err := upsertPostingsTx(ctx, tx, c.UpsertedPostings, 0)
		if err != nil {
			return err
		}
		if pfErr := setPostingFoldersMapTx(ctx, tx, c.PostingFolders); pfErr != nil {
			return pfErr
		}
		deletes := filterProtectedIDs(c.DeletedPostingIDs, active.postingIDs)
		if len(deletes) > 0 {
			if delErr := deletePostingsTx(ctx, tx, deletes); delErr != nil {
				return delErr
			}
		}
		if len(c.UpsertedFolders) > 0 || c.HasAllFolderIDs {
			if fErr := syncFoldersTx(ctx, tx, c.UpsertedFolders, c.AllFolderIDs, c.HasAllFolderIDs, active.folderIDs); fErr != nil {
				return fErr
			}
		}
		if c.HasClearanceSync || len(c.UpsertedClearances) > 0 {
			if cErr := syncClearancesDeltaTx(ctx, tx, 0, c.UpsertedClearances, c.PendingClearanceID, c.HasClearanceSync && !c.ClearancesTrunc, active.clearanceIDs); cErr != nil {
				return cErr
			}
		}
		if overlayErr := reapplyOutboxOverlaysTx(ctx, tx, active); overlayErr != nil {
			return overlayErr
		}
		if ftsErr := rebuildFTSSetTx(ctx, tx, touched); ftsErr != nil {
			return ftsErr
		}

		if len(c.MarkBoxesSynced) > 0 {
			boxStmt, bErr := tx.PrepareContext(ctx, `UPDATE boxes SET fully_synced = 1, next_history_url = '', synced_at = COALESCE(NULLIF(?, ''), synced_at) WHERE id = ?`)
			if bErr != nil {
				return bErr
			}
			defer func() { _ = boxStmt.Close() }()
			for _, bid := range c.MarkBoxesSynced {
				if _, execErr := boxStmt.ExecContext(ctx, c.SyncedAt, bid); execErr != nil {
					return execErr
				}
			}
		}

		if c.NextSince != "" {
			if _, execErr := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES('sync_changes_since', ?)`, c.NextSince); execErr != nil {
				return execErr
			}
		}
		if c.ChangesVersion != "" {
			if _, execErr := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES('sync_changes_version', ?)`, c.ChangesVersion); execErr != nil {
				return execErr
			}
		}
		if c.ClearArchiveReplay {
			if _, execErr := tx.ExecContext(ctx, `DELETE FROM meta WHERE key = 'archive_replay_since'`); execErr != nil {
				return execErr
			}
		}

		seen := make(map[int64]bool)
		checkPostingStmt, err := tx.PrepareContext(ctx, `SELECT hydrated FROM postings WHERE id = ?`)
		if err != nil {
			return err
		}
		defer func() { _ = checkPostingStmt.Close() }()
		for _, p := range c.UpsertedPostings {
			if p.TopicID <= 0 || p.Kind == "bundle" || seen[p.TopicID] {
				continue
			}
			var hydrated int
			if scanErr := checkPostingStmt.QueryRowContext(ctx, p.ID).Scan(&hydrated); scanErr == nil && hydrated == 0 {
				seen[p.TopicID] = true
				needsHydration = append(needsHydration, p.TopicID)
			}
		}
		checkEntryStmt, err := tx.PrepareContext(ctx, `SELECT EXISTS(SELECT 1 FROM entries WHERE topic_id = ? AND has_body = 1)`)
		if err != nil {
			return err
		}
		defer func() { _ = checkEntryStmt.Close() }()
		for _, clr := range c.UpsertedClearances {
			if clr.TopicID <= 0 || seen[clr.TopicID] || active.clearanceIDs[clr.ID] {
				continue
			}
			var hasBody int
			if scanErr := checkEntryStmt.QueryRowContext(ctx, clr.TopicID).Scan(&hasBody); scanErr == nil && hasBody == 0 {
				seen[clr.TopicID] = true
				needsHydration = append(needsHydration, clr.TopicID)
			}
		}
		return nil
	})
	return needsHydration, err
}

func (s *Store) MarkBoxesFullySynced(ctx context.Context, boxIDs []int64, syncedAt string) error {
	if len(boxIDs) == 0 {
		return nil
	}
	return s.execForEachID(ctx, `UPDATE boxes SET fully_synced = 1, next_history_url = '', synced_at = COALESCE(NULLIF(?, ''), synced_at) WHERE id = ?`, boxIDs, func(id int64) []any {
		return []any{syncedAt, id}
	})
}

// UpsertContacts persists contact directory rows into the contacts table while
// preserving cached avatar_path when avatar_url is unchanged.
func (s *Store) UpsertContacts(ctx context.Context, contacts []ContactRecord) error {
	if len(contacts) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO contacts(
				id, account_id, name, email_address, avatar_url,
				avatar_background_color, initials, avatar_path, avatar_fetched_at, updated_at
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				account_id = CASE WHEN excluded.account_id > 0 THEN excluded.account_id ELSE contacts.account_id END,
				name = CASE WHEN excluded.name <> '' THEN excluded.name ELSE contacts.name END,
				email_address = CASE WHEN excluded.email_address <> '' THEN excluded.email_address ELSE contacts.email_address END,
				avatar_url = CASE WHEN excluded.avatar_url <> '' THEN excluded.avatar_url ELSE contacts.avatar_url END,
				avatar_background_color = CASE WHEN excluded.avatar_background_color <> '' THEN excluded.avatar_background_color ELSE contacts.avatar_background_color END,
				initials = CASE WHEN excluded.initials <> '' THEN excluded.initials ELSE contacts.initials END,
				avatar_path = CASE
					WHEN excluded.avatar_path <> '' THEN excluded.avatar_path
					WHEN excluded.avatar_url <> '' AND excluded.avatar_url <> contacts.avatar_url THEN ''
					ELSE contacts.avatar_path
				END,
				updated_at = COALESCE(NULLIF(excluded.updated_at, ''), contacts.updated_at)
		`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for _, c := range contacts {
			if c.ID <= 0 {
				continue
			}
			if _, execErr := stmt.ExecContext(ctx,
				c.ID, c.AccountID, c.Name, c.EmailAddress, c.AvatarURL,
				c.AvatarBackgroundColor, c.Initials, c.AvatarPath, c.AvatarFetchedAt, c.UpdatedAt,
			); execErr != nil {
				return fmt.Errorf("upsert contact %d: %w", c.ID, execErr)
			}
		}
		return nil
	})
}

func (s *Store) execForEachID(ctx context.Context, query string, ids []int64, argsFn func(int64) []any) error {
	if len(ids) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, query)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for _, id := range ids {
			if _, execErr := stmt.ExecContext(ctx, argsFn(id)...); execErr != nil {
				return execErr
			}
		}
		return nil
	})
}

func filterProtectedIDs(ids []int64, protected map[int64]bool) []int64 {
	if len(ids) == 0 || len(protected) == 0 {
		return ids
	}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if !protected[id] {
			out = append(out, id)
		}
	}
	return out
}

func queryInt64sTx(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []int64
	for rows.Next() {
		var v int64
		if scanErr := rows.Scan(&v); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ClearUserData deletes all identity-scoped mailbox, thread, clearance, label,
// contact, outbox, and metadata rows in a single write transaction while
// preserving schema_version.
func (s *Store) ClearUserData(ctx context.Context) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`DELETE FROM pending_mutations`,
			`DELETE FROM posting_folders`,
			`DELETE FROM folders`,
			`DELETE FROM contacts`,
			`DELETE FROM clearances`,
			`DELETE FROM entries`,
			`DELETE FROM postings`,
			`DELETE FROM boxes`,
			`DELETE FROM mail_fts`,
			`DELETE FROM meta WHERE key != 'schema_version'`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return nil
	})
}

// SetMetaBatch atomically sets non-empty meta keys and deletes empty ones in a single transaction.
func (s *Store) SetMetaBatch(ctx context.Context, items map[string]string) error {
	if len(items) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		upsertStmt, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES(?, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = upsertStmt.Close() }()
		delStmt, err := tx.PrepareContext(ctx, `DELETE FROM meta WHERE key = ?`)
		if err != nil {
			return err
		}
		defer func() { _ = delStmt.Close() }()
		for k, v := range items {
			if v == "" {
				if _, execErr := delStmt.ExecContext(ctx, k); execErr != nil {
					return execErr
				}
				continue
			}
			if _, execErr := upsertStmt.ExecContext(ctx, k, v); execErr != nil {
				return execErr
			}
		}
		return nil
	})
}
