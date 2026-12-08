package store

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func gzipNDJSON(t *testing.T, lines []any) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	for _, line := range lines {
		b, err := json.Marshal(line)
		if err != nil {
			t.Fatalf("marshal line: %v", err)
		}
		b = append(b, '\n')
		if _, err := gz.Write(b); err != nil {
			t.Fatalf("gzip write: %v", err)
		}
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func TestV4AndV5AndMailStoreToV6MigrationPreservesData(t *testing.T) {
	ctx := t.Context()

	t.Run("v4_to_v6_non_destructive", func(t *testing.T) {
		s := openTestStore(t) //nolint:contextcheck // openTestStore uses t.Context() internally
		if err := s.UpsertBoxes(ctx, []BoxRecord{{ID: 11, AccountID: 1, Kind: "imbox", Name: "Imbox"}}); err != nil {
			t.Fatal(err)
		}
		if err := s.CommitBoxPage(ctx, BoxPageCommit{
			BoxID: 11,
			Postings: []PostingRecord{
				{ID: 1001, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 5001, Kind: "topic", Subject: "Keep v4 posting", ActiveAt: "2026-12-06T10:00:00Z", EntryCount: 1},
			},
			FullySynced: true,
		}); err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`DROP TABLE pending_mutations`,
			`DROP TABLE contacts`,
			`DROP TABLE posting_folders`,
			`DROP TABLE folders`,
			`UPDATE meta SET value = '4' WHERE key = 'schema_version'`,
			`PRAGMA user_version = 4`,
		} {
			if _, err := s.db.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("simulate v4 (%s): %v", stmt, err)
			}
		}
		_ = s.Close()

		upgraded, err := Open(ctx, Options{DBPath: s.Path()})
		if err != nil {
			t.Fatalf("reopen v4 DB: %v", err)
		}
		defer func() { _ = upgraded.Close() }()

		var ver int
		if err := upgraded.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&ver); err != nil || ver != 6 {
			t.Fatalf("user_version = %d err=%v, want 6", ver, err)
		}
		p, ok, err := upgraded.PostingByTopicID(ctx, 5001)
		if err != nil || !ok || p.Subject != "Keep v4 posting" {
			t.Fatalf("posting lost during v4->v6 upgrade: ok=%v err=%v p=%+v", ok, err, p)
		}
	})

	t.Run("v5_with_extra_columns_to_v6_non_destructive", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "hey", "mail.db")
		// Simulate ~/.local/share/hey/mail.db v5 layout with extra columns & contacts.
		s, err := Open(ctx, Options{DBPath: dbPath})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertBoxes(ctx, []BoxRecord{{ID: 11, AccountID: 1, Kind: "imbox", Name: "Imbox"}}); err != nil {
			t.Fatal(err)
		}
		if err := s.CommitBoxPage(ctx, BoxPageCommit{
			BoxID: 11,
			Postings: []PostingRecord{
				{ID: 2001, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 6001, Kind: "topic", Subject: "Keep v5 posting", ActiveAt: "2026-12-06T10:00:00Z", EntryCount: 1},
			},
			FullySynced: true,
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertContacts(ctx, []ContactRecord{{ID: 301, Name: "Sender One", EmailAddress: "sender@example.com"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE postings SET posting_json = '{"id":2001}', muted = 1, updated_at = '2026-12-06T10:00:00Z' WHERE id = 2001`); err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`DROP TABLE pending_mutations`,
			`UPDATE meta SET value = '5' WHERE key = 'schema_version'`,
			`PRAGMA user_version = 5`,
		} {
			if _, err := s.db.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("simulate v5 (%s): %v", stmt, err)
			}
		}
		_ = s.Close()

		upgraded, err := Open(ctx, Options{DBPath: dbPath})
		if err != nil {
			t.Fatalf("reopen v5 DB: %v", err)
		}
		defer func() { _ = upgraded.Close() }()

		var ver int
		if err := upgraded.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&ver); err != nil || ver != 6 {
			t.Fatalf("user_version = %d err=%v, want 6", ver, err)
		}
		p, ok, err := upgraded.PostingByTopicID(ctx, 6001)
		if err != nil || !ok || p.Subject != "Keep v5 posting" {
			t.Fatalf("posting lost during v5->v6 upgrade: ok=%v err=%v p=%+v", ok, err, p)
		}
		var pj string
		var muted int
		if err := upgraded.db.QueryRowContext(ctx, `SELECT posting_json, muted FROM postings WHERE id = 2001`).Scan(&pj, &muted); err != nil || pj != `{"id":2001}` || muted != 1 {
			t.Fatalf("extra v5 columns clobbered: pj=%q muted=%d err=%v", pj, muted, err)
		}
		c, cOK, err := upgraded.ContactByID(ctx, 301)
		if err != nil || !cOK || c.EmailAddress != "sender@example.com" {
			t.Fatalf("contact lost during v5->v6 upgrade: ok=%v err=%v c=%+v", cOK, err, c)
		}
		// Ensure pending_mutations & idx_pending_mutations_status exist.
		var idxName string
		if err := upgraded.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name='idx_pending_mutations_status'`).Scan(&idxName); err != nil {
			t.Fatalf("missing idx_pending_mutations_status: %v", err)
		}
	})

	t.Run("mailstore_compatible_user_version_0_non_destructive", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "mailstore.db")
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
			`CREATE TABLE boxes (id INTEGER PRIMARY KEY, account_id INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL, name TEXT NOT NULL, next_history_url TEXT NOT NULL DEFAULT '', next_incremental_url TEXT NOT NULL DEFAULT '', fully_synced INTEGER NOT NULL DEFAULT 0, synced_at TEXT NOT NULL DEFAULT '')`,
			`CREATE TABLE postings (id INTEGER PRIMARY KEY, account_id INTEGER NOT NULL DEFAULT 0, box_id INTEGER NOT NULL DEFAULT 0, box_kind TEXT NOT NULL, topic_id INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL DEFAULT 'topic', subject TEXT NOT NULL DEFAULT '', summary TEXT NOT NULL DEFAULT '', sender_name TEXT NOT NULL DEFAULT '', sender_email TEXT NOT NULL DEFAULT '', sender_avatar_url TEXT NOT NULL DEFAULT '', sender_avatar_color TEXT NOT NULL DEFAULT '', sender_avatar_path TEXT NOT NULL DEFAULT '', seen INTEGER NOT NULL DEFAULT 0, bubbled_up INTEGER NOT NULL DEFAULT 0, active_at TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL DEFAULT '', entry_count INTEGER NOT NULL DEFAULT 1, has_attachments INTEGER NOT NULL DEFAULT 0, blocked_trackers INTEGER NOT NULL DEFAULT 0, app_url TEXT NOT NULL DEFAULT '', hydrated INTEGER NOT NULL DEFAULT 0)`,
			`CREATE TABLE entries (id INTEGER PRIMARY KEY, topic_id INTEGER NOT NULL, account_id INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL DEFAULT 'message', sender_name TEXT NOT NULL DEFAULT '', sender_email TEXT NOT NULL DEFAULT '', sender_avatar_url TEXT NOT NULL DEFAULT '', sender_avatar_color TEXT NOT NULL DEFAULT '', sender_avatar_path TEXT NOT NULL DEFAULT '', to_list TEXT NOT NULL DEFAULT '', cc_list TEXT NOT NULL DEFAULT '', subject TEXT NOT NULL DEFAULT '', body_html TEXT NOT NULL DEFAULT '', body_text TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL DEFAULT '', has_body INTEGER NOT NULL DEFAULT 0)`,
			`CREATE TABLE clearances (id INTEGER PRIMARY KEY, account_id INTEGER NOT NULL DEFAULT 0, topic_id INTEGER NOT NULL DEFAULT 0, sender_name TEXT NOT NULL DEFAULT '', sender_email TEXT NOT NULL DEFAULT '', sender_avatar_url TEXT NOT NULL DEFAULT '', sender_avatar_color TEXT NOT NULL DEFAULT '', sender_avatar_path TEXT NOT NULL DEFAULT '', subject TEXT NOT NULL DEFAULT '', summary TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL DEFAULT '')`,
			`INSERT INTO postings(id, box_id, box_kind, topic_id, subject) VALUES(99, 1, 'imbox', 990, 'MailStore fixture')`,
		} {
			if _, execErr := raw.ExecContext(ctx, stmt); execErr != nil {
				t.Fatalf("seed MailStore DB (%s): %v", stmt, execErr)
			}
		}
		_ = raw.Close()

		upgraded, err := Open(ctx, Options{DBPath: dbPath})
		if err != nil {
			t.Fatalf("Open MailStore DB: %v", err)
		}
		defer func() { _ = upgraded.Close() }()

		p, ok, err := upgraded.PostingByTopicID(ctx, 990)
		if err != nil || !ok || p.Subject != "MailStore fixture" {
			t.Fatalf("MailStore fixture posting dropped: ok=%v err=%v p=%+v", ok, err, p)
		}
	})
}

func TestFolderCRUDAndImportArchiveNonDestructiveMergeAndBulkFTS(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	if err := s.UpsertBoxes(ctx, []BoxRecord{{ID: 11, AccountID: 1001, Kind: "imbox", Name: "Imbox"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceFolders(ctx, []FolderRecord{{ID: 99, Name: "VIP"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitPostingsWithFolders(ctx, []PostingRecord{
		{
			ID: 1001, AccountID: 1001, BoxID: 11, BoxKind: "imbox", TopicID: 5001,
			Kind: "topic", Subject: "Fresh Phase 1 subject", Summary: "Fresh summary",
			SenderName: "Linus", SenderEmail: "linus@example.com",
			Seen: true, BubbledUp: false, ActiveAt: "2026-12-06T12:00:00Z", EntryCount: 2, Hydrated: true,
		},
	}, map[int64][]int64{1001: {99}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveTopicEntries(ctx, 5001, []EntryRecord{
		{ID: 7001, TopicID: 5001, AccountID: 1001, Kind: "message", Subject: "Fresh Phase 1 subject", BodyHTML: "<p>Fresher local body</p>", BodyText: "Fresher local body", HasBody: true},
		{ID: 7002, TopicID: 5001, AccountID: 1001, Kind: "message", Subject: "Fresh Phase 1 subject", HasBody: false},
	}, false); err != nil {
		t.Fatal(err)
	}

	archiveData := gzipNDJSON(t, []any{
		map[string]any{"t": "header", "v": 1, "server_time": "2026-12-06T12:05:00.000Z", "changes_since": "2026-12-06T12:04:30.000Z", "changes_version": 1},
		map[string]any{"t": "box", "id": 11, "account_id": 1001, "kind": "imbox", "name": "Stale Imbox Name"},
		map[string]any{"t": "box", "id": 12, "account_id": 1001, "kind": "trailbox", "name": "Paper Trail"},
		map[string]any{"t": "folder", "id": 99, "name": "Stale VIP"},
		map[string]any{"t": "folder", "id": 10, "name": "Receipts", "created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z"},
		map[string]any{
			"t": "clearance", "id": 901, "account_id": 1001, "created_at": "2026-12-05T11:00:00Z",
			"petitioner":        map[string]any{"id": 301, "name": "Margaret", "email_address": "margaret@example.org"},
			"most_recent_entry": map[string]any{"id": 601, "topic_id": 5099, "subject": "Orbit", "summary": "Hello"},
		},
		map[string]any{
			"t": "posting", "id": 1001, "account_id": 1001, "box_id": 11, "box_kind": "imbox", "topic_id": 5001,
			"kind": "topic", "name": "Stale archive subject", "summary": "Stale", "seen": false, "bubbled_up": true,
			"active_at": "2026-12-05T12:00:00Z", "created_at": "2026-12-05T12:00:00Z", "visible_entry_count": 1,
			"folder_ids": []int{10},
			"creator":    map[string]any{"id": 201, "name": "Linus", "email_address": "linus@example.com"},
		},
		map[string]any{
			"t": "posting", "id": 1002, "account_id": 1001, "box_id": 12, "box_kind": "trailbox", "topic_id": 5002,
			"kind": "topic", "name": "Flight invoice", "summary": "Receipt attached", "seen": true,
			"active_at": "2026-11-01T09:00:00Z", "created_at": "2026-11-01T09:00:00Z", "visible_entry_count": 1,
			"folder_ids": []int{10},
			"creator":    map[string]any{"id": 202, "name": "Nordic Air", "email_address": "billing@nordicair.test"},
		},
		map[string]any{
			"t": "entry", "id": 7001, "topic_id": 5001, "account_id": 1001, "kind": "message",
			"subject": "Stale", "content": "<p>Stale archive body</p>", "created_at": "2026-12-05T12:00:00Z",
		},
		map[string]any{
			"t": "entry", "id": 7002, "topic_id": 5001, "account_id": 1001, "kind": "message",
			"subject": "Fresh Phase 1 subject", "content": "<p>Backfilled <strong>quantum</strong> attachment note</p>", "created_at": "2026-12-06T11:00:00Z",
		},
		map[string]any{
			"t": "entry", "id": 7003, "topic_id": 5002, "account_id": 1001, "kind": "message",
			"subject": "Flight invoice", "content": "<p>Confirmation code <b>CPH9988</b> for Copenhagen trip.</p>",
			"created_at": "2026-11-01T09:00:00Z",
			"creator":    map[string]any{"id": 202, "name": "Nordic Air", "email_address": "billing@nordicair.test"},
			"addressed":  map[string]any{"directly": []any{map[string]any{"name": "Ada", "email_address": "ada@example.com"}}},
		},
		map[string]any{"t": "footer", "posting_count": 2, "entry_count": 3},
	})

	res, err := s.ImportArchive(ctx, bytes.NewReader(archiveData))
	if err != nil {
		t.Fatalf("ImportArchive: %v", err)
	}
	if res.Postings != 2 || res.Entries != 3 || res.ChangesSince != "2026-12-06T12:04:30.000Z" || res.ChangesVersion != 1 {
		t.Fatalf("unexpected ImportArchive result: %+v", res)
	}

	p1, ok, _ := s.PostingByTopicID(ctx, 5001)
	if !ok || !p1.Seen || p1.BubbledUp || p1.Subject != "Fresh Phase 1 subject" {
		t.Fatalf("posting 1001 was clobbered: %+v", p1)
	}
	f1, _ := s.PostingFolderIDs(ctx, 1001)
	if len(f1) != 1 || f1[0] != 99 {
		t.Fatalf("posting 1001 folders = %v, want [99]", f1)
	}

	p2, ok, _ := s.PostingByTopicID(ctx, 5002)
	if !ok || !p2.Hydrated || p2.BoxKind != "trailbox" {
		t.Fatalf("posting 1002 = ok=%v %+v", ok, p2)
	}
	f2, _ := s.PostingFolderIDs(ctx, 1002)
	if len(f2) != 1 || f2[0] != 10 {
		t.Fatalf("posting 1002 folders = %v, want [10]", f2)
	}

	var body7001, body7002, to7003 string
	_ = s.db.QueryRowContext(ctx, `SELECT body_text FROM entries WHERE id = 7001`).Scan(&body7001)
	_ = s.db.QueryRowContext(ctx, `SELECT body_text FROM entries WHERE id = 7002`).Scan(&body7002)
	_ = s.db.QueryRowContext(ctx, `SELECT to_list FROM entries WHERE id = 7003`).Scan(&to7003)
	if body7001 != "Fresher local body" || !strings.Contains(body7002, "quantum") || to7003 != "Ada <ada@example.com>" {
		t.Fatalf("entry merge mismatch: 7001=%q 7002=%q to=%q", body7001, body7002, to7003)
	}

	var matchedTopic int64
	if err := s.db.QueryRowContext(ctx, `SELECT topic_id FROM mail_fts WHERE mail_fts MATCH 'CPH9988'`).Scan(&matchedTopic); err != nil || matchedTopic != 5002 {
		t.Fatalf("FTS5 search for CPH9988: topic=%d err=%v, want 5002", matchedTopic, err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT topic_id FROM mail_fts WHERE mail_fts MATCH 'quantum'`).Scan(&matchedTopic); err != nil || matchedTopic != 5001 {
		t.Fatalf("FTS5 search for backfilled quantum: topic=%d err=%v, want 5001", matchedTopic, err)
	}
}

func TestImportArchiveRejectsTruncatedAndCorruptStreams(t *testing.T) {
	cases := []struct {
		name string
		data func(t *testing.T) []byte
	}{
		{
			name: "missing footer",
			data: func(t *testing.T) []byte {
				return gzipNDJSON(t, []any{
					map[string]any{"t": "header", "v": 1, "changes_since": "2026-12-06T12:00:00Z", "changes_version": 1},
					map[string]any{"t": "posting", "id": 1001, "box_id": 11, "box_kind": "imbox", "topic_id": 5001, "name": "Partial"},
				})
			},
		},
		{
			name: "count mismatch in footer",
			data: func(t *testing.T) []byte {
				return gzipNDJSON(t, []any{
					map[string]any{"t": "header", "v": 1, "changes_since": "2026-12-06T12:00:00Z", "changes_version": 1},
					map[string]any{"t": "posting", "id": 1001, "box_id": 11, "box_kind": "imbox", "topic_id": 5001, "name": "Partial"},
					map[string]any{"t": "footer", "posting_count": 5, "entry_count": 0},
				})
			},
		},
		{
			name: "truncated gzip trailer",
			data: func(t *testing.T) []byte {
				full := gzipNDJSON(t, []any{
					map[string]any{"t": "header", "v": 1, "changes_since": "2026-12-06T12:00:00Z", "changes_version": 1},
					map[string]any{"t": "footer", "posting_count": 0, "entry_count": 0},
				})
				return full[:len(full)-4]
			},
		},
		{
			name: "unsupported archive version",
			data: func(t *testing.T) []byte {
				return gzipNDJSON(t, []any{
					map[string]any{"t": "header", "v": 99, "changes_since": "2026-12-06T12:00:00Z"},
					map[string]any{"t": "footer", "posting_count": 0, "entry_count": 0},
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			subCtx := t.Context()
			s := openTestStore(t)
			if _, err := s.ImportArchive(subCtx, bytes.NewReader(tc.data(t))); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			var count int
			_ = s.db.QueryRowContext(subCtx, `SELECT COUNT(*) FROM postings`).Scan(&count)
			if count != 0 {
				t.Fatalf("expected atomic rollback (0 postings), got %d", count)
			}
		})
	}
}

func TestBubbleUpAtMigrationAndPersistence(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "mail.db")
	s, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertBoxes(ctx, []BoxRecord{
		{ID: 11, AccountID: 1, Kind: "imbox", Name: "Imbox", FullySynced: true, FeedSince: "2026-12-08T10:00:00Z"},
		{ID: 16, AccountID: 1, Kind: "bubblebox", Name: "Bubble Up", FullySynced: true, FeedSince: "2026-12-08T10:00:00Z"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE boxes SET fully_synced = 1, feed_since = '2026-12-08T10:00:00Z'`); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitBoxPage(ctx, BoxPageCommit{
		BoxID: 16,
		Postings: []PostingRecord{
			{ID: 201, AccountID: 1, BoxID: 16, BoxKind: "bubblebox", TopicID: 601, Kind: "topic", Subject: "Follow up", ActiveAt: "2026-12-07T10:00:00Z", BubbleUpAt: "2026-12-09T08:00:00Z", EntryCount: 1},
		},
		FullySynced: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE postings DROP COLUMN bubble_up_at`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE postings DROP COLUMN bubble_up_surprise`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	reopened, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("reopen v6 DB without bubble_up_at: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	if err := reopened.ScheduleBubble(ctx, []int64{201}, "2026-12-10T08:00:00Z"); err != nil {
		t.Fatal(err)
	}
	p, ok, err := reopened.PostingByID(ctx, 201)
	if err != nil || !ok || p.BoxKind != "bubblebox" || p.BubbledUp || !p.Seen || p.BubbleUpSurprise || p.BubbleUpAt != "2026-12-10T08:00:00Z" {
		t.Fatalf("after ScheduleBubble: ok=%v err=%v p=%+v", ok, err, p)
	}

	if err := reopened.SetBubble(ctx, []int64{201}, true); err != nil {
		t.Fatal(err)
	}
	p, ok, err = reopened.PostingByID(ctx, 201)
	if err != nil || !ok || p.BoxKind != "imbox" || !p.BubbledUp || p.BubbleUpAt != "" || p.BubbleUpSurprise {
		t.Fatalf("after SetBubble(true): ok=%v err=%v p=%+v", ok, err, p)
	}

	if err := reopened.ScheduleBubble(ctx, []int64{201}, "2026-12-11T08:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if err := reopened.MovePostings(ctx, []int64{201}, 11, "imbox"); err != nil {
		t.Fatal(err)
	}
	p, ok, err = reopened.PostingByID(ctx, 201)
	if err != nil || !ok || p.BoxKind != "imbox" || p.BubbleUpAt != "" || p.BubbleUpSurprise {
		t.Fatalf("after MovePostings out of bubblebox: ok=%v err=%v p=%+v", ok, err, p)
	}

	archiveData := gzipNDJSON(t, []any{
		map[string]any{"t": "header", "v": 1, "server_time": "2026-12-08T12:00:00Z", "changes_since": "2026-12-08T12:00:00Z", "changes_version": 1},
		map[string]any{
			"t": "posting", "id": 301, "account_id": 1, "box_id": 16, "box_kind": "bubblebox", "topic_id": 701,
			"kind": "topic", "name": "Nested schedule", "active_at": "2026-12-07T09:00:00Z", "created_at": "2026-12-07T09:00:00Z",
			"bubble_up_schedule": map[string]any{"bubble_up_at": "2026-12-12T08:00:00Z", "surprise_me": true},
		},
		map[string]any{
			"t": "posting", "id": 302, "account_id": 1, "box_id": 16, "box_kind": "bubblebox", "topic_id": 702,
			"kind": "topic", "name": "Flat schedule", "active_at": "2026-12-07T09:00:00Z", "created_at": "2026-12-07T09:00:00Z",
			"bubble_up_at": "2026-12-13T08:00:00Z",
		},
		map[string]any{"t": "footer", "posting_count": 2, "entry_count": 0},
	})
	if _, err := reopened.ImportArchive(ctx, bytes.NewReader(archiveData)); err != nil {
		t.Fatalf("ImportArchive: %v", err)
	}
	p301, ok, err := reopened.PostingByID(ctx, 301)
	if err != nil || !ok || p301.BubbleUpAt != "2026-12-12T08:00:00Z" || !p301.BubbleUpSurprise {
		t.Fatalf("archive nested bubble_up_at: ok=%v err=%v p=%+v", ok, err, p301)
	}
	p302, ok, err := reopened.PostingByID(ctx, 302)
	if err != nil || !ok || p302.BubbleUpAt != "2026-12-13T08:00:00Z" || p302.BubbleUpSurprise {
		t.Fatalf("archive flat bubble_up_at: ok=%v err=%v p=%+v", ok, err, p302)
	}
}
