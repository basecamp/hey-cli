package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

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
		if err := upgraded.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&ver); err != nil || ver != CurrentSchemaVersion {
			t.Fatalf("user_version = %d err=%v, want %d", ver, err, CurrentSchemaVersion)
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
		if err := upgraded.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&ver); err != nil || ver != CurrentSchemaVersion {
			t.Fatalf("user_version = %d err=%v, want %d", ver, err, CurrentSchemaVersion)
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

// A store the sync-only build created at v6 has no outbox; opening it adds one.
func TestV6StoreWithoutOutboxGainsIt(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "mail.db")
	s, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP INDEX idx_pending_mutations_status`,
		`DROP TABLE pending_mutations`,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	_ = s.Close()

	reopened, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	if n, err := reopened.ActiveOutboxCount(ctx); err != nil || n != 0 {
		t.Fatalf("expected an empty outbox after reopening, got %d, err=%v", n, err)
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
	if _, err := s.db.ExecContext(ctx, `UPDATE meta SET value = '7' WHERE key = 'schema_version'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `PRAGMA user_version = 7`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	reopened, err := Open(ctx, Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("reopen v7 DB without bubble_up_at: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	imbox, ok, err := reopened.BoxByID(ctx, 11)
	if err != nil || !ok || !imbox.FullySynced {
		t.Fatalf("v7->v8 upgrade should not reset imbox sync state: ok=%v err=%v box=%+v", ok, err, imbox)
	}

	if err := reopened.ScheduleBubble(ctx, []int64{201}, "2026-12-10T08:00:00Z"); err != nil {
		t.Fatal(err)
	}
	p, ok, err := reopened.PostingByID(ctx, 201)
	if err != nil || !ok || p.BoxKind != "bubblebox" || p.BubbledUp || !p.Seen || p.BubbleUpSurprise || p.Bundled || p.BubbleUpAt != "2026-12-10T08:00:00Z" {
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
}
