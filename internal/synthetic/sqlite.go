package synthetic

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/basecamp/hey-cli/internal/store"
)

// ExportSQLite generates a deterministic synthetic dataset according to cfg
// and writes it to dbPath using store schema v6 (with FTS5 and SVG avatars).
func ExportSQLite(dbPath string, cfg Config) (*Stats, error) {
	return ExportSQLiteContext(context.Background(), dbPath, cfg)
}

// ExportSQLiteContext is the context-aware variant of ExportSQLite.
func ExportSQLiteContext(ctx context.Context, dbPath string, cfg Config) (*Stats, error) {
	cfg = cfg.withDefaults()
	ds, err := Generate(cfg)
	if err != nil {
		return nil, err
	}
	if err := ExportDatasetSQLite(ctx, ds, dbPath, cfg.AvatarsDir); err != nil {
		return nil, err
	}
	st := ds.Stats
	return &st, nil
}

// ExportDatasetSQLite writes a pre-generated Dataset into dbPath using M1's
// internal/store schema v6, populating all tables, FTS5 index, and SVG avatars.
func ExportDatasetSQLite(ctx context.Context, ds *Dataset, dbPath, avatarsDir string) error {
	if ds == nil {
		return fmt.Errorf("dataset is nil")
	}
	started := time.Now()

	// Remove any stale DB/WAL/SHM at dbPath before creating a fresh deterministic export.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(dbPath + suffix)
	}

	s, err := store.Open(ctx, store.Options{
		DBPath:     dbPath,
		AvatarsDir: avatarsDir,
	})
	if err != nil {
		return fmt.Errorf("open synthetic store: %w", err)
	}
	defer func() { _ = s.Close() }()

	if err := writeSyntheticAvatars(ctx, ds, s.AvatarsDir()); err != nil {
		return fmt.Errorf("write synthetic avatars: %w", err)
	}

	if err := s.BindIdentity(ctx, ds.Config.BaseURL, ds.Config.UserID, map[string]string{
		"user_name":         ds.User.Name,
		"user_email":        ds.User.EmailAddress,
		"user_avatar_url":   ds.User.AvatarURL,
		"user_avatar_color": ds.User.AvatarBackgroundColor,
		"user_initials":     ds.User.Initials,
		"user_avatar_path":  ds.User.AvatarPath,
	}); err != nil {
		return fmt.Errorf("bind synthetic identity: %w", err)
	}

	changesSince := ds.WindowEnd.Add(-30 * time.Second).Format("2006-01-02T15:04:05.000Z")

	// Render entry bodies in parallel before opening the single SQLite write tx
	// so the transaction itself streams straight through without CPU bottlenecks.
	workers := max(runtime.GOMAXPROCS(0), 1)
	type renderedEntry struct {
		html string
		text string
	}
	rendered := make([]renderedEntry, len(ds.Entries))
	var wg sync.WaitGroup
	jobs := make(chan int, 256)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				em := ds.Entries[idx]
				h, t := em.Record.BodyHTML, em.Record.BodyText
				if h == "" || t == "" {
					h, t = RenderEntryContent(em)
				}
				rendered[idx] = renderedEntry{html: h, text: t}
			}
		}()
	}
	for i := range ds.Entries {
		if ctx.Err() != nil {
			close(jobs)
			wg.Wait()
			return ctx.Err()
		}
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	// Accumulate accurate rendered byte stats.
	var textSum, htmlSum int64
	var maxHTML int
	for i := range rendered {
		tl := len(rendered[i].text)
		hl := len(rendered[i].html)
		textSum += int64(tl)
		htmlSum += int64(hl)
		if hl > maxHTML {
			maxHTML = hl
		}
	}
	if len(rendered) > 0 {
		ds.Stats.AvgBodyTextBytes = float64(textSum) / float64(len(rendered))
		ds.Stats.AvgBodyHTMLBytes = float64(htmlSum) / float64(len(rendered))
		ds.Stats.MaxBodyHTMLBytes = maxHTML
	}

	if err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		boxStmt, err := tx.PrepareContext(ctx, `
			INSERT OR REPLACE INTO boxes(
				id, account_id, kind, name, next_history_url, next_incremental_url,
				feed_since, feed_version, sync_gen, fully_synced, synced_at
			) VALUES(?, ?, ?, ?, '', '', ?, ?, 1, 1, ?)
		`)
		if err != nil {
			return err
		}
		defer func() { _ = boxStmt.Close() }()
		for _, b := range ds.Boxes {
			if _, execErr := boxStmt.ExecContext(ctx, b.ID, b.AccountID, b.Kind, b.Name, b.FeedSince, b.FeedVersion, b.SyncedAt); execErr != nil {
				return fmt.Errorf("insert box %d: %w", b.ID, execErr)
			}
		}

		folderStmt, err := tx.PrepareContext(ctx, `
			INSERT OR REPLACE INTO folders(id, name, created_at, updated_at) VALUES(?, ?, ?, ?)
		`)
		if err != nil {
			return err
		}
		defer func() { _ = folderStmt.Close() }()
		for _, f := range ds.Folders {
			if _, execErr := folderStmt.ExecContext(ctx, f.ID, f.Name, f.CreatedAt, f.UpdatedAt); execErr != nil {
				return fmt.Errorf("insert folder %d: %w", f.ID, execErr)
			}
		}

		contactStmt, err := tx.PrepareContext(ctx, `
			INSERT OR REPLACE INTO contacts(
				id, account_id, name, email_address, avatar_url,
				avatar_background_color, initials, avatar_path, avatar_fetched_at, updated_at
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`)
		if err != nil {
			return err
		}
		defer func() { _ = contactStmt.Close() }()
		for _, c := range ds.Contacts {
			if _, execErr := contactStmt.ExecContext(ctx,
				c.ID, c.AccountID, c.Name, c.EmailAddress, c.AvatarURL,
				c.AvatarBackgroundColor, c.Initials, c.AvatarPath, c.UpdatedAt, c.UpdatedAt,
			); execErr != nil {
				return fmt.Errorf("insert contact %d: %w", c.ID, execErr)
			}
		}

		clearanceStmt, err := tx.PrepareContext(ctx, `
			INSERT OR REPLACE INTO clearances(
				id, account_id, topic_id, sender_name, sender_email,
				sender_avatar_url, sender_avatar_color, sender_avatar_path,
				subject, summary, created_at, sender_contact_id
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`)
		if err != nil {
			return err
		}
		defer func() { _ = clearanceStmt.Close() }()
		for _, cm := range ds.Clearances {
			c := cm.Record
			if _, execErr := clearanceStmt.ExecContext(ctx,
				c.ID, c.AccountID, c.TopicID, c.SenderName, c.SenderEmail,
				c.SenderAvatarURL, c.SenderAvatarColor, c.SenderAvatarPath,
				c.Subject, c.Summary, c.CreatedAt, c.SenderContactID,
			); execErr != nil {
				return fmt.Errorf("insert clearance %d: %w", c.ID, execErr)
			}
		}

		postingStmt, err := tx.PrepareContext(ctx, `
			INSERT OR REPLACE INTO postings(
				id, account_id, box_id, box_kind, topic_id, kind, subject, summary,
				sender_name, sender_email, sender_contact_id, sender_avatar_url,
				sender_avatar_color, sender_avatar_path, seen, bubbled_up, bubble_up_at, bubble_up_surprise, active_at,
				created_at, entry_count, has_attachments, blocked_trackers, app_url,
				hydrated, resync_gen, posting_json, muted, updated_at
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)
		`)
		if err != nil {
			return err
		}
		defer func() { _ = postingStmt.Close() }()

		pfStmt, err := tx.PrepareContext(ctx, `
			INSERT OR IGNORE INTO posting_folders(posting_id, folder_id) VALUES(?, ?)
		`)
		if err != nil {
			return err
		}
		defer func() { _ = pfStmt.Close() }()

		for _, p := range ds.Postings {
			fids := ds.PostingFolders[p.ID]
			postingJSON := ""
			if len(fids) > 0 {
				type folderObj struct {
					ID   int64  `json:"id"`
					Name string `json:"name"`
				}
				fObjs := make([]folderObj, 0, len(fids))
				for _, fid := range fids {
					if f, ok := ds.FolderByID[fid]; ok {
						fObjs = append(fObjs, folderObj{ID: f.ID, Name: f.Name})
					}
				}
				if b, mErr := json.Marshal(map[string]any{"folders": fObjs}); mErr == nil {
					postingJSON = string(b)
				}
			}
			mutedInt := 0
			if ds.MutedPostingIDs[p.ID] {
				mutedInt = 1
			}
			hydratedInt := 0
			if p.Hydrated {
				hydratedInt = 1
			}
			if _, execErr := postingStmt.ExecContext(ctx,
				p.ID, p.AccountID, p.BoxID, p.BoxKind, p.TopicID, p.Kind, p.Subject, p.Summary,
				p.SenderName, p.SenderEmail, p.SenderContactID, p.SenderAvatarURL,
				p.SenderAvatarColor, p.SenderAvatarPath, boolInt(p.Seen), boolInt(p.BubbledUp), p.BubbleUpAt, boolInt(p.BubbleUpSurprise),
				p.ActiveAt, p.CreatedAt, p.EntryCount, boolInt(p.HasAttachments),
				boolInt(p.BlockedTrackers), p.AppURL, hydratedInt, postingJSON, mutedInt, p.ActiveAt,
			); execErr != nil {
				return fmt.Errorf("insert posting %d: %w", p.ID, execErr)
			}
			for _, fid := range fids {
				if _, pfErr := pfStmt.ExecContext(ctx, p.ID, fid); pfErr != nil {
					return fmt.Errorf("insert posting_folder (%d,%d): %w", p.ID, fid, pfErr)
				}
			}
		}

		entryStmt, err := tx.PrepareContext(ctx, `
			INSERT OR REPLACE INTO entries(
				id, topic_id, account_id, kind, sender_name, sender_email,
				sender_avatar_url, sender_avatar_color, sender_avatar_path,
				to_list, cc_list, subject, body_html, body_text, created_at, has_body
			) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
		`)
		if err != nil {
			return err
		}
		defer func() { _ = entryStmt.Close() }()

		for i, em := range ds.Entries {
			e := em.Record
			if _, execErr := entryStmt.ExecContext(ctx,
				e.ID, e.TopicID, e.AccountID, e.Kind, e.SenderName, e.SenderEmail,
				e.SenderAvatarURL, e.SenderAvatarColor, e.SenderAvatarPath,
				e.ToList, e.CCList, e.Subject, rendered[i].html, rendered[i].text, e.CreatedAt,
			); execErr != nil {
				return fmt.Errorf("insert entry %d: %w", e.ID, execErr)
			}
		}

		// Bulk populate mail_fts in one SQL pass, matching store/archive_import.go.
		if _, err := tx.ExecContext(ctx, `DELETE FROM mail_fts`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO mail_fts(rowid, topic_id, subject, sender, summary, body)
			WITH topic_meta AS (
				SELECT p.topic_id,
				       MAX(p.subject) AS p_subject,
				       MAX(p.sender_name) AS p_sender_name,
				       MAX(p.sender_email) AS p_sender_email,
				       MAX(p.summary) AS p_summary
				FROM postings p
				WHERE p.topic_id > 0
				GROUP BY p.topic_id
			),
			entry_agg AS (
				SELECT e.topic_id,
				       MIN(CASE WHEN e.subject <> '' THEN e.subject END) AS e_subject,
				       GROUP_CONCAT(NULLIF(TRIM(e.sender_name || ' ' || e.sender_email), ''), ' ') AS e_senders,
				       GROUP_CONCAT(CASE WHEN e.body_text <> '' THEN e.body_text END, char(10)) AS e_body
				FROM entries e
				WHERE e.topic_id IN (SELECT topic_id FROM topic_meta)
				GROUP BY e.topic_id
			)
			SELECT m.topic_id,
			       m.topic_id,
			       CASE WHEN m.p_subject <> '' THEN m.p_subject ELSE COALESCE(a.e_subject, '') END,
			       TRIM(COALESCE(m.p_sender_name, '') || ' ' || COALESCE(m.p_sender_email, '') || ' ' || COALESCE(a.e_senders, '')),
			       COALESCE(m.p_summary, ''),
			       COALESCE(a.e_body, '')
			FROM topic_meta m
			LEFT JOIN entry_agg a ON a.topic_id = m.topic_id
		`); err != nil {
			return fmt.Errorf("populate mail_fts: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO mail_fts(mail_fts) VALUES('optimize')`); err != nil {
			return fmt.Errorf("optimize mail_fts: %w", err)
		}

		for k, v := range map[string]string{
			"archive_imported":        "1",
			"archive_changes_version": "1",
			"sync_changes_since":      changesSince,
			"sync_changes_version":    "1",
			"synthetic_seed":          fmt.Sprintf("%d", ds.Config.Seed),
		} {
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES(?, ?)`, k, v); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	ds.Stats.ExportDurationMs = time.Since(started).Milliseconds()
	return nil
}

func writeSyntheticAvatars(ctx context.Context, ds *Dataset, avatarsDir string) error {
	if avatarsDir == "" {
		return nil
	}
	if err := os.MkdirAll(avatarsDir, 0o700); err != nil {
		return err
	}

	written := make(map[string]bool)
	writeOne := func(c store.ContactRecord) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if c.AvatarPath == "" || written[c.AvatarPath] {
			return nil
		}
		written[c.AvatarPath] = true
		dst := filepath.Join(avatarsDir, c.AvatarPath)
		svg := RenderAvatarSVG(c.Initials, c.AvatarBackgroundColor, c.ID)
		return os.WriteFile(dst, []byte(svg), 0o600)
	}

	if err := writeOne(ds.User); err != nil {
		return err
	}
	for _, p := range ds.Postings {
		if p.SenderAvatarPath == "" || written[p.SenderAvatarPath] {
			continue
		}
		if c, ok := ds.ContactByID[p.SenderContactID]; ok {
			if err := writeOne(c); err != nil {
				return err
			}
		}
	}
	for _, cm := range ds.Clearances {
		if err := writeOne(cm.Petitioner); err != nil {
			return err
		}
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
