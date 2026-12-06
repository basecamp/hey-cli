package store

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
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

func TestV4ToV5MigrationPreservesDataAndLabelHelpers(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	// Seed data, then simulate a pre-v5 (v4) DB without folders/posting_folders.
	if err := s.UpsertBoxes(ctx, []BoxRecord{{ID: 11, AccountID: 1, Kind: "imbox", Name: "Imbox"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitBoxPage(ctx, BoxPageCommit{
		BoxID: 11,
		Postings: []PostingRecord{
			{ID: 1001, AccountID: 1, BoxID: 11, BoxKind: "imbox", TopicID: 5001, Kind: "topic", Subject: "Keep me", ActiveAt: "2026-12-06T10:00:00Z", EntryCount: 1},
		},
		FullySynced: true,
	}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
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

	// Reopening must upgrade v4 -> v5 in-place without losing posting 1001.
	upgraded, err := Open(ctx, Options{DBPath: s.Path()})
	if err != nil {
		t.Fatalf("reopen v4 DB: %v", err)
	}
	defer func() { _ = upgraded.Close() }()

	var ver int
	if err := upgraded.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&ver); err != nil || ver != 5 {
		t.Fatalf("user_version = %d err=%v, want 5", ver, err)
	}
	p, ok, err := upgraded.PostingByTopicID(ctx, 5001)
	if err != nil || !ok || p.Subject != "Keep me" {
		t.Fatalf("posting lost during v4->v5 upgrade: ok=%v err=%v p=%+v", ok, err, p)
	}

	// Verify folder CRUD and posting_folders write-through helpers.
	if err := upgraded.ReplaceFolders(ctx, []FolderRecord{
		{ID: 10, Name: "Receipts", CreatedAt: "2026-12-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00Z"},
		{ID: 20, Name: "Travel", CreatedAt: "2026-12-02T00:00:00Z", UpdatedAt: "2026-12-02T00:00:00Z"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := upgraded.UpsertFolders(ctx, []FolderRecord{
		{ID: 30, Name: "Finance"},
	}); err != nil {
		t.Fatal(err)
	}
	folders, err := upgraded.Folders(ctx)
	if err != nil || len(folders) != 3 {
		t.Fatalf("Folders = %+v err=%v, want 3", folders, err)
	}

	if err := upgraded.AddPostingFolder(ctx, []int64{1001}, 10); err != nil {
		t.Fatal(err)
	}
	if err := upgraded.AddPostingFolder(ctx, []int64{1001}, 20); err != nil {
		t.Fatal(err)
	}
	fids, err := upgraded.PostingFolderIDs(ctx, 1001)
	if err != nil || len(fids) != 2 || fids[0] != 10 || fids[1] != 20 {
		t.Fatalf("PostingFolderIDs = %v err=%v, want [10 20]", fids, err)
	}

	if err := upgraded.RemovePostingFolder(ctx, []int64{1001}, 10); err != nil {
		t.Fatal(err)
	}
	fids, _ = upgraded.PostingFolderIDs(ctx, 1001)
	if len(fids) != 1 || fids[0] != 20 {
		t.Fatalf("after remove 10: %v, want [20]", fids)
	}

	if err := upgraded.SetPostingFolders(ctx, 1001, []int64{20, 30}); err != nil {
		t.Fatal(err)
	}
	if err := upgraded.RemovePostingFolder(ctx, []int64{1001}, 0); err != nil {
		t.Fatal(err)
	}
	if fids, _ = upgraded.PostingFolderIDs(ctx, 1001); len(fids) != 0 {
		t.Fatalf("after remove all: %v, want empty", fids)
	}

	// Deleting a posting cleans up its posting_folders rows.
	if err := upgraded.AddPostingFolder(ctx, []int64{1001}, 30); err != nil {
		t.Fatal(err)
	}
	if err := upgraded.DeletePostings(ctx, []int64{1001}); err != nil {
		t.Fatal(err)
	}
	if fids, _ = upgraded.PostingFolderIDs(ctx, 1001); len(fids) != 0 {
		t.Fatalf("posting_folders not cleaned up after DeletePostings: %v", fids)
	}
}

func TestImportArchiveNonDestructiveMergeAndBulkFTS(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	// Seed fresher Phase 1 / optimistic local state that MUST NOT be clobbered:
	// - Posting 1001 already marked seen=true, bubbled_up=false, labeled with folder [99]
	// - Entry 7001 already hydrated with fresher body
	// - Entry 7002 exists with has_body=0 (should be backfilled by archive!)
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
		// Stale version of posting 1001: seen=false, bubbled_up=true, folder_ids=[10] -> must NOT overwrite!
		map[string]any{
			"t": "posting", "id": 1001, "account_id": 1001, "box_id": 11, "box_kind": "imbox", "topic_id": 5001,
			"kind": "topic", "name": "Stale archive subject", "summary": "Stale", "seen": false, "bubbled_up": true,
			"active_at": "2026-12-05T12:00:00Z", "created_at": "2026-12-05T12:00:00Z", "visible_entry_count": 1,
			"folder_ids": []int{10},
			"creator":    map[string]any{"id": 201, "name": "Linus", "email_address": "linus@example.com"},
		},
		// Brand-new archive posting 1002 in Paper Trail with folder_ids=[10] -> must be inserted + labeled!
		map[string]any{
			"t": "posting", "id": 1002, "account_id": 1001, "box_id": 12, "box_kind": "trailbox", "topic_id": 5002,
			"kind": "topic", "name": "Flight invoice", "summary": "Receipt attached", "seen": true,
			"active_at": "2026-11-01T09:00:00Z", "created_at": "2026-11-01T09:00:00Z", "visible_entry_count": 1,
			"folder_ids": []int{10},
			"creator":    map[string]any{"id": 202, "name": "Nordic Air", "email_address": "billing@nordicair.test"},
		},
		// Entry 7001 already has_body=1 -> must keep fresher body!
		map[string]any{
			"t": "entry", "id": 7001, "topic_id": 5001, "account_id": 1001, "kind": "message",
			"subject": "Stale", "content": "<p>Stale archive body</p>", "created_at": "2026-12-05T12:00:00Z",
		},
		// Entry 7002 had has_body=0 -> must be backfilled with body_html/body_text + FTS refreshed!
		map[string]any{
			"t": "entry", "id": 7002, "topic_id": 5001, "account_id": 1001, "kind": "message",
			"subject": "Fresh Phase 1 subject", "content": "<p>Backfilled <strong>quantum</strong> attachment note</p>", "created_at": "2026-12-06T11:00:00Z",
		},
		// Entry 7003 for archive-only topic 5002 -> bulk FTS5 indexed!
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

	// Verify meta checkpoints set atomically.
	if v, _ := s.GetMeta(ctx, "archive_imported"); v != "1" {
		t.Fatalf("archive_imported = %q, want 1", v)
	}
	if v, _ := s.GetMeta(ctx, "archive_replay_since"); v != "2026-12-06T12:04:30.000Z" {
		t.Fatalf("archive_replay_since = %q", v)
	}

	// Verify posting 1001 preserved fresher Phase 1 fields AND local folder [99] (not stale [10]).
	p1, ok, _ := s.PostingByTopicID(ctx, 5001)
	if !ok || !p1.Seen || p1.BubbledUp || p1.Subject != "Fresh Phase 1 subject" {
		t.Fatalf("posting 1001 was clobbered: %+v", p1)
	}
	f1, _ := s.PostingFolderIDs(ctx, 1001)
	if len(f1) != 1 || f1[0] != 99 {
		t.Fatalf("posting 1001 folders = %v, want [99]", f1)
	}

	// Verify archive posting 1002 inserted, marked hydrated=1, and labeled [10].
	p2, ok, _ := s.PostingByTopicID(ctx, 5002)
	if !ok || !p2.Hydrated || p2.BoxKind != "trailbox" {
		t.Fatalf("posting 1002 = ok=%v %+v", ok, p2)
	}
	f2, _ := s.PostingFolderIDs(ctx, 1002)
	if len(f2) != 1 || f2[0] != 10 {
		t.Fatalf("posting 1002 folders = %v, want [10]", f2)
	}

	// Verify entry 7001 kept fresher body, entry 7002 was backfilled, entry 7003 has to_list + text.
	var body7001, body7002, to7003 string
	_ = s.db.QueryRowContext(ctx, `SELECT body_text FROM entries WHERE id = 7001`).Scan(&body7001)
	_ = s.db.QueryRowContext(ctx, `SELECT body_text FROM entries WHERE id = 7002`).Scan(&body7002)
	_ = s.db.QueryRowContext(ctx, `SELECT to_list FROM entries WHERE id = 7003`).Scan(&to7003)
	if body7001 != "Fresher local body" {
		t.Fatalf("entry 7001 clobbered: %q", body7001)
	}
	if !strings.Contains(body7002, "quantum") {
		t.Fatalf("entry 7002 not backfilled: %q", body7002)
	}
	if to7003 != "Ada <ada@example.com>" {
		t.Fatalf("entry 7003 to_list = %q", to7003)
	}

	// Verify FTS5 search finds BOTH bulk-indexed archive topic 5002 AND backfilled topic 5001!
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
			if v, _ := s.GetMeta(subCtx, "archive_imported"); v != "" {
				t.Fatalf("expected archive_imported empty after rollback, got %q", v)
			}
		})
	}
}
