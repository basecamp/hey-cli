package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

// OutboxPayload is the canonical JSON payload stored in pending_mutations.payload_json.
type OutboxPayload struct {
	// Common / targeting
	PostingIDs  []int64 `json:"posting_ids,omitempty"`
	TopicID     int64   `json:"topic_id,omitempty"`
	ClearanceID int64   `json:"clearance_id,omitempty"`
	FolderID    int64   `json:"folder_id,omitempty"`
	ContactID   int64   `json:"contact_id,omitempty"`
	AccountID   int64   `json:"account_id,omitempty"`

	// Move / Screen / Bubble
	TargetBoxID   int64  `json:"target_box_id,omitempty"`
	TargetBoxKind string `json:"target_box_kind,omitempty"`
	Seen          *bool  `json:"seen,omitempty"`
	Slot          string `json:"slot,omitempty"`
	OnDate        string `json:"on_date,omitempty"`
	BubbleUpAt    string `json:"bubble_up_at,omitempty"`
	Decision      string `json:"decision,omitempty"`

	// Labels / Rename
	Name         string `json:"name,omitempty"`
	TempFolderID int64  `json:"temp_folder_id,omitempty"`

	// Send / Reply / Forward / Comment
	Kind            string   `json:"kind,omitempty"`
	EntryID         int64    `json:"entry_id,omitempty"`
	From            string   `json:"from,omitempty"`
	ActingSenderID  int64    `json:"acting_sender_id,omitempty"`
	To              []string `json:"to,omitempty"`
	CC              []string `json:"cc,omitempty"`
	BCC             []string `json:"bcc,omitempty"`
	Subject         string   `json:"subject,omitempty"`
	BodyMarkdown    string   `json:"body_markdown,omitempty"`
	BodyHTML        string   `json:"body_html,omitempty"`
	BodyText        string   `json:"body_text,omitempty"`
	AttachmentPaths []string `json:"attachment_paths,omitempty"`
	DraftID         string   `json:"draft_id,omitempty"`
	NoNameTag       bool     `json:"no_name_tag,omitempty"`

	// Optimistic synthetic IDs and metadata
	TempPostingID int64  `json:"temp_posting_id,omitempty"`
	TempTopicID   int64  `json:"temp_topic_id,omitempty"`
	TempEntryID   int64  `json:"temp_entry_id,omitempty"`
	SenderName    string `json:"sender_name,omitempty"`
	SenderEmail   string `json:"sender_email,omitempty"`
	BoxID         int64  `json:"box_id,omitempty"`
	CreatedAt     string `json:"created_at,omitempty"`

	// Contact actions
	Destination  string `json:"destination,omitempty"`
	Bundled      *bool  `json:"bundled,omitempty"`
	NoteMarkdown string `json:"note_markdown,omitempty"`
	NoteHTML     string `json:"note_html,omitempty"`

	StickyID       int64  `json:"sticky_id,omitempty"`
	TempStickyID   int64  `json:"temp_sticky_id,omitempty"`
	StickyBody     string `json:"sticky_body,omitempty"`
	StickySize     string `json:"sticky_size,omitempty"`
	StickyPosition *int   `json:"sticky_position,omitempty"`
}

// activeOutboxState tracks all IDs protected by active pending/in_flight outbox rows
// so sync reconciliation never clobbers or deletes optimistic local state.
type activeOutboxState struct {
	rows         []PendingMutationRecord
	postingIDs   map[int64]bool
	topicIDs     map[int64]bool
	clearanceIDs map[int64]bool
	folderIDs    map[int64]bool
	entryIDs     map[int64]bool
}

// WithWriteTx runs fn inside an immediate SQLite write transaction.
func (s *Store) WithWriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	return s.withWriteTx(ctx, fn)
}

// NextTempIDTx allocates a strictly decreasing negative temporary ID using meta['next_temp_id']
// so temporary offline IDs never collide with positive server IDs or previously allocated IDs.
func NextTempIDTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	var cur int64 = -1
	raw, err := getMetaTx(ctx, tx, "next_temp_id")
	if err != nil {
		return 0, err
	}
	if raw != "" {
		if parsed, pErr := strconv.ParseInt(raw, 10, 64); pErr == nil && parsed < 0 {
			cur = parsed
		}
	}
	// Ensure cur is strictly below any existing negative row IDs in postings/entries/folders.
	for _, q := range []string{
		`SELECT COALESCE(MIN(id), 0) FROM postings WHERE id < 0 AND box_kind <> 'sentbox'`,
		`SELECT COALESCE(MIN(topic_id), 0) FROM postings WHERE topic_id < 0`,
		`SELECT COALESCE(MIN(id), 0) FROM entries WHERE id < 0`,
		`SELECT COALESCE(MIN(id), 0) FROM folders WHERE id < 0`,
	} {
		var m int64
		if scanErr := tx.QueryRowContext(ctx, q).Scan(&m); scanErr == nil && m <= cur {
			cur = m - 1
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES('next_temp_id', ?)`, strconv.FormatInt(cur-1, 10)); err != nil {
		return 0, err
	}
	return cur, nil
}

// InsertPendingMutationTx inserts an outbox row and returns its assigned row ID.
// If client_op_id already exists, returns the existing row ID idempotently without duplicating.
func InsertPendingMutationTx(ctx context.Context, tx *sql.Tx, m *PendingMutationRecord) (bool, error) {
	if m.Status == "" {
		m.Status = "pending"
	}
	var existingID int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM pending_mutations WHERE client_op_id = ? LIMIT 1`, m.ClientOpID).Scan(&existingID)
	if err == nil {
		m.ID = existingID
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO pending_mutations(
			client_op_id, kind, posting_id, topic_id, clearance_id, folder_id, contact_id,
			payload_json, created_at, attempts, next_retry_at, last_error, status
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, m.ClientOpID, m.Kind, m.PostingID, m.TopicID, m.ClearanceID, m.FolderID, m.ContactID,
		m.PayloadJSON, m.CreatedAt, m.Attempts, m.NextRetryAt, m.LastError, m.Status)
	if err != nil {
		return false, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return false, err
	}
	m.ID = id
	return true, nil
}

func loadActiveOutboxTx(ctx context.Context, tx *sql.Tx) (*activeOutboxState, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, client_op_id, kind, posting_id, topic_id, clearance_id, folder_id, contact_id,
			payload_json, created_at, attempts, next_retry_at, last_error, status
		FROM pending_mutations
		WHERE status IN ('pending', 'in_flight')
		ORDER BY id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	st := &activeOutboxState{
		postingIDs:   make(map[int64]bool),
		topicIDs:     make(map[int64]bool),
		clearanceIDs: make(map[int64]bool),
		folderIDs:    make(map[int64]bool),
		entryIDs:     make(map[int64]bool),
	}
	for rows.Next() {
		var m PendingMutationRecord
		if scanErr := rows.Scan(
			&m.ID, &m.ClientOpID, &m.Kind, &m.PostingID, &m.TopicID, &m.ClearanceID,
			&m.FolderID, &m.ContactID, &m.PayloadJSON, &m.CreatedAt,
			&m.Attempts, &m.NextRetryAt, &m.LastError, &m.Status,
		); scanErr != nil {
			return nil, scanErr
		}
		st.rows = append(st.rows, m)
		if m.PostingID != 0 {
			st.postingIDs[m.PostingID] = true
		}
		if m.TopicID != 0 {
			st.topicIDs[m.TopicID] = true
		}
		if m.ClearanceID != 0 {
			st.clearanceIDs[m.ClearanceID] = true
		}
		if m.FolderID != 0 {
			st.folderIDs[m.FolderID] = true
		}
		var p OutboxPayload
		if json.Unmarshal([]byte(m.PayloadJSON), &p) == nil {
			for _, pid := range p.PostingIDs {
				if pid != 0 {
					st.postingIDs[pid] = true
				}
			}
			if p.TopicID != 0 {
				st.topicIDs[p.TopicID] = true
			}
			if p.TempPostingID != 0 {
				st.postingIDs[p.TempPostingID] = true
			}
			if p.TempTopicID != 0 {
				st.topicIDs[p.TempTopicID] = true
			}
			if p.TempEntryID != 0 {
				st.entryIDs[p.TempEntryID] = true
			}
			if p.TempFolderID != 0 {
				st.folderIDs[p.TempFolderID] = true
			}
			if p.FolderID != 0 {
				st.folderIDs[p.FolderID] = true
			}
			if p.ClearanceID != 0 {
				st.clearanceIDs[p.ClearanceID] = true
			}
		}
	}
	return st, rows.Err()
}

// ApplyOutboxOverlayTx applies a single mutation's optimistic state onto local SQLite tables.
func ApplyOutboxOverlayTx(ctx context.Context, tx *sql.Tx, m PendingMutationRecord) error {
	var p OutboxPayload
	if strings.TrimSpace(m.PayloadJSON) != "" {
		if err := json.Unmarshal([]byte(m.PayloadJSON), &p); err != nil {
			return nil //nolint:nilerr // malformed legacy overlay payload is skipped rather than aborting sync
		}
	}
	pids := p.PostingIDs
	if len(pids) == 0 && m.PostingID != 0 {
		pids = []int64{m.PostingID}
	}

	switch m.Kind {
	case "trash":
		if len(pids) > 0 {
			return deletePostingsTx(ctx, tx, pids)
		}

	case "move":
		for _, pid := range pids {
			if _, err := tx.ExecContext(ctx, `
				UPDATE postings SET
					box_id = CASE WHEN ? > 0 THEN ? ELSE box_id END,
					box_kind = ?,
					seen = CASE WHEN ? <> 'imbox' THEN 1 ELSE seen END,
					bubbled_up = CASE WHEN ? <> 'imbox' THEN 0 ELSE bubbled_up END,
					bubble_up_at = CASE WHEN ? <> 'bubblebox' THEN '' ELSE bubble_up_at END,
					bubble_up_surprise = CASE WHEN ? <> 'bubblebox' THEN 0 ELSE bubble_up_surprise END
				WHERE id = ?
			`, p.TargetBoxID, p.TargetBoxID, p.TargetBoxKind, p.TargetBoxKind, p.TargetBoxKind, p.TargetBoxKind, p.TargetBoxKind, pid); err != nil {
				return err
			}
		}

	case "seen":
		seen := true
		if p.Seen != nil {
			seen = *p.Seen
		}
		for _, pid := range pids {
			if seen {
				if _, err := tx.ExecContext(ctx, `UPDATE postings SET seen = 1, bubbled_up = 0 WHERE id = ?`, pid); err != nil {
					return err
				}
			} else {
				if _, err := tx.ExecContext(ctx, `UPDATE postings SET seen = 0 WHERE id = ?`, pid); err != nil {
					return err
				}
			}
		}

	case "bubble_up":
		if strings.EqualFold(strings.TrimSpace(p.Slot), "now") {
			for _, pid := range pids {
				if _, err := tx.ExecContext(ctx, `
					UPDATE postings SET bubbled_up = 1, bubble_up_at = '', bubble_up_surprise = 0, box_kind = 'imbox',
						box_id = COALESCE((SELECT b.id FROM boxes b WHERE b.kind = 'imbox' AND (b.account_id = postings.account_id OR b.account_id = 0) ORDER BY CASE WHEN b.account_id = postings.account_id THEN 0 ELSE 1 END, b.id ASC LIMIT 1), box_id)
					WHERE id = ?
				`, pid); err != nil {
					return err
				}
			}
		} else {
			for _, pid := range pids {
				if _, err := tx.ExecContext(ctx, `
					UPDATE postings SET bubbled_up = 0, bubble_up_at = ?, bubble_up_surprise = 0, seen = 1, box_kind = 'bubblebox',
						box_id = COALESCE((SELECT b.id FROM boxes b WHERE b.kind = 'bubblebox' AND (b.account_id = postings.account_id OR b.account_id = 0) ORDER BY CASE WHEN b.account_id = postings.account_id THEN 0 ELSE 1 END, b.id ASC LIMIT 1), box_id)
					WHERE id = ?
				`, p.BubbleUpAt, pid); err != nil {
					return err
				}
			}
		}

	case "pop_bubble":
		for _, pid := range pids {
			if _, err := tx.ExecContext(ctx, `
				UPDATE postings SET bubbled_up = 0, bubble_up_at = '', bubble_up_surprise = 0, seen = 1, box_kind = 'imbox',
					box_id = COALESCE((SELECT b.id FROM boxes b WHERE b.kind = 'imbox' AND (b.account_id = postings.account_id OR b.account_id = 0) ORDER BY CASE WHEN b.account_id = postings.account_id THEN 0 ELSE 1 END, b.id ASC LIMIT 1), box_id)
				WHERE id = ?
			`, pid); err != nil {
				return err
			}
		}

	case "screen":
		cid := m.ClearanceID
		if cid == 0 {
			cid = p.ClearanceID
		}
		if cid > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM clearances WHERE id = ?`, cid); err != nil {
				return err
			}
		}

	case "label_create":
		fid := m.FolderID
		if fid == 0 {
			fid = p.TempFolderID
		}
		if fid != 0 && strings.TrimSpace(p.Name) != "" {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO folders(id, name, created_at, updated_at) VALUES(?, ?, ?, ?)
				ON CONFLICT(id) DO UPDATE SET name = excluded.name
			`, fid, strings.TrimSpace(p.Name), m.CreatedAt, m.CreatedAt); err != nil {
				return err
			}
			for _, pid := range pids {
				if pid != 0 {
					if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO posting_folders(posting_id, folder_id) VALUES(?, ?)`, pid, fid); err != nil {
						return err
					}
				}
			}
		}

	case "label_add":
		fid := m.FolderID
		if fid == 0 {
			fid = p.FolderID
		}
		if fid != 0 {
			for _, pid := range pids {
				if pid != 0 {
					if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO posting_folders(posting_id, folder_id) VALUES(?, ?)`, pid, fid); err != nil {
						return err
					}
				}
			}
		}

	case "label_remove":
		fid := m.FolderID
		if fid == 0 {
			fid = p.FolderID
		}
		for _, pid := range pids {
			if pid == 0 {
				continue
			}
			if fid == 0 {
				if _, err := tx.ExecContext(ctx, `DELETE FROM posting_folders WHERE posting_id = ?`, pid); err != nil {
					return err
				}
			} else {
				if _, err := tx.ExecContext(ctx, `DELETE FROM posting_folders WHERE posting_id = ? AND folder_id = ?`, pid, fid); err != nil {
					return err
				}
			}
		}

	case "rename":
		tid := m.TopicID
		if tid == 0 {
			tid = p.TopicID
		}
		if tid != 0 && strings.TrimSpace(p.Name) != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE postings SET subject = ? WHERE topic_id = ?`, p.Name, tid); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE entries SET subject = ? WHERE topic_id = ?`, p.Name, tid); err != nil {
				return err
			}
			if err := rebuildFTSForTopicTx(ctx, tx, tid); err != nil {
				return err
			}
		}

	case "comment":
		tid := m.TopicID
		if tid == 0 {
			tid = p.TopicID
		}
		if tid != 0 && p.TempEntryID < 0 {
			if err := upsertOptimisticEntryTx(ctx, tx, tid, "comment", p); err != nil {
				return err
			}
			if err := rebuildFTSForTopicTx(ctx, tx, tid); err != nil {
				return err
			}
		}

	case "send_compose":
		if p.TempPostingID < 0 && p.TempTopicID < 0 {
			summary := p.BodyText
			if len(summary) > 140 {
				summary = summary[:140]
			}
			boxID := p.BoxID
			if boxID == 0 {
				_ = tx.QueryRowContext(ctx, `SELECT id FROM boxes WHERE kind = 'imbox' ORDER BY id ASC LIMIT 1`).Scan(&boxID)
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO postings(
					id, account_id, box_id, box_kind, topic_id, kind, subject, summary,
					sender_name, sender_email, seen, bubbled_up, active_at, created_at,
					entry_count, has_attachments, blocked_trackers, hydrated
				) VALUES(?, ?, ?, 'imbox', ?, 'topic', ?, ?, ?, ?, 1, 0, ?, ?, 1, ?, 0, 1)
				ON CONFLICT(id) DO UPDATE SET
					subject = excluded.subject, summary = excluded.summary, active_at = excluded.active_at
			`, p.TempPostingID, p.AccountID, boxID, p.TempTopicID, p.Subject, summary,
				p.SenderName, p.SenderEmail, p.CreatedAt, p.CreatedAt, boolToInt(len(p.AttachmentPaths) > 0)); err != nil {
				return err
			}
			if p.TempEntryID < 0 {
				if err := upsertOptimisticEntryTx(ctx, tx, p.TempTopicID, "message", p); err != nil {
					return err
				}
			}
			if err := rebuildFTSForTopicTx(ctx, tx, p.TempTopicID); err != nil {
				return err
			}
		}

	case "send_reply", "send_forward":
		tid := m.TopicID
		if tid == 0 {
			tid = p.TopicID
		}
		if tid != 0 && p.TempEntryID < 0 {
			var existed int
			_ = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM entries WHERE id = ?)`, p.TempEntryID).Scan(&existed)
			if err := upsertOptimisticEntryTx(ctx, tx, tid, "message", p); err != nil {
				return err
			}
			if existed == 0 {
				if _, err := tx.ExecContext(ctx, `
					UPDATE postings SET
						entry_count = entry_count + 1,
						active_at = CASE WHEN ? > active_at THEN ? ELSE active_at END
					WHERE topic_id = ?
				`, p.CreatedAt, p.CreatedAt, tid); err != nil {
					return err
				}
			}
			if err := rebuildFTSForTopicTx(ctx, tx, tid); err != nil {
				return err
			}
		}
	}
	return nil
}

func upsertOptimisticEntryTx(ctx context.Context, tx *sql.Tx, topicID int64, kind string, p OutboxPayload) error {
	toList := strings.Join(p.To, ", ")
	ccList := strings.Join(p.CC, ", ")
	_, err := tx.ExecContext(ctx, `
		INSERT INTO entries(
			id, topic_id, account_id, kind, sender_name, sender_email,
			to_list, cc_list, subject, body_html, body_text, created_at, has_body
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
		ON CONFLICT(id) DO UPDATE SET
			subject = excluded.subject,
			body_html = excluded.body_html,
			body_text = excluded.body_text,
			to_list = excluded.to_list,
			cc_list = excluded.cc_list
	`, p.TempEntryID, topicID, p.AccountID, kind, p.SenderName, p.SenderEmail,
		toList, ccList, p.Subject, p.BodyHTML, p.BodyText, p.CreatedAt)
	return err
}

func reapplyOutboxOverlaysTx(ctx context.Context, tx *sql.Tx, active *activeOutboxState) error {
	if active == nil || len(active.rows) == 0 {
		return nil
	}
	for _, m := range active.rows {
		if err := ApplyOutboxOverlayTx(ctx, tx, m); err != nil {
			return err
		}
	}
	return nil
}

// MarkMutationInFlight atomically marks a pending mutation as in_flight before issuing HTTP POST.
func (s *Store) MarkMutationInFlight(ctx context.Context, id int64) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE pending_mutations SET status = 'in_flight', attempts = attempts + 1 WHERE id = ?`, id)
		return err
	})
}

// UpdateMutationRetry resets an outbox item back to pending with backoff and error metadata.
func (s *Store) UpdateMutationRetry(ctx context.Context, id int64, incrementAttempt bool, nextRetryAt, lastError string) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if incrementAttempt {
			_, err := tx.ExecContext(ctx, `
				UPDATE pending_mutations
				SET status = 'pending', attempts = attempts + 1, next_retry_at = ?, last_error = ?
				WHERE id = ?
			`, nextRetryAt, lastError, id)
			return err
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE pending_mutations
			SET status = 'pending', next_retry_at = ?, last_error = ?
			WHERE id = ?
		`, nextRetryAt, lastError, id)
		return err
	})
}

// DeletePendingMutation removes a completed or coalesced outbox row.
func (s *Store) DeletePendingMutation(ctx context.Context, id int64) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM pending_mutations WHERE id = ?`, id)
		return err
	})
}

// MarkMutationFailedPermanent marks a non-send mutation failed_permanent with last_error.
func (s *Store) MarkMutationFailedPermanent(ctx context.Context, id int64, lastError string) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE pending_mutations SET status = 'failed_permanent', last_error = ? WHERE id = ?`, lastError, id)
		return err
	})
}

// RemapTempFolderID replaces a negative temporary folder_id with the resolved real server folder_id
// across folders, posting_folders, and all queued pending_mutations rows in a single transaction.
func (s *Store) RemapTempFolderID(ctx context.Context, tempFolderID, realFolderID int64, realName string, outboxIDToDelete int64) error {
	if tempFolderID >= 0 || realFolderID <= 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if strings.TrimSpace(realName) != "" {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO folders(id, name, created_at, updated_at) VALUES(?, ?, '', '')
				ON CONFLICT(id) DO UPDATE SET name = excluded.name
			`, realFolderID, realName); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO posting_folders(posting_id, folder_id)
			SELECT posting_id, ? FROM posting_folders WHERE folder_id = ?
		`, realFolderID, tempFolderID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM posting_folders WHERE folder_id = ?`, tempFolderID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM folders WHERE id = ?`, tempFolderID); err != nil {
			return err
		}

		// Remap any subsequent queued pending_mutations referencing tempFolderID.
		rows, err := tx.QueryContext(ctx, `SELECT id, folder_id, payload_json FROM pending_mutations WHERE id <> ? ORDER BY id ASC`, outboxIDToDelete)
		if err != nil {
			return err
		}
		type remapRow struct {
			id      int64
			fid     int64
			payload string
		}
		var updates []remapRow
		for rows.Next() {
			var r remapRow
			if scanErr := rows.Scan(&r.id, &r.fid, &r.payload); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			var p OutboxPayload
			changed := false
			if r.fid == tempFolderID {
				r.fid = realFolderID
				changed = true
			}
			if json.Unmarshal([]byte(r.payload), &p) == nil {
				if p.FolderID == tempFolderID {
					p.FolderID = realFolderID
					changed = true
				}
				if p.TempFolderID == tempFolderID {
					p.TempFolderID = realFolderID
					changed = true
				}
				if changed {
					if b, mErr := json.Marshal(p); mErr == nil {
						r.payload = string(b)
					}
				}
			}
			if changed {
				updates = append(updates, r)
			}
		}
		if iterErr := rows.Err(); iterErr != nil {
			_ = rows.Close()
			return iterErr
		}
		_ = rows.Close()

		for _, u := range updates {
			if _, err := tx.ExecContext(ctx, `UPDATE pending_mutations SET folder_id = ?, payload_json = ? WHERE id = ?`, u.fid, u.payload, u.id); err != nil {
				return err
			}
		}

		if outboxIDToDelete > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM pending_mutations WHERE id = ?`, outboxIDToDelete); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) RemapTempStickyID(ctx context.Context, tempStickyID, realStickyID int64, createdAt, updatedAt string, outboxIDToDelete int64) error {
	if tempStickyID >= 0 || realStickyID <= 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES(?, ?)`,
			"sticky_id_map:"+strconv.FormatInt(tempStickyID, 10), strconv.FormatInt(realStickyID, 10)); err != nil {
			return err
		}

		var rawCache string
		if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'cached_stickies'`).Scan(&rawCache); err == nil && strings.TrimSpace(rawCache) != "" {
			var cached []map[string]any
			if json.Unmarshal([]byte(rawCache), &cached) == nil {
				changed := false
				for i := range cached {
					if idVal, ok := cached[i]["id"].(float64); ok && int64(idVal) == tempStickyID {
						cached[i]["id"] = realStickyID
						if createdAt != "" {
							cached[i]["created_at"] = createdAt
						}
						if updatedAt != "" {
							cached[i]["updated_at"] = updatedAt
						}
						changed = true
						break
					}
				}
				if changed {
					if b, mErr := json.Marshal(cached); mErr == nil {
						if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES('cached_stickies', ?)`, string(b)); err != nil {
							return err
						}
					}
				}
			}
		}

		rows, err := tx.QueryContext(ctx, `SELECT id, payload_json FROM pending_mutations WHERE id <> ? ORDER BY id ASC`, outboxIDToDelete)
		if err != nil {
			return err
		}
		type remapRow struct {
			id      int64
			payload string
		}
		var updates []remapRow
		for rows.Next() {
			var r remapRow
			if scanErr := rows.Scan(&r.id, &r.payload); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			var p OutboxPayload
			if json.Unmarshal([]byte(r.payload), &p) == nil {
				changed := false
				if p.StickyID == tempStickyID {
					p.StickyID = realStickyID
					changed = true
				}
				if p.TempStickyID == tempStickyID {
					p.TempStickyID = realStickyID
					changed = true
				}
				if changed {
					if b, mErr := json.Marshal(p); mErr == nil {
						r.payload = string(b)
						updates = append(updates, r)
					}
				}
			}
		}
		if iterErr := rows.Err(); iterErr != nil {
			_ = rows.Close()
			return iterErr
		}
		_ = rows.Close()

		for _, u := range updates {
			if _, err := tx.ExecContext(ctx, `UPDATE pending_mutations SET payload_json = ? WHERE id = ?`, u.payload, u.id); err != nil {
				return err
			}
		}
		if outboxIDToDelete > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM pending_mutations WHERE id = ?`, outboxIDToDelete); err != nil {
				return err
			}
		}
		return nil
	})
}

// RevertOptimisticSend removes temporary optimistic posting/entry rows for a failed/ambiguous send
// and deletes (or marks failed) the pending_mutations row in one atomic transaction.
func (s *Store) RevertOptimisticSend(ctx context.Context, outboxID int64, p OutboxPayload, deleteOutboxRow bool, lastError string) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if p.TempEntryID < 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM entries WHERE id = ?`, p.TempEntryID); err != nil {
				return err
			}
			if p.TopicID > 0 {
				if _, err := tx.ExecContext(ctx, `UPDATE postings SET entry_count = MAX(1, entry_count - 1) WHERE topic_id = ?`, p.TopicID); err != nil {
					return err
				}
				if err := rebuildFTSForTopicTx(ctx, tx, p.TopicID); err != nil {
					return err
				}
			}
		}
		if p.TempPostingID < 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM posting_folders WHERE posting_id = ?`, p.TempPostingID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM postings WHERE id = ?`, p.TempPostingID); err != nil {
				return err
			}
		}
		if p.TempTopicID < 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM entries WHERE topic_id = ?`, p.TempTopicID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM mail_fts WHERE rowid = ?`, p.TempTopicID); err != nil {
				return err
			}
		}
		if deleteOutboxRow {
			_, err := tx.ExecContext(ctx, `DELETE FROM pending_mutations WHERE id = ?`, outboxID)
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE pending_mutations SET status = 'failed_permanent', last_error = ? WHERE id = ?`, lastError, outboxID)
		return err
	})
}

// ReconcileOptimisticSendSuccess cleans up negative temporary rows after a queued send succeeds
// and optionally deletes the outbox row atomically.
func (s *Store) ReconcileOptimisticSendSuccess(ctx context.Context, outboxID int64, p OutboxPayload, realTopicID int64) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if p.TempEntryID < 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM entries WHERE id = ?`, p.TempEntryID); err != nil {
				return err
			}
		}
		if p.TempPostingID < 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM posting_folders WHERE posting_id = ?`, p.TempPostingID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM postings WHERE id = ?`, p.TempPostingID); err != nil {
				return err
			}
		}
		if p.TempTopicID < 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM entries WHERE topic_id = ?`, p.TempTopicID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM mail_fts WHERE rowid = ?`, p.TempTopicID); err != nil {
				return err
			}
		}
		if realTopicID > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE postings SET hydrated = 0 WHERE topic_id = ?`, realTopicID); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM pending_mutations WHERE id = ?`, outboxID)
		return err
	})
}

// HasPostingFolderRefs reports whether folderID is still attached to any posting in posting_folders.
func (s *Store) HasPostingFolderRefs(ctx context.Context, folderID int64) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM posting_folders WHERE folder_id = ?)`, folderID).Scan(&exists)
	return exists != 0, err
}

func formatIDInList(ids map[int64]bool) string {
	if len(ids) == 0 {
		return ""
	}
	parts := make([]string, 0, len(ids))
	for id := range ids {
		parts = append(parts, strconv.FormatInt(id, 10))
	}
	return strings.Join(parts, ",")
}
