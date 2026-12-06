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
		syncGen := c.SyncGen
		if syncGen == 0 && c.BoxID > 0 {
			if err := tx.QueryRowContext(ctx, `SELECT sync_gen FROM boxes WHERE id = ?`, c.BoxID).Scan(&syncGen); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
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
			pruned, qErr := queryInt64sTx(ctx, tx, `SELECT DISTINCT topic_id FROM postings WHERE box_id = ? AND resync_gen < ? AND topic_id > 0`, c.BoxID, syncGen)
			if qErr != nil {
				return qErr
			}
			if _, delErr := tx.ExecContext(ctx, `DELETE FROM postings WHERE box_id = ? AND resync_gen < ?`, c.BoxID, syncGen); delErr != nil {
				return delErr
			}
			if pruneErr := pruneOrphanedFTSTx(ctx, tx, pruned); pruneErr != nil {
				return pruneErr
			}
		}
		return rebuildFTSSetTx(ctx, tx, touched)
	})
}

func (s *Store) ApplyFeedBatch(ctx context.Context, b FeedBatchCommit) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		var syncGen int64
		var storedFeedSince string
		if b.BoxID > 0 {
			if err := tx.QueryRowContext(ctx, `SELECT sync_gen, feed_since FROM boxes WHERE id = ?`, b.BoxID).Scan(&syncGen, &storedFeedSince); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		touched, err := upsertPostingsTx(ctx, tx, b.Upserts, syncGen)
		if err != nil {
			return err
		}
		if len(b.Deletes) > 0 {
			if delErr := deletePostingsTx(ctx, tx, b.Deletes); delErr != nil {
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
		return rebuildFTSSetTx(ctx, tx, touched)
	})
}

func upsertPostingsTx(ctx context.Context, tx *sql.Tx, postings []PostingRecord, syncGen int64) (map[int64]bool, error) {
	if len(postings) == 0 {
		return nil, nil
	}
	prevStmt, err := tx.PrepareContext(ctx, `SELECT topic_id, subject, sender_name, sender_email, summary FROM postings WHERE id = ?`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = prevStmt.Close() }()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO postings(
			id, account_id, box_id, box_kind, topic_id, kind, subject, summary,
			sender_name, sender_email, sender_contact_id, sender_avatar_url,
			sender_avatar_color, sender_avatar_path, seen, bubbled_up, active_at,
			created_at, entry_count, has_attachments, blocked_trackers, app_url, hydrated, resync_gen
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			account_id = excluded.account_id, box_id = excluded.box_id, box_kind = excluded.box_kind,
			topic_id = excluded.topic_id, kind = excluded.kind, subject = excluded.subject, summary = excluded.summary,
			sender_name = excluded.sender_name, sender_email = excluded.sender_email,
			sender_contact_id = excluded.sender_contact_id, sender_avatar_url = excluded.sender_avatar_url,
			sender_avatar_color = excluded.sender_avatar_color,
			sender_avatar_path = CASE
				WHEN excluded.sender_avatar_path <> '' THEN excluded.sender_avatar_path
				WHEN excluded.sender_avatar_url <> '' AND excluded.sender_avatar_url <> postings.sender_avatar_url THEN ''
				ELSE postings.sender_avatar_path
			END,
			seen = excluded.seen, bubbled_up = excluded.bubbled_up, active_at = excluded.active_at,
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
			OR postings.sender_email <> excluded.sender_email
			OR postings.sender_contact_id <> excluded.sender_contact_id
			OR postings.sender_avatar_url <> excluded.sender_avatar_url
			OR postings.sender_avatar_color <> excluded.sender_avatar_color
			OR (excluded.sender_avatar_path <> '' AND postings.sender_avatar_path <> excluded.sender_avatar_path)
			OR postings.seen <> excluded.seen
			OR postings.bubbled_up <> excluded.bubbled_up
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
		var oldSubject, oldSenderName, oldSenderEmail, oldSummary string
		scanErr := prevStmt.QueryRowContext(ctx, p.ID).Scan(&oldTopicID, &oldSubject, &oldSenderName, &oldSenderEmail, &oldSummary)
		var ftsDirty bool
		switch {
		case errors.Is(scanErr, sql.ErrNoRows):
			ftsDirty = true
		case scanErr != nil:
			return nil, fmt.Errorf("read existing posting %d: %w", p.ID, scanErr)
		default:
			ftsDirty = oldTopicID != p.TopicID || oldSubject != p.Subject ||
				oldSenderName != p.SenderName || oldSenderEmail != p.SenderEmail || oldSummary != p.Summary
			if oldTopicID > 0 && oldTopicID != p.TopicID {
				touched[oldTopicID] = true
			}
		}

		if _, execErr := stmt.ExecContext(ctx,
			p.ID, p.AccountID, p.BoxID, p.BoxKind, p.TopicID, p.Kind, p.Subject, p.Summary,
			p.SenderName, p.SenderEmail, p.SenderContactID, p.SenderAvatarURL, p.SenderAvatarColor, p.SenderAvatarPath,
			boolToInt(p.Seen), boolToInt(p.BubbledUp), p.ActiveAt, p.CreatedAt, p.EntryCount,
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
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO entries(
				id, topic_id, account_id, kind, sender_name, sender_email,
				sender_avatar_url, sender_avatar_color, sender_avatar_path,
				to_list, cc_list, subject, body_html, body_text, created_at, has_body
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				topic_id = excluded.topic_id, account_id = excluded.account_id, kind = excluded.kind,
				sender_name = excluded.sender_name, sender_email = excluded.sender_email,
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

		keep := make(map[int64]bool, len(entries))
		for _, e := range entries {
			keep[e.ID] = true
			if _, execErr := stmt.ExecContext(ctx,
				e.ID, e.TopicID, e.AccountID, e.Kind, e.SenderName, e.SenderEmail,
				e.SenderAvatarURL, e.SenderAvatarColor, e.SenderAvatarPath,
				e.ToList, e.CCList, e.Subject, e.BodyHTML, e.BodyText, e.CreatedAt, boolToInt(e.HasBody),
			); execErr != nil {
				return fmt.Errorf("upsert entry %d: %w", e.ID, execErr)
			}
		}

		if complete {
			existingIDs, qErr := queryInt64sTx(ctx, tx, `SELECT id FROM entries WHERE topic_id = ?`, topicID)
			if qErr != nil {
				return qErr
			}
			for _, eid := range existingIDs {
				if !keep[eid] {
					if _, delErr := tx.ExecContext(ctx, `DELETE FROM entries WHERE id = ?`, eid); delErr != nil {
						return delErr
					}
				}
			}
			if _, updErr := tx.ExecContext(ctx, `UPDATE postings SET hydrated = 1 WHERE topic_id = ?`, topicID); updErr != nil {
				return updErr
			}
		}
		return rebuildFTSForTopicTx(ctx, tx, topicID)
	})
}

func (s *Store) ReplaceClearances(ctx context.Context, accountID int64, clearances []ClearanceRecord) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		existing, err := loadClearancesTx(ctx, tx, accountID)
		if err != nil {
			return err
		}

		// Preserve cached sender_avatar_path when sender_avatar_url is unchanged,
		// and skip writing entirely when the snapshot is unchanged so WAL mtime
		// does not churn on every periodic clearance refresh.
		incoming := make(map[int64]ClearanceRecord, len(clearances))
		var toUpsert []ClearanceRecord
		for _, c := range clearances {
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
			incoming[c.ID] = c
		}

		var toDelete []int64
		for id := range existing {
			if _, ok := incoming[id]; !ok {
				toDelete = append(toDelete, id)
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
	})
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
	if topicID <= 0 {
		return nil
	}
	var subject, senderName, senderEmail, summary string
	if err := tx.QueryRowContext(ctx, `SELECT subject, sender_name, sender_email, summary FROM postings WHERE topic_id = ? LIMIT 1`, topicID).Scan(&subject, &senderName, &senderEmail, &summary); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	var senders, bodies []string
	if senderName != "" {
		senders = append(senders, senderName)
	}
	if senderEmail != "" {
		senders = append(senders, senderEmail)
	}

	rows, err := tx.QueryContext(ctx, `SELECT sender_name, sender_email, subject, body_text FROM entries WHERE topic_id = ? ORDER BY created_at ASC, id ASC`, topicID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var eName, eEmail, eSubj, eBody string
		if scanErr := rows.Scan(&eName, &eEmail, &eSubj, &eBody); scanErr != nil {
			return scanErr
		}
		if eName != "" {
			senders = append(senders, eName)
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
			seen = CASE WHEN ? <> 'imbox' THEN 1 ELSE seen END WHERE id = ?
	`, ids, func(id int64) []any { return []any{targetBoxID, targetBoxID, targetBoxKind, targetBoxKind, id} })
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

	var topics []int64
	seen := make(map[int64]bool)
	for _, id := range ids {
		var tid int64
		if scanErr := topicStmt.QueryRowContext(ctx, id).Scan(&tid); scanErr == nil && tid > 0 && !seen[tid] {
			seen[tid] = true
			topics = append(topics, tid)
		} else if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
			return scanErr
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
		UPDATE postings SET bubbled_up = ?, seen = CASE WHEN ? = 0 THEN 1 ELSE seen END, box_kind = 'imbox',
			box_id = COALESCE((SELECT b.id FROM boxes b WHERE b.account_id = postings.account_id AND b.kind = 'imbox' ORDER BY b.id ASC LIMIT 1), box_id)
		WHERE id = ?
	`, ids, func(id int64) []any { return []any{val, val, id} })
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
