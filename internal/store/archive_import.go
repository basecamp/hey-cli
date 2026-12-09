package store

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/basecamp/hey-cli/internal/htmlutil"
)

const (
	archiveReadBufSize   = 256 * 1024
	maxArchiveLineBytes  = 16 << 20 // 16 MiB max single NDJSON line
	archiveLineBatchSize = 64
	archiveSQLiteCacheKB = -65536 // 64 MiB SQLite page cache during bulk import
	defaultSQLiteCacheKB = -2000
)

type archiveLineType struct {
	Type string `json:"t"`
}

type archiveHeaderLine struct {
	V              int    `json:"v"`
	ServerTime     string `json:"server_time"`
	ChangesSince   string `json:"changes_since"`
	ChangesVersion int    `json:"changes_version"`
}

type archiveFooterLine struct {
	PostingCount int `json:"posting_count"`
	EntryCount   int `json:"entry_count"`
}

type archiveBoxLine struct {
	ID        int64  `json:"id"`
	AccountID int64  `json:"account_id"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
}

type archiveFolderLine struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

type archiveContact struct {
	ID                    int64  `json:"id"`
	AccountID             int64  `json:"account_id"`
	Name                  string `json:"name"`
	EmailAddress          string `json:"email_address"`
	AvatarURL             string `json:"avatar_url"`
	AvatarBackgroundColor string `json:"avatar_background_color"`
}

type archiveClearanceEntry struct {
	ID                    int64  `json:"id"`
	TopicID               int64  `json:"topic_id"`
	Subject               string `json:"subject"`
	Summary               string `json:"summary"`
	AlternativeSenderName string `json:"alternative_sender_name"`
}

type archiveClearanceLine struct {
	ID              int64                  `json:"id"`
	AccountID       int64                  `json:"account_id"`
	CreatedAt       string                 `json:"created_at"`
	Petitioner      *archiveContact        `json:"petitioner"`
	MostRecentEntry *archiveClearanceEntry `json:"most_recent_entry"`
}

type archiveBubbleUpSchedule struct {
	BubbleUpAt string `json:"bubble_up_at"`
	SurpriseMe bool   `json:"surprise_me"`
}

type archivePostingLine struct {
	ID                    int64                    `json:"id"`
	AccountID             int64                    `json:"account_id"`
	BoxID                 int64                    `json:"box_id"`
	BoxKind               string                   `json:"box_kind"`
	TopicID               *int64                   `json:"topic_id"`
	Kind                  string                   `json:"kind"`
	Name                  string                   `json:"name"`
	Summary               string                   `json:"summary"`
	Seen                  bool                     `json:"seen"`
	Bundled               bool                     `json:"bundled"`
	BubbledUp             bool                     `json:"bubbled_up"`
	BubbleUpAt            string                   `json:"bubble_up_at"`
	BubbleUpSurprise      bool                     `json:"bubble_up_surprise"`
	BubbleUpSchedule      *archiveBubbleUpSchedule `json:"bubble_up_schedule"`
	ActiveAt              string                   `json:"active_at"`
	CreatedAt             string                   `json:"created_at"`
	VisibleEntryCount     int                      `json:"visible_entry_count"`
	IncludesAttachments   bool                     `json:"includes_attachments"`
	BlockedTrackers       bool                     `json:"blocked_trackers"`
	AppURL                string                   `json:"app_url"`
	FolderIDs             []int64                  `json:"folder_ids"`
	Creator               *archiveContact          `json:"creator"`
	AlternativeSenderName string                   `json:"alternative_sender_name"`
}

type archiveAddressed struct {
	Directly []archiveContact `json:"directly"`
	Copied   []archiveContact `json:"copied"`
}

type archiveEntryLine struct {
	ID                    int64             `json:"id"`
	TopicID               int64             `json:"topic_id"`
	AccountID             int64             `json:"account_id"`
	Kind                  string            `json:"kind"`
	Subject               string            `json:"subject"`
	Content               string            `json:"content"`
	CreatedAt             string            `json:"created_at"`
	Creator               *archiveContact   `json:"creator"`
	Sender                *archiveContact   `json:"sender"`
	AlternativeSenderName string            `json:"alternative_sender_name"`
	Addressed             *archiveAddressed `json:"addressed"`
}

type archiveItemKind uint8

const (
	archiveItemHeader archiveItemKind = iota + 1
	archiveItemBox
	archiveItemFolder
	archiveItemClearance
	archiveItemPosting
	archiveItemEntry
	archiveItemFooter
)

type archiveItem struct {
	kind      archiveItemKind
	header    archiveHeaderLine
	footer    archiveFooterLine
	box       BoxRecord
	folder    FolderRecord
	clearance ClearanceRecord
	posting   PostingRecord
	folderIDs []int64
	entry     EntryRecord
}

// ImportArchive streams a gzip-compressed NDJSON archive (format v1) into the
// local store using parallel JSON + HTML-to-text workers and a single SQLite
// transaction. Existing rows from Phase 1 or local write-throughs/outbox are
// never clobbered; missing entry bodies are backfilled; mail_fts is populated
// in one bulk pass and optimized before commit. Truncated or mismatched archives
// roll back cleanly with zero partial writes.
func (s *Store) ImportArchive(ctx context.Context, r io.Reader) (ArchiveImportResult, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return ArchiveImportResult{}, fmt.Errorf("open archive gzip stream: %w", err)
	}
	defer func() { _ = gz.Close() }()

	workers := max(runtime.GOMAXPROCS(0), 1)
	parseCtx, cancelParse := context.WithCancel(ctx)
	defer cancelParse()

	var (
		errOnce  sync.Once
		firstErr error
	)
	recordErr := func(e error) {
		if e == nil {
			return
		}
		errOnce.Do(func() {
			firstErr = e
			cancelParse()
		})
	}

	lineBatches := make(chan [][]byte, workers*2)
	itemBatches := make(chan []archiveItem, workers*2)

	// Producer: stream lines from gzip into fixed-size batches.
	go func() {
		defer close(lineBatches)
		br := bufio.NewReaderSize(gz, archiveReadBufSize)
		batch := make([][]byte, 0, archiveLineBatchSize)
		for {
			line, readErr := readLineMax(br, maxArchiveLineBytes)
			if len(line) > 0 {
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) > 0 {
					batch = append(batch, trimmed)
					if len(batch) >= archiveLineBatchSize {
						select {
						case lineBatches <- batch:
							batch = make([][]byte, 0, archiveLineBatchSize)
						case <-parseCtx.Done():
							return
						}
					}
				}
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					if len(batch) > 0 {
						select {
						case lineBatches <- batch:
						case <-parseCtx.Done():
							return
						}
					}
					if closeErr := gz.Close(); closeErr != nil {
						recordErr(fmt.Errorf("verify archive gzip trailer: %w", closeErr))
					}
					return
				}
				recordErr(fmt.Errorf("read archive stream: %w", readErr))
				return
			}
		}
	}()

	// Workers: decode JSON + convert HTML bodies to plain text in parallel.
	var workerWG sync.WaitGroup
	for range workers {
		workerWG.Add(1)
		go func() {
			defer workerWG.Done()
			for batch := range lineBatches {
				items := make([]archiveItem, 0, len(batch))
				for _, raw := range batch {
					if parseCtx.Err() != nil {
						return
					}
					item, decErr := decodeArchiveLine(raw)
					if decErr != nil {
						recordErr(decErr)
						return
					}
					if item.kind != 0 {
						items = append(items, item)
					}
				}
				if len(items) > 0 {
					select {
					case itemBatches <- items:
					case <-parseCtx.Done():
						return
					}
				}
			}
		}()
	}
	go func() {
		workerWG.Wait()
		close(itemBatches)
	}()

	// Temporarily enlarge SQLite page cache for high-throughput bulk inserts.
	_, _ = s.db.ExecContext(ctx, fmt.Sprintf("PRAGMA cache_size = %d", archiveSQLiteCacheKB))
	defer func() {
		_, _ = s.db.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf("PRAGMA cache_size = %d", defaultSQLiteCacheKB))
	}()

	var result ArchiveImportResult
	txErr := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		active, err := loadActiveOutboxTx(ctx, tx)
		if err != nil {
			return err
		}

		boxStmt, err := tx.PrepareContext(ctx, `
			INSERT INTO boxes(id, account_id, kind, name) VALUES(?, ?, ?, ?)
			ON CONFLICT(id) DO NOTHING
		`)
		if err != nil {
			return err
		}
		defer func() { _ = boxStmt.Close() }()

		folderStmt, err := tx.PrepareContext(ctx, `
			INSERT INTO folders(id, name, created_at, updated_at) VALUES(?, ?, ?, ?)
			ON CONFLICT(id) DO NOTHING
		`)
		if err != nil {
			return err
		}
		defer func() { _ = folderStmt.Close() }()

		clearanceStmt, err := tx.PrepareContext(ctx, `
			INSERT INTO clearances(id, account_id, topic_id, sender_name, sender_email, sender_avatar_url, sender_avatar_color, sender_avatar_path, subject, summary, created_at)
			VALUES(?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?)
			ON CONFLICT(id) DO NOTHING
		`)
		if err != nil {
			return err
		}
		defer func() { _ = clearanceStmt.Close() }()

		postingStmt, err := tx.PrepareContext(ctx, `
			INSERT INTO postings(
				id, account_id, box_id, box_kind, topic_id, kind, subject, summary,
				sender_name, alternative_sender_name, sender_email, sender_contact_id, sender_avatar_url,
				sender_avatar_color, sender_avatar_path, seen, bundled, bubbled_up, bubble_up_at, bubble_up_surprise, active_at,
				created_at, entry_count, has_attachments, blocked_trackers, app_url, hydrated, resync_gen
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0)
			ON CONFLICT(id) DO NOTHING
		`)
		if err != nil {
			return err
		}
		defer func() { _ = postingStmt.Close() }()

		postingFolderStmt, err := tx.PrepareContext(ctx, `
			INSERT OR IGNORE INTO posting_folders(posting_id, folder_id) VALUES(?, ?)
		`)
		if err != nil {
			return err
		}
		defer func() { _ = postingFolderStmt.Close() }()

		entryStmt, err := tx.PrepareContext(ctx, `
			INSERT INTO entries(
				id, topic_id, account_id, kind, sender_name, alternative_sender_name, sender_email,
				sender_avatar_url, sender_avatar_color, sender_avatar_path,
				to_list, cc_list, subject, body_html, body_text, created_at, has_body
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, 1)
			ON CONFLICT(id) DO UPDATE SET
				alternative_sender_name = CASE WHEN entries.alternative_sender_name = '' THEN excluded.alternative_sender_name ELSE entries.alternative_sender_name END,
				body_html = excluded.body_html,
				body_text = excluded.body_text,
				has_body = 1
			WHERE entries.has_body = 0
		`)
		if err != nil {
			return err
		}
		defer func() { _ = entryStmt.Close() }()

		var (
			seenHeader         bool
			seenFooter         bool
			header             archiveHeaderLine
			footer             archiveFooterLine
			entryTouchedTopics = make(map[int64]bool)
		)

		for batch := range itemBatches {
			for i := range batch {
				item := &batch[i]
				switch item.kind {
				case archiveItemHeader:
					seenHeader = true
					header = item.header
				case archiveItemFooter:
					seenFooter = true
					footer = item.footer
				case archiveItemBox:
					if _, execErr := boxStmt.ExecContext(ctx, item.box.ID, item.box.AccountID, item.box.Kind, item.box.Name); execErr != nil {
						cancelParse()
						return fmt.Errorf("insert archive box %d: %w", item.box.ID, execErr)
					}
					result.Boxes++
				case archiveItemFolder:
					if _, execErr := folderStmt.ExecContext(ctx, item.folder.ID, item.folder.Name, item.folder.CreatedAt, item.folder.UpdatedAt); execErr != nil {
						cancelParse()
						return fmt.Errorf("insert archive folder %d: %w", item.folder.ID, execErr)
					}
					result.Folders++
				case archiveItemClearance:
					c := item.clearance
					if !active.clearanceIDs[c.ID] {
						if _, execErr := clearanceStmt.ExecContext(ctx,
							c.ID, c.AccountID, c.TopicID, c.SenderName, c.SenderEmail,
							c.SenderAvatarURL, c.SenderAvatarColor, c.Subject, c.Summary, c.CreatedAt,
						); execErr != nil {
							cancelParse()
							return fmt.Errorf("insert archive clearance %d: %w", c.ID, execErr)
						}
					}
					result.Clearances++
				case archiveItemPosting:
					p := item.posting
					if !active.postingIDs[p.ID] {
						res, execErr := postingStmt.ExecContext(ctx,
							p.ID, p.AccountID, p.BoxID, p.BoxKind, p.TopicID, p.Kind, p.Subject, p.Summary,
							p.SenderName, p.AlternativeSenderName, p.SenderEmail, p.SenderContactID, p.SenderAvatarURL, p.SenderAvatarColor,
							boolToInt(p.Seen), boolToInt(p.Bundled), boolToInt(p.BubbledUp), p.BubbleUpAt, boolToInt(p.BubbleUpSurprise), p.ActiveAt, p.CreatedAt, p.EntryCount,
							boolToInt(p.HasAttachments), boolToInt(p.BlockedTrackers), p.AppURL,
						)
						if execErr != nil {
							cancelParse()
							return fmt.Errorf("insert archive posting %d: %w", p.ID, execErr)
						}
						// Only write posting_folders for newly inserted postings so we
						// never clobber fresher Phase 1 or optimistic local label edits.
						if affected, _ := res.RowsAffected(); affected > 0 {
							for _, fid := range item.folderIDs {
								if fid <= 0 {
									continue
								}
								if _, pfErr := postingFolderStmt.ExecContext(ctx, p.ID, fid); pfErr != nil {
									cancelParse()
									return fmt.Errorf("insert archive posting_folder (%d,%d): %w", p.ID, fid, pfErr)
								}
							}
						}
					}
					result.Postings++
				case archiveItemEntry:
					e := item.entry
					res, execErr := entryStmt.ExecContext(ctx,
						e.ID, e.TopicID, e.AccountID, e.Kind, e.SenderName, e.AlternativeSenderName, e.SenderEmail,
						e.SenderAvatarURL, e.SenderAvatarColor, e.ToList, e.CCList,
						e.Subject, e.BodyHTML, e.BodyText, e.CreatedAt,
					)
					if execErr != nil {
						cancelParse()
						return fmt.Errorf("insert archive entry %d: %w", e.ID, execErr)
					}
					if affected, _ := res.RowsAffected(); affected > 0 && e.TopicID > 0 {
						entryTouchedTopics[e.TopicID] = true
					}
					result.Entries++
				}
			}
		}

		if firstErr != nil {
			return firstErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !seenHeader {
			return errors.New("archive missing required header record")
		}
		if !seenFooter {
			return errors.New("archive truncated: missing required footer record")
		}
		if result.Postings != footer.PostingCount || result.Entries != footer.EntryCount {
			return fmt.Errorf("archive count mismatch: got %d postings/%d entries, footer declared %d/%d",
				result.Postings, result.Entries, footer.PostingCount, footer.EntryCount)
		}

		// Mark archive postings hydrated wherever entries were imported.
		if _, err := tx.ExecContext(ctx, `
			UPDATE postings SET hydrated = 1
			WHERE hydrated = 0 AND topic_id > 0 AND kind <> 'bundle'
			  AND EXISTS (SELECT 1 FROM entries e WHERE e.topic_id = postings.topic_id AND e.has_body = 1)
		`); err != nil {
			return fmt.Errorf("mark archive postings hydrated: %w", err)
		}

		// Refresh any existing Phase 1 FTS rows whose entries were newly inserted or backfilled.
		if len(entryTouchedTopics) > 0 {
			existsStmt, err := tx.PrepareContext(ctx, `SELECT 1 FROM mail_fts WHERE rowid = ? LIMIT 1`)
			if err != nil {
				return err
			}
			var toRebuild []int64
			for tid := range entryTouchedTopics {
				var dummy int
				if scanErr := existsStmt.QueryRowContext(ctx, tid).Scan(&dummy); scanErr == nil {
					toRebuild = append(toRebuild, tid)
				}
			}
			_ = existsStmt.Close()
			for _, tid := range toRebuild {
				if ftsErr := rebuildFTSForTopicTx(ctx, tx, tid); ftsErr != nil {
					return fmt.Errorf("refresh backfilled fts topic %d: %w", tid, ftsErr)
				}
			}
		}

		// Re-apply active outbox overlays before bulk FTS indexing so optimistic
		// changes win and get indexed properly.
		if err := reapplyOutboxOverlaysTx(ctx, tx, active); err != nil {
			return err
		}

		// Bulk populate mail_fts in one SQL pass for all topics missing from mail_fts.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO mail_fts(rowid, topic_id, subject, sender, summary, body)
			WITH missing_topics AS (
				SELECT topic_id,
				       MAX(p_subject) AS p_subject,
				       MAX(p_sender_name) AS p_sender_name,
				       MAX(p_alt_sender_name) AS p_alt_sender_name,
				       MAX(p_sender_email) AS p_sender_email,
				       MAX(p_summary) AS p_summary
				FROM (
					SELECT p.topic_id, p.subject AS p_subject, p.sender_name AS p_sender_name,
					       p.alternative_sender_name AS p_alt_sender_name,
					       p.sender_email AS p_sender_email, p.summary AS p_summary
					FROM postings p
					WHERE p.topic_id <> 0
					  AND NOT EXISTS (SELECT 1 FROM mail_fts f WHERE f.rowid = p.topic_id)
					UNION ALL
					SELECT e.topic_id, '' AS p_subject, '' AS p_sender_name, '' AS p_alt_sender_name, '' AS p_sender_email, '' AS p_summary
					FROM entries e
					WHERE e.topic_id <> 0
					  AND EXISTS (SELECT 1 FROM postings p2 WHERE p2.topic_id = e.topic_id)
					  AND NOT EXISTS (SELECT 1 FROM mail_fts f WHERE f.rowid = e.topic_id)
				)
				GROUP BY topic_id
			),
			entry_agg AS (
				SELECT e.topic_id,
				       MIN(CASE WHEN e.subject <> '' THEN e.subject END) AS e_subject,
				       GROUP_CONCAT(NULLIF(TRIM(e.sender_name || ' ' || CASE WHEN e.alternative_sender_name <> e.sender_name THEN e.alternative_sender_name ELSE '' END || ' ' || e.sender_email), ''), ' ') AS e_senders,
				       GROUP_CONCAT(CASE WHEN e.body_text <> '' THEN e.body_text END, char(10)) AS e_body
				FROM entries e
				WHERE e.topic_id IN (SELECT topic_id FROM missing_topics)
				GROUP BY e.topic_id
			)
			SELECT m.topic_id,
			       m.topic_id,
			       CASE WHEN m.p_subject <> '' THEN m.p_subject ELSE COALESCE(a.e_subject, '') END,
			       TRIM(COALESCE(m.p_sender_name, '') || ' ' || CASE WHEN COALESCE(m.p_alt_sender_name, '') <> COALESCE(m.p_sender_name, '') THEN COALESCE(m.p_alt_sender_name, '') ELSE '' END || ' ' || COALESCE(m.p_sender_email, '') || ' ' || COALESCE(a.e_senders, '')),
			       COALESCE(m.p_summary, ''),
			       COALESCE(a.e_body, '')
			FROM missing_topics m
			LEFT JOIN entry_agg a ON a.topic_id = m.topic_id
			WHERE CASE WHEN m.p_subject <> '' THEN m.p_subject ELSE COALESCE(a.e_subject, '') END <> ''
			   OR COALESCE(m.p_summary, '') <> ''
			   OR COALESCE(a.e_body, '') <> ''
		`); err != nil {
			return fmt.Errorf("bulk populate mail_fts: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `INSERT INTO mail_fts(mail_fts) VALUES('optimize')`); err != nil {
			return fmt.Errorf("optimize mail_fts: %w", err)
		}

		changesVersion := header.ChangesVersion
		if changesVersion <= 0 {
			changesVersion = 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES('archive_imported', '1')`); err != nil {
			return err
		}
		if header.ChangesSince != "" {
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES('archive_replay_since', ?)`, header.ChangesSince); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES('archive_changes_version', ?)`, strconv.Itoa(changesVersion)); err != nil {
			return err
		}

		result.ChangesSince = header.ChangesSince
		result.ChangesVersion = changesVersion
		return nil
	})
	if txErr != nil {
		// Ensure producer/workers exit cleanly if transaction returned early.
		cancelParse()
		for range itemBatches {
		}
		return ArchiveImportResult{}, txErr
	}
	return result, nil
}

func decodeArchiveLine(raw []byte) (archiveItem, error) {
	var env archiveLineType
	if err := json.Unmarshal(raw, &env); err != nil {
		return archiveItem{}, fmt.Errorf("decode archive line type: %w", err)
	}
	switch env.Type {
	case "header":
		var h archiveHeaderLine
		if err := json.Unmarshal(raw, &h); err != nil {
			return archiveItem{}, fmt.Errorf("decode archive header: %w", err)
		}
		if h.V != 1 {
			return archiveItem{}, fmt.Errorf("unsupported archive format version %d", h.V)
		}
		return archiveItem{kind: archiveItemHeader, header: h}, nil

	case "footer":
		var f archiveFooterLine
		if err := json.Unmarshal(raw, &f); err != nil {
			return archiveItem{}, fmt.Errorf("decode archive footer: %w", err)
		}
		return archiveItem{kind: archiveItemFooter, footer: f}, nil

	case "box":
		var b archiveBoxLine
		if err := json.Unmarshal(raw, &b); err != nil {
			return archiveItem{}, fmt.Errorf("decode archive box: %w", err)
		}
		return archiveItem{
			kind: archiveItemBox,
			box:  BoxRecord{ID: b.ID, AccountID: b.AccountID, Kind: b.Kind, Name: b.Name},
		}, nil

	case "folder":
		var f archiveFolderLine
		if err := json.Unmarshal(raw, &f); err != nil {
			return archiveItem{}, fmt.Errorf("decode archive folder: %w", err)
		}
		return archiveItem{
			kind: archiveItemFolder,
			folder: FolderRecord{
				ID:        f.ID,
				Name:      f.Name,
				CreatedAt: normalizeArchiveTimestamp(f.CreatedAt),
				UpdatedAt: normalizeArchiveTimestamp(f.UpdatedAt),
			},
		}, nil

	case "clearance":
		var c archiveClearanceLine
		if err := json.Unmarshal(raw, &c); err != nil {
			return archiveItem{}, fmt.Errorf("decode archive clearance: %w", err)
		}
		rec := ClearanceRecord{
			ID:        c.ID,
			AccountID: c.AccountID,
			CreatedAt: normalizeArchiveTimestamp(c.CreatedAt),
		}
		if c.Petitioner != nil {
			if rec.AccountID == 0 {
				rec.AccountID = c.Petitioner.AccountID
			}
			rec.SenderName = c.Petitioner.Name
			rec.SenderEmail = c.Petitioner.EmailAddress
			rec.SenderAvatarURL = c.Petitioner.AvatarURL
			rec.SenderAvatarColor = c.Petitioner.AvatarBackgroundColor
			rec.SenderContactID = c.Petitioner.ID
		}
		if c.MostRecentEntry != nil {
			rec.TopicID = c.MostRecentEntry.TopicID
			rec.Subject = c.MostRecentEntry.Subject
			rec.Summary = c.MostRecentEntry.Summary
			if rec.SenderName == "" {
				rec.SenderName = c.MostRecentEntry.AlternativeSenderName
			}
		}
		return archiveItem{kind: archiveItemClearance, clearance: rec}, nil

	case "posting":
		var p archivePostingLine
		if err := json.Unmarshal(raw, &p); err != nil {
			return archiveItem{}, fmt.Errorf("decode archive posting: %w", err)
		}
		kind := p.Kind
		if kind == "" {
			kind = "topic"
		}
		var topicID int64
		if p.TopicID != nil {
			topicID = *p.TopicID
		}
		activeAt := normalizeArchiveTimestamp(p.ActiveAt)
		createdAt := normalizeArchiveTimestamp(p.CreatedAt)
		if activeAt == "" {
			activeAt = createdAt
		}
		rawBubbleUpAt := p.BubbleUpAt
		bubbleSurprise := p.BubbleUpSurprise
		if p.BubbleUpSchedule != nil {
			if rawBubbleUpAt == "" {
				rawBubbleUpAt = p.BubbleUpSchedule.BubbleUpAt
			}
			bubbleSurprise = bubbleSurprise || p.BubbleUpSchedule.SurpriseMe
		}
		rec := PostingRecord{
			ID:               p.ID,
			AccountID:        p.AccountID,
			BoxID:            p.BoxID,
			BoxKind:          p.BoxKind,
			TopicID:          topicID,
			Kind:             kind,
			Subject:          p.Name,
			Summary:          p.Summary,
			Seen:             p.Seen,
			Bundled:          p.Bundled,
			BubbledUp:        p.BubbledUp,
			BubbleUpAt:       normalizeArchiveTimestamp(rawBubbleUpAt),
			BubbleUpSurprise: bubbleSurprise,
			ActiveAt:         activeAt,
			CreatedAt:        createdAt,
			EntryCount:       max(p.VisibleEntryCount, 1),
			HasAttachments:   p.IncludesAttachments,
			BlockedTrackers:  p.BlockedTrackers,
			AppURL:           p.AppURL,
		}
		rec.AlternativeSenderName = strings.TrimSpace(p.AlternativeSenderName)
		if p.Creator != nil {
			rec.SenderName = p.Creator.Name
			rec.SenderEmail = p.Creator.EmailAddress
			rec.SenderContactID = p.Creator.ID
			rec.SenderAvatarURL = p.Creator.AvatarURL
			rec.SenderAvatarColor = p.Creator.AvatarBackgroundColor
		}
		if rec.SenderName == "" {
			rec.SenderName = rec.AlternativeSenderName
		}
		return archiveItem{kind: archiveItemPosting, posting: rec, folderIDs: p.FolderIDs}, nil

	case "entry":
		var e archiveEntryLine
		if err := json.Unmarshal(raw, &e); err != nil {
			return archiveItem{}, fmt.Errorf("decode archive entry: %w", err)
		}
		kind := e.Kind
		if kind == "" {
			kind = "message"
		}
		contact := e.Creator
		if contact == nil {
			contact = e.Sender
		}
		rec := EntryRecord{
			ID:        e.ID,
			TopicID:   e.TopicID,
			AccountID: e.AccountID,
			Kind:      kind,
			Subject:   e.Subject,
			BodyHTML:  e.Content,
			CreatedAt: normalizeArchiveTimestamp(e.CreatedAt),
			HasBody:   true,
		}
		if e.Content != "" {
			rec.BodyText = htmlutil.ToText(e.Content)
		}
		rec.AlternativeSenderName = strings.TrimSpace(e.AlternativeSenderName)
		if contact != nil {
			if rec.AccountID == 0 {
				rec.AccountID = contact.AccountID
			}
			rec.SenderName = contact.Name
			rec.SenderEmail = contact.EmailAddress
			rec.SenderAvatarURL = contact.AvatarURL
			rec.SenderAvatarColor = contact.AvatarBackgroundColor
		}
		if rec.SenderName == "" {
			rec.SenderName = rec.AlternativeSenderName
		}
		if e.Addressed != nil {
			rec.ToList = formatArchiveContacts(e.Addressed.Directly)
			rec.CCList = formatArchiveContacts(e.Addressed.Copied)
		}
		return archiveItem{kind: archiveItemEntry, entry: rec}, nil

	default:
		// Ignore unknown future record types gracefully so minor additive
		// archive fields do not break older clients.
		return archiveItem{}, nil
	}
}

func readLineMax(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var full []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 {
			if len(full)+len(frag) > maxBytes {
				return nil, fmt.Errorf("archive line exceeds %d byte limit", maxBytes)
			}
			if full == nil && !errors.Is(err, bufio.ErrBufferFull) {
				// Common fast path: single slice fits in buffer; copy out before next ReadSlice.
				out := make([]byte, len(frag))
				copy(out, frag)
				return out, err
			}
			full = append(full, frag...)
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return full, err
		}
	}
}

func formatArchiveContacts(contacts []archiveContact) string {
	if len(contacts) == 0 {
		return ""
	}
	parts := make([]string, 0, len(contacts))
	for _, c := range contacts {
		switch {
		case c.Name != "" && c.EmailAddress != "":
			parts = append(parts, c.Name+" <"+c.EmailAddress+">")
		case c.EmailAddress != "":
			parts = append(parts, c.EmailAddress)
		case c.Name != "":
			parts = append(parts, c.Name)
		}
	}
	return strings.Join(parts, ", ")
}

func normalizeArchiveTimestamp(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return raw
}
