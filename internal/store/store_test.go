package store

import (
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "hey", "mail.db")
	s, err := Open(t.Context(), Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestOpenPermissionsAndSchemaVersion(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	dirInfo, err := os.Stat(filepath.Dir(s.Path()))
	// Windows reports synthesized mode bits; privacy there follows the directory ACL.
	if err != nil || (runtime.GOOS != "windows" && dirInfo.Mode().Perm() != 0o700) {
		t.Fatalf("data dir stat = %v, %v; want 0700", dirInfo, err)
	}
	fileInfo, err := os.Stat(s.Path())
	if err != nil || (runtime.GOOS != "windows" && fileInfo.Mode().Perm() != 0o600) {
		t.Fatalf("db file stat = %v, %v; want 0600", fileInfo, err)
	}

	// Newer PRAGMA user_version must be rejected without touching the DB.
	if _, err := s.db.ExecContext(ctx, `PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, Options{DBPath: s.Path()}); !errors.Is(err, ErrSchemaVersionTooNew) {
		t.Fatalf("expected ErrSchemaVersionTooNew, got %v", err)
	}

	// Older PRAGMA user_version rebuilds the cache cleanly.
	if _, err := s.db.ExecContext(ctx, `PRAGMA user_version = 1`); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMeta(ctx, "stale_key", "old"); err != nil {
		t.Fatal(err)
	}
	rebuilt, err := Open(ctx, Options{DBPath: s.Path()})
	if err != nil {
		t.Fatalf("rebuilt Open: %v", err)
	}
	defer func() { _ = rebuilt.Close() }()
	if v, _ := rebuilt.GetMeta(ctx, "stale_key"); v != "" {
		t.Fatalf("expected older schema rebuilt cleanly, stale_key=%q", v)
	}
}

func TestBindIdentityRejectsCrossUserAndUnboundPopulatedDB(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	if err := s.BindIdentity(ctx, "https://app.hey.com", 10, map[string]string{
		"user_name":       "Ada",
		"user_avatar_url": "https://app.hey.com/a1.png",
	}); err != nil {
		t.Fatalf("initial BindIdentity: %v", err)
	}
	if err := s.SetMeta(ctx, "user_avatar_path", "old.png"); err != nil {
		t.Fatal(err)
	}

	// Same (origin, user_id) succeeds and clears user_avatar_path when URL changes.
	if err := s.BindIdentity(ctx, "https://app.hey.com", 10, map[string]string{
		"user_avatar_url": "https://app.hey.com/a2.png",
	}); err != nil {
		t.Fatalf("same-user BindIdentity: %v", err)
	}
	if p, _ := s.GetMeta(ctx, "user_avatar_path"); p != "" {
		t.Fatalf("expected user_avatar_path cleared on URL change, got %q", p)
	}

	if err := s.BindIdentity(ctx, "https://app.hey.com", 20, nil); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("expected ErrIdentityMismatch for different user, got %v", err)
	}
	if err := s.BindIdentity(ctx, "https://staging.hey.com", 10, nil); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("expected ErrIdentityMismatch for different origin, got %v", err)
	}

	// Populated DB with no identity binding must never be relabeled.
	s2 := openTestStore(t)
	if err := s2.UpsertBoxes(ctx, []BoxRecord{{ID: 1, AccountID: 1, Kind: "imbox", Name: "Imbox"}}); err != nil {
		t.Fatal(err)
	}
	if err := s2.BindIdentity(ctx, "https://app.hey.com", 10, nil); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("expected ErrIdentityMismatch for unbound populated DB, got %v", err)
	}
}

func TestCommitReconcileMutationsSetBubbleAndFTSRowID(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	if err := s.UpsertBoxes(ctx, []BoxRecord{
		{ID: 1, AccountID: 100, Kind: "imbox", Name: "Imbox", FullySynced: true},
		{ID: 2, AccountID: 100, Kind: "feedbox", Name: "The Feed", FullySynced: true},
		{ID: 6, AccountID: 100, Kind: "bubblebox", Name: "Bubble Up", FullySynced: true},
	}); err != nil {
		t.Fatal(err)
	}

	gen1, err := s.ResetBoxSync(ctx, 1)
	if err != nil || gen1 != 1 {
		t.Fatalf("ResetBoxSync = %d, %v", gen1, err)
	}

	if err := s.CommitBoxPage(ctx, BoxPageCommit{
		BoxID:   1,
		SyncGen: gen1,
		Postings: []PostingRecord{
			{ID: 10, AccountID: 100, BoxID: 1, BoxKind: "imbox", TopicID: 501, Kind: "topic", Subject: "Quarterly plan", Summary: "Q4", SenderContactID: 77, ActiveAt: "2026-12-05T12:00:00Z", EntryCount: 1},
			{ID: 11, AccountID: 100, BoxID: 1, BoxKind: "imbox", TopicID: 502, Kind: "topic", Subject: "Stale item", ActiveAt: "2026-12-05T10:00:00Z", EntryCount: 1},
			{ID: 12, AccountID: 100, BoxID: 6, BoxKind: "bubblebox", TopicID: 503, Kind: "topic", Subject: "Scheduled bubble", ActiveAt: "2026-12-05T09:00:00Z", EntryCount: 1},
		},
		FullySynced: true,
		Reconcile:   true,
	}); err != nil {
		t.Fatal(err)
	}

	// Verify FTS rowid == topic_id (O(log N) lookup instead of UNINDEXED scan).
	var ftsTopic int64
	if err := s.db.QueryRowContext(ctx, `SELECT topic_id FROM mail_fts WHERE rowid = ?`, 501).Scan(&ftsTopic); err != nil || ftsTopic != 501 {
		t.Fatalf("expected mail_fts rowid=501 with topic_id=501, got %d err=%v", ftsTopic, err)
	}

	// SetBubble updates box_id to account's Imbox ID (1) alongside box_kind='imbox'.
	if err := s.SetBubble(ctx, []int64{12}, true); err != nil {
		t.Fatal(err)
	}
	p12, ok, _ := s.PostingByTopicID(ctx, 503)
	if !ok || !p12.BubbledUp || p12.BoxKind != "imbox" || p12.BoxID != 1 {
		t.Fatalf("SetBubble(true) got %+v", p12)
	}

	// MarkSeen pops bubbles and preserves sender_contact_id.
	if err := s.MarkSeen(ctx, []int64{12}); err != nil {
		t.Fatal(err)
	}
	p12, _, _ = s.PostingByTopicID(ctx, 503)
	if !p12.Seen || p12.BubbledUp {
		t.Fatalf("MarkSeen got %+v", p12)
	}
	p10, _, _ := s.PostingByTopicID(ctx, 501)
	if p10.SenderContactID != 77 {
		t.Fatalf("SenderContactID = %d, want 77", p10.SenderContactID)
	}

	// MovePostings out of imbox marks seen=1.
	if err := s.MovePostings(ctx, []int64{10}, 2, "feedbox"); err != nil {
		t.Fatal(err)
	}
	p10, _, _ = s.PostingByTopicID(ctx, 501)
	if p10.BoxID != 2 || p10.BoxKind != "feedbox" || !p10.Seen {
		t.Fatalf("MovePostings got %+v", p10)
	}

	// Full resync gen 2 on box 1 reconciles away stale posting 11 and prunes its FTS row.
	gen2, _ := s.ResetBoxSync(ctx, 1)
	if err := s.CommitBoxPage(ctx, BoxPageCommit{
		BoxID:       1,
		SyncGen:     gen2,
		Postings:    nil,
		FullySynced: true,
		Reconcile:   true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, exists, _ := s.PostingByTopicID(ctx, 502); exists {
		t.Fatal("reconciliation did not delete stale posting 11")
	}
	var remaining int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mail_fts WHERE rowid = ?`, 502).Scan(&remaining)
	if remaining != 0 {
		t.Fatalf("expected orphaned mail_fts row 502 deleted, got %d", remaining)
	}
}

func TestSaveTopicEntriesAndClearanceUnhydratedOrdering(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	if err := s.CommitBoxPage(ctx, BoxPageCommit{
		Postings: []PostingRecord{
			{ID: 1, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 901, Kind: "topic", Subject: "Imbox", ActiveAt: "2026-12-05T12:00:00Z", EntryCount: 1},
			{ID: 2, AccountID: 1, BoxID: 2, BoxKind: "feedbox", TopicID: 902, Kind: "topic", Subject: "Feed", ActiveAt: "2026-12-05T13:00:00Z", EntryCount: 1},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceClearances(ctx, 1, []ClearanceRecord{
		{ID: 50, AccountID: 1, TopicID: 903, SenderName: "First Timer", Subject: "Hi", CreatedAt: "2026-12-05T11:00:00Z"},
	}); err != nil {
		t.Fatal(err)
	}

	// Order: imbox (901), then Screener clearance (903), then other boxes (902).
	order, err := s.NextUnhydratedTopics(ctx, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []int64{901, 903, 902}
	if len(order) != len(want) || order[0] != want[0] || order[1] != want[1] || order[2] != want[2] {
		t.Fatalf("NextUnhydratedTopics = %v, want %v", order, want)
	}

	// SaveTopicEntries with complete=true replaces membership and marks hydrated=1.
	if err := s.SaveTopicEntries(ctx, 901, []EntryRecord{
		{ID: 1001, TopicID: 901, AccountID: 1, Kind: "message", BodyHTML: "<p>Old</p>", BodyText: "Old", HasBody: true},
		{ID: 1002, TopicID: 901, AccountID: 1, Kind: "message", BodyHTML: "<p>Drop</p>", BodyText: "Drop", HasBody: true},
	}, false); err != nil {
		t.Fatal(err)
	}
	if p, _, _ := s.PostingByTopicID(ctx, 901); p.Hydrated {
		t.Fatal("incomplete SaveTopicEntries should not mark hydrated=1")
	}
	if err := s.SaveTopicEntries(ctx, 901, []EntryRecord{
		{ID: 1001, TopicID: 901, AccountID: 1, Kind: "message", BodyHTML: "<p>Final</p>", BodyText: "Final", HasBody: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	if p, _, _ := s.PostingByTopicID(ctx, 901); !p.Hydrated {
		t.Fatal("complete SaveTopicEntries did not mark hydrated=1")
	}
	var entryCount int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM entries WHERE topic_id = 901`).Scan(&entryCount)
	if entryCount != 1 {
		t.Fatalf("expected stale entry 1002 pruned, got count=%d", entryCount)
	}

	// Hydrating clearance 903 removes it from NextUnhydratedTopics.
	if err := s.SaveTopicEntries(ctx, 903, []EntryRecord{
		{ID: 1003, TopicID: 903, AccountID: 1, Kind: "message", BodyHTML: "<p>Screener body</p>", BodyText: "Screener body", HasBody: true},
	}, true); err != nil {
		t.Fatal(err)
	}
	remaining, _ := s.NextUnhydratedTopics(ctx, 1, 10)
	if len(remaining) != 1 || remaining[0] != 902 {
		t.Fatalf("remaining unhydrated = %v, want [902]", remaining)
	}

	// InvalidateTopic resets hydrated=0 and updates subject + mail_fts.
	if err := s.InvalidateTopic(ctx, 901, "Renamed Imbox"); err != nil {
		t.Fatal(err)
	}
	p901, _, _ := s.PostingByTopicID(ctx, 901)
	if p901.Hydrated || p901.Subject != "Renamed Imbox" {
		t.Fatalf("InvalidateTopic failed: %+v", p901)
	}
}

func TestReplaceClearancesPreservesAvatarPathAndIncrementalIndexes(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	// Verify additive indexes exist on fresh DB and are restored on existing v4 DBs.
	for _, idxName := range []string{"idx_entries_has_body", "idx_postings_avatar_url", "idx_entries_avatar_url", "idx_clearances_avatar_url"} {
		var name string
		if err := s.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, idxName).Scan(&name); err != nil {
			t.Fatalf("expected index %s to exist: %v", idxName, err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `DROP INDEX idx_entries_has_body`); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, Options{DBPath: s.Path()})
	if err != nil {
		t.Fatalf("reopen v4 DB missing index: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	var restored string
	if err := reopened.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'idx_entries_has_body'`).Scan(&restored); err != nil {
		t.Fatalf("expected idx_entries_has_body restored on reopen: %v", err)
	}

	// Seed a clearance with a cached avatar path.
	if err := s.ReplaceClearances(ctx, 1, []ClearanceRecord{
		{ID: 70, AccountID: 1, TopicID: 970, SenderName: "Alice", SenderAvatarURL: "https://example.com/a.png", SenderAvatarPath: "cached-a.png", Subject: "Hi"},
		{ID: 71, AccountID: 1, TopicID: 971, SenderName: "Bob", SenderAvatarURL: "https://example.com/b.png", SenderAvatarPath: "cached-b.png", Subject: "Hey"},
	}); err != nil {
		t.Fatal(err)
	}

	// Refresh with empty SenderAvatarPath and same URL preserves cached-a.png, drops removed ID 71,
	// and clears path when URL changes.
	if err := s.ReplaceClearances(ctx, 1, []ClearanceRecord{
		{ID: 70, AccountID: 1, TopicID: 970, SenderName: "Alice", SenderAvatarURL: "https://example.com/a.png", Subject: "Hi"},
		{ID: 72, AccountID: 1, TopicID: 972, SenderName: "Cara", SenderAvatarURL: "https://example.com/c.png", Subject: "New"},
	}); err != nil {
		t.Fatal(err)
	}

	var path70 string
	if err := s.db.QueryRowContext(ctx, `SELECT sender_avatar_path FROM clearances WHERE id = 70`).Scan(&path70); err != nil || path70 != "cached-a.png" {
		t.Fatalf("clearance 70 avatar path = %q err=%v, want cached-a.png", path70, err)
	}
	var count71 int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM clearances WHERE id = 71`).Scan(&count71)
	if count71 != 0 {
		t.Fatalf("expected removed clearance 71 deleted, count=%d", count71)
	}

	// Changing URL clears cached path so SyncAvatars fetches the updated avatar.
	if err := s.ReplaceClearances(ctx, 1, []ClearanceRecord{
		{ID: 70, AccountID: 1, TopicID: 970, SenderName: "Alice", SenderAvatarURL: "https://example.com/a-v2.png", Subject: "Hi"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT sender_avatar_path FROM clearances WHERE id = 70`).Scan(&path70); err != nil || path70 != "" {
		t.Fatalf("clearance 70 avatar path after URL change = %q, want empty", path70)
	}
}

func TestNextPriorityUnhydratedImboxTopics(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	if err := s.CommitBoxPage(ctx, BoxPageCommit{
		Postings: []PostingRecord{
			{ID: 1, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 1001, Kind: "topic", Subject: "Seen newest", Seen: true, ActiveAt: "2026-12-08T14:00:00Z", EntryCount: 1},
			{ID: 2, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 1002, Kind: "topic", Subject: "Unread older", Seen: false, ActiveAt: "2026-12-08T12:00:00Z", EntryCount: 1},
			{ID: 3, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 1003, Kind: "topic", Subject: "Bubbled", Seen: true, BubbledUp: true, ActiveAt: "2026-12-08T13:00:00Z", EntryCount: 1},
			{ID: 4, AccountID: 1, BoxID: 2, BoxKind: "feedbox", TopicID: 1004, Kind: "topic", Subject: "Feed", Seen: false, ActiveAt: "2026-12-08T15:00:00Z", EntryCount: 1},
		},
	}); err != nil {
		t.Fatal(err)
	}

	got, err := s.NextPriorityUnhydratedImboxTopics(ctx, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	// Bubbled/unread imbox come first (1003 then 1002 by active_at DESC), then seen recent imbox (1001); feedbox excluded.
	want := []int64{1003, 1002, 1001}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("NextPriorityUnhydratedImboxTopics = %v, want %v", got, want)
	}
}

func TestAlternativeSenderNamePersistedAndIndexed(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	if err := s.UpsertBoxes(ctx, []BoxRecord{{ID: 1, AccountID: 1, Kind: "imbox", Name: "Imbox"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitBoxPage(ctx, BoxPageCommit{
		BoxID: 1,
		Postings: []PostingRecord{{
			ID:                    101,
			AccountID:             1,
			BoxID:                 1,
			BoxKind:               "imbox",
			TopicID:               201,
			Kind:                  "topic",
			Subject:               "PR #3371",
			SenderName:            "GitHub",
			AlternativeSenderName: "Copilot",
			SenderEmail:           "notifications@example.org",
			ActiveAt:              "2026-12-09T09:04:00Z",
			CreatedAt:             "2026-12-09T09:01:00Z",
			EntryCount:            2,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	p, ok, err := s.PostingByID(ctx, 101)
	if err != nil || !ok {
		t.Fatalf("PostingByID: ok=%v err=%v", ok, err)
	}
	if p.SenderName != "GitHub" || p.AlternativeSenderName != "Copilot" || p.DisplaySenderName() != "Copilot" {
		t.Fatalf("posting sender = (%q, %q), display = %q", p.SenderName, p.AlternativeSenderName, p.DisplaySenderName())
	}

	if err := s.SaveTopicEntries(ctx, 201, []EntryRecord{
		{
			ID:                    301,
			TopicID:               201,
			AccountID:             1,
			Kind:                  "message",
			SenderName:            "GitHub",
			AlternativeSenderName: "Rosa Gutierrez",
			SenderEmail:           "notifications@example.org",
			Subject:               "PR #3371",
			BodyHTML:              "<p>Opened PR</p>",
			BodyText:              "Opened PR",
			CreatedAt:             "2026-12-09T09:01:00Z",
			HasBody:               true,
		},
		{
			ID:                    302,
			TopicID:               201,
			AccountID:             1,
			Kind:                  "message",
			SenderName:            "GitHub",
			AlternativeSenderName: "Copilot",
			SenderEmail:           "notifications@example.org",
			Subject:               "PR #3371",
			BodyHTML:              "<p>Reviewed PR</p>",
			BodyText:              "Reviewed PR",
			CreatedAt:             "2026-12-09T09:04:00Z",
			HasBody:               true,
		},
	}, true); err != nil {
		t.Fatal(err)
	}

	var storedAlt string
	if err := s.db.QueryRowContext(ctx, `SELECT alternative_sender_name FROM entries WHERE id = 301`).Scan(&storedAlt); err != nil || storedAlt != "Rosa Gutierrez" {
		t.Fatalf("entry 301 alternative_sender_name = %q, err=%v", storedAlt, err)
	}
	var ftsCount int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mail_fts WHERE mail_fts MATCH '"Rosa"'`).Scan(&ftsCount); err != nil || ftsCount != 1 {
		t.Fatalf("mail_fts match Rosa = %d, err=%v", ftsCount, err)
	}

	if err := s.CommitBoxPage(ctx, BoxPageCommit{
		BoxID: 1,
		Postings: []PostingRecord{{
			ID:                    101,
			AccountID:             1,
			BoxID:                 1,
			BoxKind:               "imbox",
			TopicID:               201,
			Kind:                  "topic",
			Subject:               "PR #3371",
			SenderName:            "GitHub",
			AlternativeSenderName: "Rosa Gutierrez",
			SenderEmail:           "notifications@example.org",
			ActiveAt:              "2026-12-09T09:04:00Z",
			CreatedAt:             "2026-12-09T09:01:00Z",
			EntryCount:            2,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	p, ok, err = s.PostingByID(ctx, 101)
	if err != nil || !ok || p.AlternativeSenderName != "Rosa Gutierrez" {
		t.Fatalf("updated posting alternative_sender_name = %q, ok=%v err=%v", p.AlternativeSenderName, ok, err)
	}

	s2 := openTestStore(t)
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	archiveNDJSON := `{"t":"header","v":1,"server_time":"2026-12-09T10:00:00Z","changes_since":"2026-12-09T10:00:00Z","changes_version":1}` + "\n" +
		`{"t":"box","id":1,"account_id":1,"kind":"imbox","name":"Imbox"}` + "\n" +
		`{"t":"posting","id":501,"account_id":1,"box_id":1,"box_kind":"imbox","topic_id":601,"kind":"topic","name":"Deploy docs","creator":{"id":10,"name":"GitHub","email_address":"notifications@example.org"},"alternative_sender_name":"Copilot","active_at":"2026-12-09T09:04:00Z","created_at":"2026-12-09T09:01:00Z"}` + "\n" +
		`{"t":"entry","id":701,"topic_id":601,"account_id":1,"kind":"message","subject":"Deploy docs","content":"<p>Updated docs</p>","creator":{"id":10,"name":"GitHub","email_address":"notifications@example.org"},"alternative_sender_name":"Rosa Gutierrez","created_at":"2026-12-09T09:01:00Z"}` + "\n" +
		`{"t":"footer","posting_count":1,"entry_count":1}` + "\n"
	if _, err := gz.Write([]byte(archiveNDJSON)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.ImportArchive(ctx, &gzBuf); err != nil {
		t.Fatalf("ImportArchive: %v", err)
	}
	ap, ok, err := s2.PostingByID(ctx, 501)
	if err != nil || !ok || ap.SenderName != "GitHub" || ap.AlternativeSenderName != "Copilot" {
		t.Fatalf("archived posting = (%q, %q), ok=%v err=%v", ap.SenderName, ap.AlternativeSenderName, ok, err)
	}
	if err := s2.db.QueryRowContext(ctx, `SELECT alternative_sender_name FROM entries WHERE id = 701`).Scan(&storedAlt); err != nil || storedAlt != "Rosa Gutierrez" {
		t.Fatalf("archived entry alternative_sender_name = %q, err=%v", storedAlt, err)
	}
	if err := s2.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mail_fts WHERE mail_fts MATCH '"Rosa"'`).Scan(&ftsCount); err != nil || ftsCount != 1 {
		t.Fatalf("archived mail_fts match Rosa = %d, err=%v", ftsCount, err)
	}
}
