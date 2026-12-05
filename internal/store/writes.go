package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

func nowRFC3339Nano() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

// UpsertBoxes inserts or updates mailbox rows.
func (s *Store) UpsertBoxes(ctx context.Context, boxes []BoxRecord) error {
	if len(boxes) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO boxes(
				id, account_id, kind, name, next_history_url, next_incremental_url,
				feed_since, feed_version, sync_gen, fully_synced, synced_at
			)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				account_id = CASE WHEN excluded.account_id > 0 THEN excluded.account_id ELSE boxes.account_id END,
				kind = excluded.kind,
				name = excluded.name,
				next_history_url = CASE WHEN excluded.next_history_url <> '' THEN excluded.next_history_url ELSE boxes.next_history_url END,
				next_incremental_url = CASE WHEN excluded.next_incremental_url <> '' THEN excluded.next_incremental_url ELSE boxes.next_incremental_url END,
				feed_since = CASE WHEN excluded.feed_since <> '' THEN excluded.feed_since ELSE boxes.feed_since END,
				feed_version = CASE WHEN excluded.feed_version <> '' THEN excluded.feed_version ELSE boxes.feed_version END,
				sync_gen = CASE WHEN excluded.sync_gen > boxes.sync_gen THEN excluded.sync_gen ELSE boxes.sync_gen END,
				fully_synced = CASE WHEN excluded.fully_synced = 1 THEN 1 ELSE boxes.fully_synced END,
				synced_at = CASE WHEN excluded.synced_at <> '' THEN excluded.synced_at ELSE boxes.synced_at END
		`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()

		for _, b := range boxes {
			if _, execErr := stmt.ExecContext(ctx,
				b.ID, b.AccountID, b.Kind, b.Name,
				b.NextHistoryURL, b.NextIncrementalURL,
				b.FeedSince, b.FeedVersion, b.SyncGen,
				boolToInt(b.FullySynced), b.SyncedAt,
			); execErr != nil {
				return fmt.Errorf("upsert box %d: %w", b.ID, execErr)
			}
		}
		return nil
	})
}

// ResetBoxSync advances sync_gen and resets fully_synced and next_history_url
// so a full walk can reconcile membership when its last page commits.
func (s *Store) ResetBoxSync(ctx context.Context, boxID int64) (int64, error) {
	var newGen int64
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if boxID > 0 {
			if _, execErr := tx.ExecContext(ctx,
				`UPDATE boxes SET fully_synced = 0, next_history_url = '', sync_gen = sync_gen + 1 WHERE id = ?`,
				boxID,
			); execErr != nil {
				return execErr
			}
			if scanErr := tx.QueryRowContext(ctx, `SELECT sync_gen FROM boxes WHERE id = ?`, boxID).Scan(&newGen); scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
				return scanErr
			}
			return nil
		}
		_, execErr := tx.ExecContext(ctx, `UPDATE boxes SET fully_synced = 0, next_history_url = '', sync_gen = sync_gen + 1`)
		return execErr
	})
	return newGen, err
}

// UpsertContacts inserts or updates contact records, preserving cached avatar_path
// while avatar_url remains unchanged.
func (s *Store) UpsertContacts(ctx context.Context, contacts []ContactRecord) error {
	if len(contacts) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		return upsertContactsTx(ctx, tx, contacts)
	})
}

func upsertContactsTx(ctx context.Context, tx *sql.Tx, contacts []ContactRecord) error {
	if len(contacts) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO contacts(
			id, account_id, name, email_address, avatar_url, avatar_background_color,
			initials, avatar_path, avatar_fetched_at, updated_at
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
			avatar_fetched_at = CASE
				WHEN excluded.avatar_fetched_at <> '' THEN excluded.avatar_fetched_at
				WHEN excluded.avatar_url <> '' AND excluded.avatar_url <> contacts.avatar_url THEN ''
				ELSE contacts.avatar_fetched_at
			END,
			updated_at = CASE WHEN excluded.updated_at <> '' THEN excluded.updated_at ELSE contacts.updated_at END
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
}

// UpsertPostings inserts or updates postings and refreshes mail_fts when indexed
// text changed.
func (s *Store) UpsertPostings(ctx context.Context, postings []PostingRecord) error {
	if len(postings) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		touched, err := upsertPostingsTx(ctx, tx, postings, 0, "", "", false)
		if err != nil {
			return err
		}
		for topicID := range touched {
			if ftsErr := rebuildFTSForTopicTx(ctx, tx, topicID); ftsErr != nil {
				return ftsErr
			}
		}
		return nil
	})
}

// CommitBoxPage atomically commits a box page's contacts, postings, checkpoint,
// and (when Reconcile is true) removes postings in BoxID that were not seen in
// the current full-sync generation.
func (s *Store) CommitBoxPage(ctx context.Context, commit BoxPageCommit) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if err := upsertContactsTx(ctx, tx, commit.Contacts); err != nil {
			return err
		}

		syncGen := commit.SyncGen
		if syncGen == 0 && commit.BoxID > 0 {
			if err := tx.QueryRowContext(ctx, `SELECT sync_gen FROM boxes WHERE id = ?`, commit.BoxID).Scan(&syncGen); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		touched, err := upsertPostingsTx(ctx, tx, commit.Postings, syncGen, "", commit.FetchStartedAt, commit.IsHistory)
		if err != nil {
			return err
		}

		if commit.BoxID > 0 {
			if _, execErr := tx.ExecContext(ctx, `
				UPDATE boxes
				SET next_history_url = ?,
					next_incremental_url = CASE WHEN ? <> '' THEN ? ELSE next_incremental_url END,
					feed_since = CASE WHEN ? = 1 AND ? <> '' THEN ? ELSE feed_since END,
					feed_version = CASE WHEN ? = 1 AND ? <> '' THEN ? ELSE feed_version END,
					fully_synced = CASE WHEN ? = 1 THEN 1 ELSE fully_synced END,
					synced_at = CASE WHEN ? <> '' THEN ? ELSE synced_at END
				WHERE id = ?
			`,
				commit.NextHistoryURL,
				commit.NextIncrementalURL, commit.NextIncrementalURL,
				boolToInt(commit.SetFeedCheckpoint), commit.FeedSince, commit.FeedSince,
				boolToInt(commit.SetFeedCheckpoint), commit.FeedVersion, commit.FeedVersion,
				boolToInt(commit.FullySynced),
				commit.SyncedAt, commit.SyncedAt,
				commit.BoxID,
			); execErr != nil {
				return fmt.Errorf("update box %d sync state: %w", commit.BoxID, execErr)
			}
		}

		if commit.Reconcile && commit.BoxID > 0 && syncGen > 0 {
			rows, qErr := tx.QueryContext(ctx,
				`SELECT DISTINCT topic_id FROM postings WHERE box_id = ? AND resync_gen < ? AND topic_id > 0`,
				commit.BoxID, syncGen,
			)
			if qErr != nil {
				return qErr
			}
			var prunedTopics []int64
			for rows.Next() {
				var tid int64
				if scanErr := rows.Scan(&tid); scanErr != nil {
					_ = rows.Close()
					return scanErr
				}
				prunedTopics = append(prunedTopics, tid)
			}
			if iterErr := rows.Err(); iterErr != nil {
				_ = rows.Close()
				return iterErr
			}
			_ = rows.Close()

			if _, delErr := tx.ExecContext(ctx, `DELETE FROM postings WHERE box_id = ? AND resync_gen < ?`, commit.BoxID, syncGen); delErr != nil {
				return fmt.Errorf("reconcile box %d postings: %w", commit.BoxID, delErr)
			}
			if pruneErr := pruneOrphanedFTSTx(ctx, tx, prunedTopics); pruneErr != nil {
				return pruneErr
			}
		}

		for topicID := range touched {
			if ftsErr := rebuildFTSForTopicTx(ctx, tx, topicID); ftsErr != nil {
				return ftsErr
			}
		}
		return nil
	})
}

// ApplyFeedBatch atomically applies a box's incremental feed delta (added,
// updated, deleted postings) and advances the box's durable feed checkpoint
// when there is no earlier unconsumed offline gap.
func (s *Store) ApplyFeedBatch(ctx context.Context, batch FeedBatchCommit) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if err := upsertContactsTx(ctx, tx, batch.Contacts); err != nil {
			return err
		}

		var syncGen int64
		var storedFeedSince string
		if batch.BoxID > 0 {
			err := tx.QueryRowContext(ctx, `SELECT sync_gen, feed_since FROM boxes WHERE id = ?`, batch.BoxID).Scan(&syncGen, &storedFeedSince)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		nowNano := nowRFC3339Nano()
		if len(batch.Upserts) > 0 {
			delTomb, err := tx.PrepareContext(ctx, `DELETE FROM posting_tombstones WHERE posting_id = ?`)
			if err != nil {
				return err
			}
			for _, p := range batch.Upserts {
				if _, execErr := delTomb.ExecContext(ctx, p.ID); execErr != nil {
					_ = delTomb.Close()
					return execErr
				}
			}
			_ = delTomb.Close()
		}

		touched, err := upsertPostingsTx(ctx, tx, batch.Upserts, syncGen, nowNano, "", false)
		if err != nil {
			return err
		}

		if len(batch.Deletes) > 0 {
			if delErr := deletePostingsTx(ctx, tx, batch.Deletes, nowNano); delErr != nil {
				return delErr
			}
		}

		if batch.BoxID > 0 && batch.NextFeedSince != "" {
			canAdvance := storedFeedSince == "" || batch.BatchStartSince == "" || storedFeedSince >= batch.BatchStartSince
			if canAdvance {
				if _, execErr := tx.ExecContext(ctx, `
					UPDATE boxes
					SET feed_since = ?,
						feed_version = CASE WHEN ? <> '' THEN ? ELSE feed_version END,
						synced_at = CASE WHEN ? <> '' THEN ? ELSE synced_at END
					WHERE id = ?
				`, batch.NextFeedSince, batch.NextFeedVersion, batch.NextFeedVersion, batch.SyncedAt, batch.SyncedAt, batch.BoxID); execErr != nil {
					return fmt.Errorf("advance feed checkpoint for box %d: %w", batch.BoxID, execErr)
				}
			}
		}

		for topicID := range touched {
			if ftsErr := rebuildFTSForTopicTx(ctx, tx, topicID); ftsErr != nil {
				return ftsErr
			}
		}
		return nil
	})
}

func upsertPostingsTx(
	ctx context.Context,
	tx *sql.Tx,
	postings []PostingRecord,
	syncGen int64,
	mutatedAt string,
	fetchStartedAt string,
	isHistory bool,
) (map[int64]bool, error) {
	if len(postings) == 0 {
		return nil, nil
	}

	var checkTombStmt *sql.Stmt
	if fetchStartedAt != "" {
		var err error
		checkTombStmt, err = tx.PrepareContext(ctx, `SELECT 1 FROM posting_tombstones WHERE posting_id = ? AND deleted_at >= ?`)
		if err != nil {
			return nil, err
		}
		defer func() { _ = checkTombStmt.Close() }()
	}

	var queryExistingStmt *sql.Stmt
	queryExistingStmt, err := tx.PrepareContext(ctx, `SELECT entry_count, active_at, updated_at, mutated_at, box_id FROM postings WHERE id = ?`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = queryExistingStmt.Close() }()

	upsertStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO postings(
			id, account_id, box_id, box_kind, topic_id, kind, subject, summary,
			sender_name, sender_email, sender_contact_id, sender_avatar_url,
			sender_avatar_color, sender_avatar_path, alternative_sender_name,
			app_bundle_url, posting_json, seen, bubbled_up, muted, box_group_id,
			active_at, created_at, updated_at, entry_count, has_attachments,
			blocked_trackers, app_url, hydrated, resync_gen, mutated_at
		) VALUES(
			?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
			CASE
				WHEN ? <> '' THEN ?
				ELSE COALESCE((SELECT avatar_path FROM contacts WHERE id = ? AND avatar_url <> '' AND avatar_url = ?), '')
			END,
			?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		)
		ON CONFLICT(id) DO UPDATE SET
			account_id = CASE WHEN excluded.account_id > 0 THEN excluded.account_id ELSE postings.account_id END,
			box_id = excluded.box_id,
			box_kind = excluded.box_kind,
			topic_id = CASE WHEN excluded.topic_id > 0 THEN excluded.topic_id ELSE postings.topic_id END,
			kind = excluded.kind,
			subject = excluded.subject,
			summary = CASE WHEN excluded.summary <> '' THEN excluded.summary ELSE postings.summary END,
			sender_name = CASE WHEN excluded.sender_name <> '' THEN excluded.sender_name ELSE postings.sender_name END,
			sender_email = CASE WHEN excluded.sender_email <> '' THEN excluded.sender_email ELSE postings.sender_email END,
			sender_contact_id = CASE WHEN excluded.sender_contact_id > 0 THEN excluded.sender_contact_id ELSE postings.sender_contact_id END,
			sender_avatar_url = CASE WHEN excluded.sender_avatar_url <> '' THEN excluded.sender_avatar_url ELSE postings.sender_avatar_url END,
			sender_avatar_color = CASE WHEN excluded.sender_avatar_color <> '' THEN excluded.sender_avatar_color ELSE postings.sender_avatar_color END,
			sender_avatar_path = CASE
				WHEN excluded.sender_avatar_path <> '' THEN excluded.sender_avatar_path
				WHEN excluded.sender_avatar_url <> '' AND excluded.sender_avatar_url <> postings.sender_avatar_url THEN ''
				ELSE postings.sender_avatar_path
			END,
			alternative_sender_name = CASE WHEN excluded.alternative_sender_name <> '' THEN excluded.alternative_sender_name ELSE postings.alternative_sender_name END,
			app_bundle_url = CASE WHEN excluded.app_bundle_url <> '' THEN excluded.app_bundle_url ELSE postings.app_bundle_url END,
			posting_json = CASE WHEN excluded.posting_json <> '' THEN excluded.posting_json ELSE postings.posting_json END,
			seen = excluded.seen,
			bubbled_up = excluded.bubbled_up,
			muted = excluded.muted,
			box_group_id = excluded.box_group_id,
			active_at = excluded.active_at,
			created_at = excluded.created_at,
			updated_at = CASE WHEN excluded.updated_at <> '' THEN excluded.updated_at ELSE postings.updated_at END,
			entry_count = excluded.entry_count,
			has_attachments = excluded.has_attachments,
			blocked_trackers = excluded.blocked_trackers,
			app_url = excluded.app_url,
			hydrated = CASE
				WHEN excluded.entry_count > postings.entry_count OR excluded.active_at > postings.active_at THEN 0
				WHEN excluded.hydrated = 1 THEN 1
				ELSE postings.hydrated
			END,
			resync_gen = CASE WHEN excluded.resync_gen > postings.resync_gen THEN excluded.resync_gen ELSE postings.resync_gen END,
			mutated_at = CASE WHEN excluded.mutated_at <> '' THEN excluded.mutated_at ELSE postings.mutated_at END
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = upsertStmt.Close() }()

	stampGenStmt, err := tx.PrepareContext(ctx, `UPDATE postings SET resync_gen = ? WHERE id = ? AND box_id = ? AND resync_gen < ?`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stampGenStmt.Close() }()

	invalidateSyncStmt, err := tx.PrepareContext(ctx, `
		UPDATE topic_sync
		SET index_complete = 0, bodies_complete = 0, recipients_complete = 0, full_meta_complete = 0
		WHERE topic_id = ?
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = invalidateSyncStmt.Close() }()

	touched := make(map[int64]bool, len(postings))
	for _, p := range postings {
		if checkTombStmt != nil {
			var deleted int
			tombErr := checkTombStmt.QueryRowContext(ctx, p.ID, fetchStartedAt).Scan(&deleted)
			if tombErr == nil {
				continue
			}
			if !errors.Is(tombErr, sql.ErrNoRows) {
				return nil, tombErr
			}
		}

		var oldEntryCount int
		var oldActiveAt, oldUpdatedAt, oldMutatedAt string
		var oldBoxID int64
		exists := false
		existErr := queryExistingStmt.QueryRowContext(ctx, p.ID).Scan(&oldEntryCount, &oldActiveAt, &oldUpdatedAt, &oldMutatedAt, &oldBoxID)
		if existErr == nil {
			exists = true
		} else if !errors.Is(existErr, sql.ErrNoRows) {
			return nil, existErr
		}

		// Protect newer live feed updates and CLI write-throughs from being
		// overwritten by an older history or head-page snapshot.
		if exists && fetchStartedAt != "" {
			newerMutation := oldMutatedAt != "" && oldMutatedAt > fetchStartedAt
			newerSnapshot := isHistory && ((oldUpdatedAt != "" && p.UpdatedAt != "" && oldUpdatedAt > p.UpdatedAt) || (oldActiveAt != "" && p.ActiveAt != "" && oldActiveAt > p.ActiveAt))
			if newerMutation || newerSnapshot {
				if syncGen > 0 && oldBoxID == p.BoxID {
					if _, genErr := stampGenStmt.ExecContext(ctx, syncGen, p.ID, p.BoxID, syncGen); genErr != nil {
						return nil, genErr
					}
				}
				continue
			}
		}

		if _, execErr := upsertStmt.ExecContext(ctx,
			p.ID, p.AccountID, p.BoxID, p.BoxKind, p.TopicID, p.Kind, p.Subject, p.Summary,
			p.SenderName, p.SenderEmail, p.SenderContactID, p.SenderAvatarURL,
			p.SenderAvatarColor,
			p.SenderAvatarPath, p.SenderAvatarPath, p.SenderContactID, p.SenderAvatarURL,
			p.AlternativeSenderName,
			p.AppBundleURL, p.PostingJSON, boolToInt(p.Seen), boolToInt(p.BubbledUp),
			boolToInt(p.Muted), p.BoxGroupID, p.ActiveAt, p.CreatedAt, p.UpdatedAt,
			p.EntryCount, boolToInt(p.HasAttachments), boolToInt(p.BlockedTrackers),
			p.AppURL, boolToInt(p.Hydrated), syncGen, mutatedAt,
		); execErr != nil {
			return nil, fmt.Errorf("upsert posting %d: %w", p.ID, execErr)
		}

		if exists && p.TopicID > 0 && (p.EntryCount > oldEntryCount || p.ActiveAt > oldActiveAt) {
			if _, invErr := invalidateSyncStmt.ExecContext(ctx, p.TopicID); invErr != nil {
				return nil, invErr
			}
		}
		if p.TopicID > 0 {
			touched[p.TopicID] = true
		}
	}
	return touched, nil
}

// UpsertEntries inserts or updates entries and refreshes mail_fts when indexed
// text changed. Prefer SaveTopicEntries when saving a complete thread fetch so
// topic_sync completion and entry membership replacement stay authoritative.
func (s *Store) UpsertEntries(ctx context.Context, entries []EntryRecord) error {
	if len(entries) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		touched, err := upsertEntriesTx(ctx, tx, entries)
		if err != nil {
			return err
		}
		for topicID := range touched {
			if ftsErr := rebuildFTSForTopicTx(ctx, tx, topicID); ftsErr != nil {
				return ftsErr
			}
		}
		return nil
	})
}

// SaveTopicEntries persists entries for a single topic atomically. Local entry
// membership (pruning removed entries) and topic_sync completion flags are
// updated ONLY when indexComplete is true.
func (s *Store) SaveTopicEntries(
	ctx context.Context,
	topicID, accountID int64,
	contacts []ContactRecord,
	entries []EntryRecord,
	indexComplete, bodiesComplete, recipientsComplete, fullMetaComplete bool,
) error {
	if topicID <= 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if err := upsertContactsTx(ctx, tx, contacts); err != nil {
			return err
		}
		if _, err := upsertEntriesTx(ctx, tx, entries); err != nil {
			return err
		}

		if indexComplete {
			keep := make(map[int64]bool, len(entries))
			for _, e := range entries {
				keep[e.ID] = true
			}
			rows, err := tx.QueryContext(ctx, `SELECT id FROM entries WHERE topic_id = ?`, topicID)
			if err != nil {
				return err
			}
			var staleIDs []int64
			for rows.Next() {
				var eid int64
				if scanErr := rows.Scan(&eid); scanErr != nil {
					_ = rows.Close()
					return scanErr
				}
				if !keep[eid] {
					staleIDs = append(staleIDs, eid)
				}
			}
			if iterErr := rows.Err(); iterErr != nil {
				_ = rows.Close()
				return iterErr
			}
			_ = rows.Close()

			if len(staleIDs) > 0 {
				delStmt, delPrepErr := tx.PrepareContext(ctx, `DELETE FROM entries WHERE id = ?`)
				if delPrepErr != nil {
					return delPrepErr
				}
				for _, eid := range staleIDs {
					if _, delErr := delStmt.ExecContext(ctx, eid); delErr != nil {
						_ = delStmt.Close()
						return delErr
					}
				}
				_ = delStmt.Close()
			}

			effBodies := bodiesComplete
			effRecips := recipientsComplete
			effFullMeta := fullMetaComplete
			if !effBodies && len(entries) > 0 {
				var total, missingBody, missingFullMeta int
				if scanErr := tx.QueryRowContext(ctx, `
					SELECT COUNT(*),
						COALESCE(SUM(CASE WHEN has_body = 0 THEN 1 ELSE 0 END), 0),
						COALESCE(SUM(CASE WHEN has_full_meta = 0 THEN 1 ELSE 0 END), 0)
					FROM entries WHERE topic_id = ?
				`, topicID).Scan(&total, &missingBody, &missingFullMeta); scanErr != nil {
					return scanErr
				}
				if total > 0 && missingBody == 0 {
					effBodies = true
					if missingFullMeta == 0 {
						effRecips = true
						effFullMeta = true
					}
				}
			}

			if _, syncErr := tx.ExecContext(ctx, `
				INSERT INTO topic_sync(
					topic_id, account_id, index_complete, bodies_complete,
					recipients_complete, full_meta_complete, updated_at
				) VALUES(?, ?, 1, ?, ?, ?, ?)
				ON CONFLICT(topic_id) DO UPDATE SET
					account_id = CASE WHEN excluded.account_id > 0 THEN excluded.account_id ELSE topic_sync.account_id END,
					index_complete = 1,
					bodies_complete = excluded.bodies_complete,
					recipients_complete = CASE WHEN excluded.recipients_complete = 1 THEN 1 WHEN excluded.bodies_complete = 0 THEN 0 ELSE topic_sync.recipients_complete END,
					full_meta_complete = CASE WHEN excluded.full_meta_complete = 1 THEN 1 WHEN excluded.bodies_complete = 0 THEN 0 ELSE topic_sync.full_meta_complete END,
					updated_at = excluded.updated_at
			`, topicID, accountID, boolToInt(effBodies), boolToInt(effRecips), boolToInt(effFullMeta), nowRFC3339Nano()); syncErr != nil {
				return fmt.Errorf("update topic_sync %d: %w", topicID, syncErr)
			}

			hydratedFlag := 0
			if effBodies {
				hydratedFlag = 1
			}
			if _, updErr := tx.ExecContext(ctx, `UPDATE postings SET hydrated = ? WHERE topic_id = ?`, hydratedFlag, topicID); updErr != nil {
				return updErr
			}
		}

		return rebuildFTSForTopicTx(ctx, tx, topicID)
	})
}

func upsertEntriesTx(ctx context.Context, tx *sql.Tx, entries []EntryRecord) (map[int64]bool, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO entries(
			id, topic_id, account_id, kind, sender_name, sender_email,
			sender_contact_id, sender_avatar_url, sender_avatar_color, sender_avatar_path,
			alternative_sender_name, to_list, cc_list, bcc_list, subject, summary,
			app_url, screened_in, body_state, creator_json, sender_json,
			recipients_json, received_via_json, body_html, body_text,
			created_at, updated_at, has_body, has_full_meta
		) VALUES(
			?, ?, ?, ?, ?, ?, ?,
			CASE
				WHEN ? <> '' THEN ?
				ELSE COALESCE((SELECT avatar_url FROM contacts WHERE id = ? AND avatar_url <> ''), '')
			END,
			CASE
				WHEN ? <> '' THEN ?
				ELSE COALESCE((SELECT avatar_background_color FROM contacts WHERE id = ? AND avatar_background_color <> ''), '')
			END,
			CASE
				WHEN ? <> '' THEN ?
				ELSE COALESCE((SELECT avatar_path FROM contacts WHERE id = ? AND avatar_path <> ''), '')
			END,
			?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		)
		ON CONFLICT(id) DO UPDATE SET
			topic_id = excluded.topic_id,
			account_id = CASE WHEN excluded.account_id > 0 THEN excluded.account_id ELSE entries.account_id END,
			kind = excluded.kind,
			sender_name = CASE WHEN excluded.sender_name <> '' THEN excluded.sender_name ELSE entries.sender_name END,
			sender_email = CASE WHEN excluded.sender_email <> '' THEN excluded.sender_email ELSE entries.sender_email END,
			sender_contact_id = CASE WHEN excluded.sender_contact_id > 0 THEN excluded.sender_contact_id ELSE entries.sender_contact_id END,
			sender_avatar_url = CASE WHEN excluded.sender_avatar_url <> '' THEN excluded.sender_avatar_url ELSE entries.sender_avatar_url END,
			sender_avatar_color = CASE WHEN excluded.sender_avatar_color <> '' THEN excluded.sender_avatar_color ELSE entries.sender_avatar_color END,
			sender_avatar_path = CASE
				WHEN excluded.sender_avatar_path <> '' THEN excluded.sender_avatar_path
				WHEN excluded.sender_avatar_url <> '' AND excluded.sender_avatar_url <> entries.sender_avatar_url THEN ''
				ELSE entries.sender_avatar_path
			END,
			alternative_sender_name = CASE WHEN excluded.alternative_sender_name <> '' THEN excluded.alternative_sender_name ELSE entries.alternative_sender_name END,
			to_list = CASE WHEN excluded.to_list <> '' OR excluded.has_full_meta = 1 THEN excluded.to_list ELSE entries.to_list END,
			cc_list = CASE WHEN excluded.cc_list <> '' OR excluded.has_full_meta = 1 THEN excluded.cc_list ELSE entries.cc_list END,
			bcc_list = CASE WHEN excluded.bcc_list <> '' OR excluded.has_full_meta = 1 THEN excluded.bcc_list ELSE entries.bcc_list END,
			subject = CASE WHEN excluded.subject <> '' THEN excluded.subject ELSE entries.subject END,
			summary = CASE WHEN excluded.summary <> '' THEN excluded.summary ELSE entries.summary END,
			app_url = CASE WHEN excluded.app_url <> '' THEN excluded.app_url ELSE entries.app_url END,
			screened_in = CASE WHEN excluded.screened_in IS NOT NULL THEN excluded.screened_in ELSE entries.screened_in END,
			body_state = CASE WHEN excluded.body_state <> '' THEN excluded.body_state ELSE entries.body_state END,
			creator_json = CASE WHEN excluded.creator_json <> '' THEN excluded.creator_json ELSE entries.creator_json END,
			sender_json = CASE WHEN excluded.sender_json <> '' OR excluded.has_full_meta = 1 THEN excluded.sender_json ELSE entries.sender_json END,
			recipients_json = CASE WHEN excluded.recipients_json <> '' THEN excluded.recipients_json ELSE entries.recipients_json END,
			received_via_json = CASE WHEN excluded.received_via_json <> '' OR excluded.has_full_meta = 1 THEN excluded.received_via_json ELSE entries.received_via_json END,
			body_html = CASE WHEN excluded.has_body = 1 THEN excluded.body_html ELSE entries.body_html END,
			body_text = CASE WHEN excluded.has_body = 1 THEN excluded.body_text ELSE entries.body_text END,
			created_at = CASE WHEN excluded.created_at <> '' THEN excluded.created_at ELSE entries.created_at END,
			updated_at = CASE WHEN excluded.updated_at <> '' THEN excluded.updated_at ELSE entries.updated_at END,
			has_body = CASE WHEN excluded.has_body = 1 THEN 1 ELSE entries.has_body END,
			has_full_meta = CASE WHEN excluded.has_full_meta = 1 THEN 1 ELSE entries.has_full_meta END
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stmt.Close() }()

	touched := make(map[int64]bool, len(entries))
	for _, e := range entries {
		if _, execErr := stmt.ExecContext(ctx,
			e.ID, e.TopicID, e.AccountID, e.Kind, e.SenderName, e.SenderEmail,
			e.SenderContactID,
			e.SenderAvatarURL, e.SenderAvatarURL, e.SenderContactID,
			e.SenderAvatarColor, e.SenderAvatarColor, e.SenderContactID,
			e.SenderAvatarPath, e.SenderAvatarPath, e.SenderContactID,
			e.AlternativeSenderName, e.ToList, e.CCList, e.BCCList, e.Subject, e.Summary,
			e.AppURL, nullBoolToSQL(e.ScreenedIn), e.BodyState, e.CreatorJSON, e.SenderJSON,
			e.RecipientsJSON, e.ReceivedViaJSON, e.BodyHTML, e.BodyText,
			e.CreatedAt, e.UpdatedAt, boolToInt(e.HasBody), boolToInt(e.HasFullMeta),
		); execErr != nil {
			return nil, fmt.Errorf("upsert entry %d: %w", e.ID, execErr)
		}
		if e.TopicID > 0 {
			touched[e.TopicID] = true
		}
	}
	return touched, nil
}

// ReplaceClearances atomically replaces pending Screener clearances for
// accountID (or all clearances when accountID == 0) and records completion in
// meta under clearances_synced:<accountID>.
func (s *Store) ReplaceClearances(ctx context.Context, accountID int64, clearances []ClearanceRecord) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if accountID > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM clearances WHERE account_id = ?`, accountID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `DELETE FROM clearances`); err != nil {
				return err
			}
		}

		if len(clearances) > 0 {
			stmt, err := tx.PrepareContext(ctx, `
				INSERT INTO clearances(
					id, account_id, topic_id, sender_name, sender_email,
					sender_contact_id, sender_avatar_url, sender_avatar_color, sender_avatar_path,
					subject, summary, created_at
				) VALUES(
					?, ?, ?, ?, ?, ?, ?, ?,
					CASE
						WHEN ? <> '' THEN ?
						ELSE COALESCE((SELECT avatar_path FROM contacts WHERE id = ? AND avatar_url <> '' AND avatar_url = ?), '')
					END,
					?, ?, ?
				)
				ON CONFLICT(id) DO UPDATE SET
					account_id = excluded.account_id,
					topic_id = excluded.topic_id,
					sender_name = excluded.sender_name,
					sender_email = excluded.sender_email,
					sender_contact_id = excluded.sender_contact_id,
					sender_avatar_url = excluded.sender_avatar_url,
					sender_avatar_color = excluded.sender_avatar_color,
					sender_avatar_path = excluded.sender_avatar_path,
					subject = excluded.subject,
					summary = excluded.summary,
					created_at = excluded.created_at
			`)
			if err != nil {
				return err
			}
			defer func() { _ = stmt.Close() }()

			for _, c := range clearances {
				accID := c.AccountID
				if accID == 0 {
					accID = accountID
				}
				if _, execErr := stmt.ExecContext(ctx,
					c.ID, accID, c.TopicID, c.SenderName, c.SenderEmail,
					c.SenderContactID, c.SenderAvatarURL, c.SenderAvatarColor,
					c.SenderAvatarPath, c.SenderAvatarPath, c.SenderContactID, c.SenderAvatarURL,
					c.Subject, c.Summary, c.CreatedAt,
				); execErr != nil {
					return fmt.Errorf("insert clearance %d: %w", c.ID, execErr)
				}
			}
		}

		metaKey := "clearances_synced:" + strconv.FormatInt(accountID, 10)
		if _, metaErr := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES(?, '1')`, metaKey); metaErr != nil {
			return metaErr
		}
		return nil
	})
}

func rebuildFTSForTopicTx(ctx context.Context, tx *sql.Tx, topicID int64) error {
	if topicID <= 0 {
		return nil
	}

	var subject, senderName, senderEmail, summary string
	err := tx.QueryRowContext(ctx,
		`SELECT subject, sender_name, sender_email, summary FROM postings WHERE topic_id = ? LIMIT 1`,
		topicID,
	).Scan(&subject, &senderName, &senderEmail, &summary)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	var senderParts []string
	if senderName != "" {
		senderParts = append(senderParts, senderName)
	}
	if senderEmail != "" {
		senderParts = append(senderParts, senderEmail)
	}

	rows, err := tx.QueryContext(ctx,
		`SELECT sender_name, sender_email, alternative_sender_name, subject, summary, body_text FROM entries WHERE topic_id = ? ORDER BY created_at ASC, id ASC`,
		topicID,
	)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	var bodyParts []string
	for rows.Next() {
		var eName, eEmail, eAlt, eSubj, eSumm, eBody string
		if scanErr := rows.Scan(&eName, &eEmail, &eAlt, &eSubj, &eSumm, &eBody); scanErr != nil {
			return scanErr
		}
		if eName != "" {
			senderParts = append(senderParts, eName)
		}
		if eEmail != "" {
			senderParts = append(senderParts, eEmail)
		}
		if eAlt != "" {
			senderParts = append(senderParts, eAlt)
		}
		if subject == "" && eSubj != "" {
			subject = eSubj
		}
		if summary == "" && eSumm != "" {
			summary = eSumm
		}
		if eBody != "" {
			bodyParts = append(bodyParts, eBody)
		}
	}
	if iterErr := rows.Err(); iterErr != nil {
		return iterErr
	}

	newSender := strings.Join(senderParts, " ")
	newBody := strings.Join(bodyParts, "\n")

	var oldSubject, oldSender, oldSummary, oldBody string
	existingErr := tx.QueryRowContext(ctx,
		`SELECT subject, sender, summary, body FROM mail_fts WHERE topic_id = ? LIMIT 1`,
		topicID,
	).Scan(&oldSubject, &oldSender, &oldSummary, &oldBody)
	hasExisting := existingErr == nil
	if existingErr != nil && !errors.Is(existingErr, sql.ErrNoRows) {
		return existingErr
	}

	if subject == "" && summary == "" && newBody == "" {
		if !hasExisting {
			return nil
		}
		_, delErr := tx.ExecContext(ctx, `DELETE FROM mail_fts WHERE topic_id = ?`, topicID)
		return delErr
	}

	if hasExisting && oldSubject == subject && oldSender == newSender && oldSummary == summary && oldBody == newBody {
		return nil
	}

	if hasExisting {
		if _, delErr := tx.ExecContext(ctx, `DELETE FROM mail_fts WHERE topic_id = ?`, topicID); delErr != nil {
			return fmt.Errorf("clear mail_fts for topic %d: %w", topicID, delErr)
		}
	}
	_, insErr := tx.ExecContext(ctx,
		`INSERT INTO mail_fts(topic_id, subject, sender, summary, body) VALUES(?, ?, ?, ?, ?)`,
		topicID, subject, newSender, summary, newBody,
	)
	return insErr
}

// MarkSeen marks the given posting IDs as seen and pops bubbles (seen=1, bubbled_up=0).
func (s *Store) MarkSeen(ctx context.Context, postingIDs []int64) error {
	now := nowRFC3339Nano()
	return s.execForEachID(ctx, `UPDATE postings SET seen = 1, bubbled_up = 0, mutated_at = ? WHERE id = ?`, postingIDs, func(id int64) []any {
		return []any{now, id}
	})
}

// MarkUnseen marks the given posting IDs as unseen.
func (s *Store) MarkUnseen(ctx context.Context, postingIDs []int64) error {
	now := nowRFC3339Nano()
	return s.execForEachID(ctx, `UPDATE postings SET seen = 0, mutated_at = ? WHERE id = ?`, postingIDs, func(id int64) []any {
		return []any{now, id}
	})
}

// MovePostings updates box_id, box_kind, and seen status when moved out of imbox.
func (s *Store) MovePostings(ctx context.Context, postingIDs []int64, targetBoxID int64, targetBoxKind string) error {
	now := nowRFC3339Nano()
	return s.execForEachID(ctx, `
		UPDATE postings
		SET box_id = CASE WHEN ? > 0 THEN ? ELSE box_id END,
			box_kind = ?,
			seen = CASE WHEN ? <> 'imbox' THEN 1 ELSE seen END,
			mutated_at = ?
		WHERE id = ?
	`, postingIDs, func(id int64) []any {
		return []any{targetBoxID, targetBoxID, targetBoxKind, targetBoxKind, now, id}
	})
}

// DeletePostings deletes postings (used by trash/spam/watch deleted), records
// tombstones so an in-flight history snapshot cannot resurrect them, and prunes
// orphaned mail_fts rows.
func (s *Store) DeletePostings(ctx context.Context, postingIDs []int64) error {
	if len(postingIDs) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		return deletePostingsTx(ctx, tx, postingIDs, nowRFC3339Nano())
	})
}

func deletePostingsTx(ctx context.Context, tx *sql.Tx, postingIDs []int64, deletedAt string) error {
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

	tombStmt, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO posting_tombstones(posting_id, deleted_at) VALUES(?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = tombStmt.Close() }()

	var candidateTopics []int64
	seenTopics := make(map[int64]bool)
	for _, id := range postingIDs {
		var tid int64
		if scanErr := topicStmt.QueryRowContext(ctx, id).Scan(&tid); scanErr == nil && tid > 0 && !seenTopics[tid] {
			seenTopics[tid] = true
			candidateTopics = append(candidateTopics, tid)
		} else if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
			return scanErr
		}
		if _, tombErr := tombStmt.ExecContext(ctx, id, deletedAt); tombErr != nil {
			return tombErr
		}
		if _, delErr := delStmt.ExecContext(ctx, id); delErr != nil {
			return delErr
		}
	}
	return pruneOrphanedFTSTx(ctx, tx, candidateTopics)
}

func pruneOrphanedFTSTx(ctx context.Context, tx *sql.Tx, topicIDs []int64) error {
	if len(topicIDs) == 0 {
		return nil
	}
	countStmt, err := tx.PrepareContext(ctx, `SELECT COUNT(*) FROM postings WHERE topic_id = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = countStmt.Close() }()

	delFTSStmt, err := tx.PrepareContext(ctx, `DELETE FROM mail_fts WHERE topic_id = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = delFTSStmt.Close() }()

	for _, tid := range topicIDs {
		var remaining int
		if scanErr := countStmt.QueryRowContext(ctx, tid).Scan(&remaining); scanErr != nil {
			return scanErr
		}
		if remaining == 0 {
			if _, delErr := delFTSStmt.ExecContext(ctx, tid); delErr != nil {
				return delErr
			}
		}
	}
	return nil
}

// SetBubble updates bubbled_up state (bubble up --now vs bubble pop) and sets
// both box_kind = 'imbox' and box_id to the account's actual Imbox ID.
func (s *Store) SetBubble(ctx context.Context, postingIDs []int64, bubbledUp bool) error {
	now := nowRFC3339Nano()
	val := boolToInt(bubbledUp)
	return s.execForEachID(ctx, `
		UPDATE postings
		SET bubbled_up = ?,
			seen = CASE WHEN ? = 0 THEN 1 ELSE seen END,
			box_kind = 'imbox',
			box_id = COALESCE(
				(SELECT b.id FROM boxes b WHERE b.account_id = postings.account_id AND b.kind = 'imbox' ORDER BY b.id ASC LIMIT 1),
				box_id
			),
			mutated_at = ?
		WHERE id = ?
	`, postingIDs, func(id int64) []any {
		return []any{val, val, now, id}
	})
}

// SetMuted updates the muted flag on the given posting IDs.
func (s *Store) SetMuted(ctx context.Context, postingIDs []int64, muted bool) error {
	now := nowRFC3339Nano()
	val := boolToInt(muted)
	return s.execForEachID(ctx, `UPDATE postings SET muted = ?, mutated_at = ? WHERE id = ?`, postingIDs, func(id int64) []any {
		return []any{val, now, id}
	})
}

// DeleteClearances removes clearances by ID.
func (s *Store) DeleteClearances(ctx context.Context, clearanceIDs []int64) error {
	return s.execForEachID(ctx, `DELETE FROM clearances WHERE id = ?`, clearanceIDs, func(id int64) []any {
		return []any{id}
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

// InvalidateTopic clears authoritative topic_sync completion, marks postings
// unhydrated, and clears has_full_meta so the next thread read (in any format)
// or sync refreshes from the server. If newSubject is non-empty, it updates the
// subject on postings/entries and refreshes mail_fts.
func (s *Store) InvalidateTopic(ctx context.Context, topicID int64, newSubject string) error {
	if topicID <= 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE postings SET hydrated = 0 WHERE topic_id = ?`, topicID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE entries SET has_full_meta = 0 WHERE topic_id = ?`, topicID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE topic_sync
			SET index_complete = 0, bodies_complete = 0, recipients_complete = 0, full_meta_complete = 0
			WHERE topic_id = ?
		`, topicID); err != nil {
			return err
		}
		if newSubject != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE postings SET subject = ?, mutated_at = ? WHERE topic_id = ?`, newSubject, nowRFC3339Nano(), topicID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE entries SET subject = ? WHERE topic_id = ?`, newSubject, topicID); err != nil {
				return err
			}
			if err := rebuildFTSForTopicTx(ctx, tx, topicID); err != nil {
				return err
			}
		}
		return nil
	})
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullBoolToSQL(b *bool) sql.NullInt64 {
	if b == nil {
		return sql.NullInt64{}
	}
	if *b {
		return sql.NullInt64{Int64: 1, Valid: true}
	}
	return sql.NullInt64{Int64: 0, Valid: true}
}
