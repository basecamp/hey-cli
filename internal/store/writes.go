package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// UpsertBoxes inserts or updates mailbox rows.
func (s *Store) UpsertBoxes(ctx context.Context, boxes []BoxRecord) error {
	if len(boxes) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO boxes(id, account_id, kind, name, next_history_url, next_incremental_url, fully_synced, synced_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				account_id = CASE WHEN excluded.account_id > 0 THEN excluded.account_id ELSE boxes.account_id END,
				kind = excluded.kind,
				name = excluded.name,
				next_history_url = CASE WHEN excluded.next_history_url <> '' THEN excluded.next_history_url ELSE boxes.next_history_url END,
				next_incremental_url = CASE WHEN excluded.next_incremental_url <> '' THEN excluded.next_incremental_url ELSE boxes.next_incremental_url END,
				fully_synced = CASE WHEN excluded.fully_synced = 1 THEN 1 ELSE boxes.fully_synced END,
				synced_at = CASE WHEN excluded.synced_at <> '' THEN excluded.synced_at ELSE boxes.synced_at END
		`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()

		for _, b := range boxes {
			if _, err := stmt.ExecContext(ctx,
				b.ID, b.AccountID, b.Kind, b.Name,
				b.NextHistoryURL, b.NextIncrementalURL, boolToInt(b.FullySynced), b.SyncedAt,
			); err != nil {
				return fmt.Errorf("upsert box %d: %w", b.ID, err)
			}
		}
		return nil
	})
}

// UpdateBoxSyncState updates pagination/sync progress for a box.
func (s *Store) UpdateBoxSyncState(ctx context.Context, boxID int64, nextHistoryURL, nextIncrementalURL string, fullySynced bool, syncedAt string) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE boxes
			SET next_history_url = ?,
				next_incremental_url = CASE WHEN ? <> '' THEN ? ELSE next_incremental_url END,
				fully_synced = CASE WHEN ? = 1 THEN 1 ELSE fully_synced END,
				synced_at = ?
			WHERE id = ?
		`, nextHistoryURL, nextIncrementalURL, nextIncrementalURL, boolToInt(fullySynced), syncedAt, boxID)
		return err
	})
}

// ResetBoxSync resets fully_synced and next_history_url (used by hey sync --full).
func (s *Store) ResetBoxSync(ctx context.Context, boxID int64) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if boxID > 0 {
			_, err := tx.ExecContext(ctx, `UPDATE boxes SET fully_synced = 0, next_history_url = '' WHERE id = ?`, boxID)
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE boxes SET fully_synced = 0, next_history_url = ''`)
		return err
	})
}

// UpsertContacts inserts or updates contact records, preserving cached avatar_path
// while avatar_url remains unchanged.
func (s *Store) UpsertContacts(ctx context.Context, contacts []ContactRecord) error {
	if len(contacts) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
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
			if _, err := stmt.ExecContext(ctx,
				c.ID, c.AccountID, c.Name, c.EmailAddress, c.AvatarURL,
				c.AvatarBackgroundColor, c.Initials, c.AvatarPath, c.AvatarFetchedAt, c.UpdatedAt,
			); err != nil {
				return fmt.Errorf("upsert contact %d: %w", c.ID, err)
			}
		}
		return nil
	})
}

// UpsertPostings inserts or updates postings and rebuilds mail_fts for touched topics.
func (s *Store) UpsertPostings(ctx context.Context, postings []PostingRecord) error {
	if len(postings) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO postings(
				id, account_id, box_id, box_kind, topic_id, kind, subject, summary,
				sender_name, sender_email, sender_contact_id, sender_avatar_url,
				sender_avatar_color, sender_avatar_path, alternative_sender_name,
				app_bundle_url, posting_json, seen, bubbled_up, muted, box_group_id,
				active_at, created_at, updated_at, entry_count, has_attachments,
				blocked_trackers, app_url, hydrated
			) VALUES(
				?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
				CASE
					WHEN ? <> '' THEN ?
					ELSE COALESCE((SELECT avatar_path FROM contacts WHERE id = ? AND avatar_url <> '' AND avatar_url = ?), '')
				END,
				?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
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
				END
		`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()

		touched := make(map[int64]bool, len(postings))
		for _, p := range postings {
			if _, err := stmt.ExecContext(ctx,
				p.ID, p.AccountID, p.BoxID, p.BoxKind, p.TopicID, p.Kind, p.Subject, p.Summary,
				p.SenderName, p.SenderEmail, p.SenderContactID, p.SenderAvatarURL,
				p.SenderAvatarColor,
				p.SenderAvatarPath, p.SenderAvatarPath, p.SenderContactID, p.SenderAvatarURL,
				p.AlternativeSenderName,
				p.AppBundleURL, p.PostingJSON, boolToInt(p.Seen), boolToInt(p.BubbledUp),
				boolToInt(p.Muted), p.BoxGroupID, p.ActiveAt, p.CreatedAt, p.UpdatedAt,
				p.EntryCount, boolToInt(p.HasAttachments), boolToInt(p.BlockedTrackers),
				p.AppURL, boolToInt(p.Hydrated),
			); err != nil {
				return fmt.Errorf("upsert posting %d: %w", p.ID, err)
			}
			if p.TopicID > 0 {
				touched[p.TopicID] = true
			}
		}

		for topicID := range touched {
			if err := rebuildFTSForTopicTx(ctx, tx, topicID); err != nil {
				return err
			}
		}
		return nil
	})
}

// UpsertEntries inserts or updates entries, rebuilds mail_fts for touched topics,
// and marks postings hydrated when all entries for the topic have bodies.
func (s *Store) UpsertEntries(ctx context.Context, entries []EntryRecord) error {
	if len(entries) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO entries(
				id, topic_id, account_id, kind, sender_name, sender_email,
				sender_contact_id, sender_avatar_url, sender_avatar_color, sender_avatar_path,
				alternative_sender_name, to_list, cc_list, bcc_list, subject, summary,
				app_url, screened_in, body_state, creator_json, sender_json,
				recipients_json, received_via_json, body_html, body_text,
				created_at, updated_at, has_body, has_full_meta
			) VALUES(
				?, ?, ?, ?, ?, ?, ?, ?, ?,
				CASE
					WHEN ? <> '' THEN ?
					ELSE COALESCE((SELECT avatar_path FROM contacts WHERE id = ? AND avatar_url <> '' AND avatar_url = ?), '')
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
			return err
		}
		defer func() { _ = stmt.Close() }()

		touched := make(map[int64]bool, len(entries))
		for _, e := range entries {
			if _, err := stmt.ExecContext(ctx,
				e.ID, e.TopicID, e.AccountID, e.Kind, e.SenderName, e.SenderEmail,
				e.SenderContactID, e.SenderAvatarURL, e.SenderAvatarColor,
				e.SenderAvatarPath, e.SenderAvatarPath, e.SenderContactID, e.SenderAvatarURL,
				e.AlternativeSenderName, e.ToList, e.CCList, e.BCCList, e.Subject, e.Summary,
				e.AppURL, nullBoolToSQL(e.ScreenedIn), e.BodyState, e.CreatorJSON, e.SenderJSON,
				e.RecipientsJSON, e.ReceivedViaJSON, e.BodyHTML, e.BodyText,
				e.CreatedAt, e.UpdatedAt, boolToInt(e.HasBody), boolToInt(e.HasFullMeta),
			); err != nil {
				return fmt.Errorf("upsert entry %d: %w", e.ID, err)
			}
			if e.TopicID > 0 {
				touched[e.TopicID] = true
			}
		}

		for topicID := range touched {
			if err := rebuildFTSForTopicTx(ctx, tx, topicID); err != nil {
				return err
			}
			var total, missing int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*), COALESCE(SUM(CASE WHEN has_body = 0 THEN 1 ELSE 0 END), 0) FROM entries WHERE topic_id = ?`,
				topicID,
			).Scan(&total, &missing); err != nil {
				return err
			}
			if total > 0 && missing == 0 {
				if _, err := tx.ExecContext(ctx, `UPDATE postings SET hydrated = 1 WHERE topic_id = ?`, topicID); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// ReplaceClearances replaces pending Screener clearances for accountID (or all
// clearances when accountID == 0). When accountID > 0, migrated rows with
// account_id = 0 are also cleared so stale pre-migration clearances do not linger.
func (s *Store) ReplaceClearances(ctx context.Context, accountID int64, clearances []ClearanceRecord) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if accountID > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM clearances WHERE account_id = ? OR account_id = 0`, accountID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `DELETE FROM clearances`); err != nil {
				return err
			}
		}

		if len(clearances) == 0 {
			return nil
		}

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
			if _, err := stmt.ExecContext(ctx,
				c.ID, accID, c.TopicID, c.SenderName, c.SenderEmail,
				c.SenderContactID, c.SenderAvatarURL, c.SenderAvatarColor,
				c.SenderAvatarPath, c.SenderAvatarPath, c.SenderContactID, c.SenderAvatarURL,
				c.Subject, c.Summary, c.CreatedAt,
			); err != nil {
				return fmt.Errorf("insert clearance %d: %w", c.ID, err)
			}
		}
		return nil
	})
}

// ReconcileLegacyAccounts backfills account_id = 0 rows across postings and entries
// using boxes.account_id -> postings.account_id -> entries.account_id.
func (s *Store) ReconcileLegacyAccounts(ctx context.Context) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE postings
			SET account_id = COALESCE(
				(SELECT b.account_id FROM boxes b WHERE b.id = postings.box_id AND b.account_id > 0),
				postings.account_id
			)
			WHERE account_id = 0
		`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE entries
			SET account_id = COALESCE(
				(SELECT p.account_id FROM postings p WHERE p.topic_id = entries.topic_id AND p.account_id > 0 LIMIT 1),
				entries.account_id
			)
			WHERE account_id = 0
		`); err != nil {
			return err
		}
		return nil
	})
}

// RebuildFTSForTopic rebuilds the mail_fts entry for a single topic_id.
func (s *Store) RebuildFTSForTopic(ctx context.Context, topicID int64) error {
	if topicID <= 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		return rebuildFTSForTopicTx(ctx, tx, topicID)
	})
}

func rebuildFTSForTopicTx(ctx context.Context, tx *sql.Tx, topicID int64) error {
	if topicID <= 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM mail_fts WHERE topic_id = ?`, topicID); err != nil {
		return fmt.Errorf("clear mail_fts for topic %d: %w", topicID, err)
	}

	var subject, senderName, senderEmail, summary string
	err := tx.QueryRowContext(ctx,
		`SELECT subject, sender_name, sender_email, summary FROM postings WHERE topic_id = ? LIMIT 1`,
		topicID,
	).Scan(&subject, &senderName, &senderEmail, &summary)
	if err != nil && err != sql.ErrNoRows {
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
	if err := rows.Err(); err != nil {
		return err
	}

	if subject == "" && summary == "" && len(bodyParts) == 0 {
		return nil
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO mail_fts(topic_id, subject, sender, summary, body) VALUES(?, ?, ?, ?, ?)`,
		topicID, subject, strings.Join(senderParts, " "), summary, strings.Join(bodyParts, "\n"),
	)
	return err
}

// MarkSeen marks the given posting IDs as seen and pops bubbles (seen=1, bubbled_up=0).
func (s *Store) MarkSeen(ctx context.Context, postingIDs []int64) error {
	return s.execIDBatch(ctx, `UPDATE postings SET seen = 1, bubbled_up = 0 WHERE id IN `, postingIDs)
}

// MarkUnseen marks the given posting IDs as unseen.
func (s *Store) MarkUnseen(ctx context.Context, postingIDs []int64) error {
	return s.execIDBatch(ctx, `UPDATE postings SET seen = 0 WHERE id IN `, postingIDs)
}

// MovePostings updates box_id, box_kind, and seen status when moved out of imbox.
func (s *Store) MovePostings(ctx context.Context, postingIDs []int64, targetBoxID int64, targetBoxKind string) error {
	if len(postingIDs) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		placeholders, idArgs := inPlaceholders(postingIDs)
		args := make([]any, 0, 4+len(idArgs))
		args = append(args, targetBoxID, targetBoxID, targetBoxKind, targetBoxKind)
		args = append(args, idArgs...)
		query := `
			UPDATE postings
			SET box_id = CASE WHEN ? > 0 THEN ? ELSE box_id END,
				box_kind = ?,
				seen = CASE WHEN ? <> 'imbox' THEN 1 ELSE seen END
			WHERE id IN (` + placeholders + `)`
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	})
}

// DeletePostings deletes postings (used by trash/spam/watch deleted) and prunes
// orphaned mail_fts rows whose topic_id no longer exists in postings.
func (s *Store) DeletePostings(ctx context.Context, postingIDs []int64) error {
	if len(postingIDs) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		placeholders, args := inPlaceholders(postingIDs)

		rows, err := tx.QueryContext(ctx,
			`SELECT DISTINCT topic_id FROM postings WHERE topic_id > 0 AND id IN (`+placeholders+`)`,
			args...,
		)
		if err != nil {
			return err
		}
		var candidateTopics []int64
		for rows.Next() {
			var tid int64
			if scanErr := rows.Scan(&tid); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			candidateTopics = append(candidateTopics, tid)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		if _, err := tx.ExecContext(ctx, `DELETE FROM postings WHERE id IN (`+placeholders+`)`, args...); err != nil {
			return err
		}

		for _, tid := range candidateTopics {
			var remaining int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM postings WHERE topic_id = ?`, tid).Scan(&remaining); err != nil {
				return err
			}
			if remaining == 0 {
				if _, err := tx.ExecContext(ctx, `DELETE FROM mail_fts WHERE topic_id = ?`, tid); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// SetBubble updates bubbled_up state (bubble up --now vs bubble pop).
func (s *Store) SetBubble(ctx context.Context, postingIDs []int64, bubbledUp bool) error {
	if bubbledUp {
		return s.execIDBatch(ctx, `UPDATE postings SET bubbled_up = 1, box_kind = 'imbox' WHERE id IN `, postingIDs)
	}
	return s.execIDBatch(ctx, `UPDATE postings SET bubbled_up = 0, seen = 1, box_kind = 'imbox' WHERE id IN `, postingIDs)
}

// SetMuted updates the muted flag on the given posting IDs.
func (s *Store) SetMuted(ctx context.Context, postingIDs []int64, muted bool) error {
	if len(postingIDs) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		placeholders, idArgs := inPlaceholders(postingIDs)
		args := make([]any, 0, 1+len(idArgs))
		args = append(args, boolToInt(muted))
		args = append(args, idArgs...)
		_, err := tx.ExecContext(ctx, `UPDATE postings SET muted = ? WHERE id IN (`+placeholders+`)`, args...)
		return err
	})
}

// DeleteClearances removes clearances by ID.
func (s *Store) DeleteClearances(ctx context.Context, clearanceIDs []int64) error {
	return s.execIDBatch(ctx, `DELETE FROM clearances WHERE id IN `, clearanceIDs)
}

// InvalidateTopic marks a topic unhydrated and clears has_full_meta so the next
// thread read or sync refreshes from the server. If newSubject is non-empty, it
// updates the subject on postings/entries and rebuilds mail_fts.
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
		if newSubject != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE postings SET subject = ? WHERE topic_id = ?`, newSubject, topicID); err != nil {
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

func (s *Store) execIDBatch(ctx context.Context, prefix string, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		placeholders, args := inPlaceholders(ids)
		_, err := tx.ExecContext(ctx, prefix+"("+placeholders+")", args...)
		return err
	})
}

func inPlaceholders(ids []int64) (string, []any) {
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	return strings.Join(placeholders, ","), args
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
