package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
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

func TestOpenPermissionsMetaAndSchemaLocking(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	dirInfo, err := os.Stat(filepath.Dir(s.Path()))
	if err != nil {
		t.Fatal(err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("data dir perm = %o, want 0700", perm)
	}
	fileInfo, err := os.Stat(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("db file perm = %o, want 0600", perm)
	}

	ver, err := s.GetMeta(ctx, "schema_version")
	if err != nil {
		t.Fatal(err)
	}
	if ver != SchemaVersion {
		t.Fatalf("schema_version = %q, want %q", ver, SchemaVersion)
	}

	// Newer schema_version must be refused on both read-write and read-only opens.
	if err := s.SetMeta(ctx, "schema_version", "99"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, Options{DBPath: s.Path()}); !errors.Is(err, ErrSchemaVersionTooNew) {
		t.Fatalf("expected ErrSchemaVersionTooNew on rw open, got %v", err)
	}
	if _, err := Open(ctx, Options{DBPath: s.Path(), ReadOnly: true}); !errors.Is(err, ErrSchemaVersionTooNew) {
		t.Fatalf("expected ErrSchemaVersionTooNew on ro open, got %v", err)
	}
	// Restore version and confirm read-only rejects older un-upgraded version too.
	if err := s.SetMeta(ctx, "schema_version", "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, Options{DBPath: s.Path(), ReadOnly: true}); err == nil {
		t.Fatal("expected read-only open to reject older schema version")
	}
	// Read-write open upgrades v1 -> CurrentSchemaVersion cleanly under write tx.
	upgraded, err := Open(ctx, Options{DBPath: s.Path()})
	if err != nil {
		t.Fatalf("upgrade open: %v", err)
	}
	defer func() { _ = upgraded.Close() }()
	ver, _ = upgraded.GetMeta(ctx, "schema_version")
	if ver != SchemaVersion {
		t.Fatalf("upgraded schema_version = %q, want %q", ver, SchemaVersion)
	}
}

func TestBindIdentityRejectsCrossUserAndUnboundPopulatedDB(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	if err := s.BindIdentity(ctx, "https://app.hey.com", 10, "fp-a", map[string]string{
		"user_name":       "Ada",
		"user_avatar_url": "https://app.hey.com/a1.png",
	}); err != nil {
		t.Fatalf("initial BindIdentity: %v", err)
	}
	if err := s.SetMeta(ctx, "user_avatar_path", "old.png"); err != nil {
		t.Fatal(err)
	}

	// Same (origin, user_id) succeeds and clears user_avatar_path when URL changes.
	if err := s.BindIdentity(ctx, "https://app.hey.com", 10, "fp-a2", map[string]string{
		"user_avatar_url": "https://app.hey.com/a2.png",
	}); err != nil {
		t.Fatalf("same-user BindIdentity: %v", err)
	}
	if p, _ := s.GetMeta(ctx, "user_avatar_path"); p != "" {
		t.Fatalf("expected user_avatar_path cleared on URL change, got %q", p)
	}

	// Different user_id on same origin must be rejected.
	if err := s.BindIdentity(ctx, "https://app.hey.com", 20, "fp-b", nil); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("expected ErrIdentityMismatch for different user, got %v", err)
	}
	// Different origin for same user_id must be rejected.
	if err := s.BindIdentity(ctx, "https://staging.hey.com", 10, "fp-a", nil); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("expected ErrIdentityMismatch for different origin, got %v", err)
	}

	// Populated DB with no identity binding must never be relabeled.
	s2 := openTestStore(t)
	if err := s2.UpsertBoxes(ctx, []BoxRecord{{ID: 1, AccountID: 1, Kind: "imbox", Name: "Imbox"}}); err != nil {
		t.Fatal(err)
	}
	if err := s2.BindIdentity(ctx, "https://app.hey.com", 10, "fp-a", nil); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("expected ErrIdentityMismatch for unbound populated DB, got %v", err)
	}
}

func TestOpenReadOnly(t *testing.T) {
	ctx := t.Context()
	rw := openTestStore(t)
	if err := rw.UpsertBoxes(ctx, []BoxRecord{{ID: 1, AccountID: 10, Kind: "imbox", Name: "Imbox"}}); err != nil {
		t.Fatal(err)
	}

	ro, err := Open(ctx, Options{DBPath: rw.Path(), ReadOnly: true})
	if err != nil {
		t.Fatalf("Open ReadOnly: %v", err)
	}
	defer func() { _ = ro.Close() }()

	boxes, err := ro.Boxes(ctx, 10)
	if err != nil {
		t.Fatalf("ro.Boxes: %v", err)
	}
	if len(boxes) != 1 || boxes[0].Name != "Imbox" {
		t.Fatalf("ro.Boxes = %#v", boxes)
	}
	if err := ro.SetMeta(ctx, "k", "v"); err == nil {
		t.Fatal("expected read-only store write to fail")
	}
}

func TestBoxesPostingsOrderingMutationsAndSetBubbleBoxID(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	if err := s.UpsertBoxes(ctx, []BoxRecord{
		{ID: 1, AccountID: 100, Kind: "imbox", Name: "Imbox", FullySynced: true, SyncedAt: "2026-12-05T10:00:00Z"},
		{ID: 2, AccountID: 100, Kind: "feedbox", Name: "The Feed", FullySynced: true},
		{ID: 6, AccountID: 100, Kind: "bubblebox", Name: "Bubble Up", FullySynced: true},
		{ID: 3, AccountID: 200, Kind: "imbox", Name: "Imbox", FullySynced: true},
	}); err != nil {
		t.Fatal(err)
	}

	err := s.UpsertPostings(ctx, []PostingRecord{
		{ID: 1, AccountID: 100, BoxID: 1, BoxKind: "imbox", TopicID: 501, Kind: "topic", Subject: "Seen newer", Seen: true, BubbledUp: false, ActiveAt: "2026-12-05T15:00:00Z", EntryCount: 1},
		{ID: 2, AccountID: 100, BoxID: 1, BoxKind: "imbox", TopicID: 502, Kind: "topic", Subject: "Unseen older", Seen: false, BubbledUp: false, ActiveAt: "2026-12-05T12:00:00Z", EntryCount: 1},
		{ID: 3, AccountID: 100, BoxID: 1, BoxKind: "imbox", TopicID: 503, Kind: "topic", Subject: "Bubbled", Seen: false, BubbledUp: true, ActiveAt: "2026-12-05T10:00:00Z", EntryCount: 1},
		{ID: 4, AccountID: 100, BoxID: 1, BoxKind: "imbox", TopicID: 504, Kind: "topic", Subject: "Unseen newest", Seen: false, BubbledUp: false, ActiveAt: "2026-12-05T14:00:00Z", EntryCount: 1},
		{ID: 5, AccountID: 200, BoxID: 3, BoxKind: "imbox", TopicID: 505, Kind: "topic", Subject: "Other account", Seen: false, BubbledUp: false, ActiveAt: "2026-12-05T16:00:00Z", EntryCount: 1},
		{ID: 6, AccountID: 100, BoxID: 6, BoxKind: "bubblebox", TopicID: 506, Kind: "topic", Subject: "Scheduled bubble", Seen: true, ActiveAt: "2026-12-05T09:00:00Z", EntryCount: 1},
	})
	if err != nil {
		t.Fatal(err)
	}

	// PostingsForBoxID queries by exact box_id with LIMIT N+1.
	rows, hasMore, err := s.PostingsForBoxID(ctx, 1, "imbox", 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !hasMore || len(rows) != 2 || rows[0].ID != 3 || rows[1].ID != 4 {
		t.Fatalf("page 1 = %v hasMore=%v, want [3, 4] hasMore=true", rows, hasMore)
	}
	rows2, hasMore2, err := s.PostingsForBoxID(ctx, 1, "imbox", 10, 2)
	if err != nil {
		t.Fatal(err)
	}
	if hasMore2 || len(rows2) != 2 || rows2[0].ID != 2 || rows2[1].ID != 1 {
		t.Fatalf("page 2 = %v hasMore=%v, want [2, 1] hasMore=false", rows2, hasMore2)
	}

	// BubbledPostings
	bubbled, scheduled, err := s.BubbledPostings(ctx, 100, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(bubbled) != 1 || bubbled[0].ID != 3 || len(scheduled) != 1 || scheduled[0].ID != 6 {
		t.Fatalf("BubbledPostings = %#v / %#v", bubbled, scheduled)
	}

	// SetBubble updates box_id to account's actual Imbox ID alongside box_kind.
	if err := s.SetBubble(ctx, []int64{6}, true); err != nil {
		t.Fatal(err)
	}
	p6, _, _ := s.PostingByID(ctx, 6)
	if !p6.BubbledUp || p6.BoxKind != "imbox" || p6.BoxID != 1 {
		t.Fatalf("SetBubble(true) got %#v, want BoxID=1 BoxKind=imbox", p6)
	}
	if err := s.SetBubble(ctx, []int64{6}, false); err != nil {
		t.Fatal(err)
	}
	p6, _, _ = s.PostingByID(ctx, 6)
	if p6.BubbledUp || !p6.Seen || p6.BoxID != 1 {
		t.Fatalf("SetBubble(false) got %#v", p6)
	}

	// MarkSeen pops bubbles too.
	if err := s.MarkSeen(ctx, []int64{3}); err != nil {
		t.Fatal(err)
	}
	p3, ok, err := s.PostingByID(ctx, 3)
	if err != nil || !ok || !p3.Seen || p3.BubbledUp {
		t.Fatalf("after MarkSeen(3): %#v, ok=%v, err=%v", p3, ok, err)
	}

	// MovePostings out of imbox marks seen=1
	if err := s.MovePostings(ctx, []int64{4}, 2, "feedbox"); err != nil {
		t.Fatal(err)
	}
	p4, _, _ := s.PostingByID(ctx, 4)
	if p4.BoxID != 2 || p4.BoxKind != "feedbox" || !p4.Seen {
		t.Fatalf("MovePostings got %#v", p4)
	}

	// DeletePostings prunes orphaned mail_fts row
	if err := s.DeletePostings(ctx, []int64{4}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.PostingByID(ctx, 4); ok {
		t.Fatalf("expected posting 4 deleted")
	}
	matches, _, err := s.Search(ctx, SearchQuery{Query: "Unseen newest"})
	if err != nil || len(matches) != 0 {
		t.Fatalf("expected orphaned FTS row deleted, got %#v err=%v", matches, err)
	}
}

func TestHistoryVsFeedGuardAndFullResyncReconciliation(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	if err := s.UpsertBoxes(ctx, []BoxRecord{{ID: 1, AccountID: 1, Kind: "imbox", Name: "Imbox"}}); err != nil {
		t.Fatal(err)
	}
	gen1, err := s.ResetBoxSync(ctx, 1)
	if err != nil || gen1 != 1 {
		t.Fatalf("ResetBoxSync = %d, %v", gen1, err)
	}

	// Seed two postings in generation 1.
	if err := s.CommitBoxPage(ctx, BoxPageCommit{
		BoxID: 1,
		Postings: []PostingRecord{
			{ID: 10, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 100, Kind: "topic", Subject: "Keep me", Seen: false, ActiveAt: "2026-12-05T10:00:00Z", UpdatedAt: "2026-12-05T10:00:00Z", EntryCount: 1},
			{ID: 11, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 101, Kind: "topic", Subject: "Offline deleted", Seen: false, ActiveAt: "2026-12-05T09:00:00Z", UpdatedAt: "2026-12-05T09:00:00Z", EntryCount: 1},
		},
		SyncGen:     gen1,
		FullySynced: true,
		Reconcile:   true,
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate an older history fetch starting BEFORE a CLI write-through + feed delete.
	staleFetchStarted := "2020-01-01T00:00:00Z"
	if err := s.MarkSeen(ctx, []int64{10}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePostings(ctx, []int64{11}); err != nil {
		t.Fatal(err)
	}

	// Committing an older history page must NOT overwrite MarkSeen on 10 or resurrect deleted 11.
	if err := s.CommitBoxPage(ctx, BoxPageCommit{
		BoxID: 1,
		Postings: []PostingRecord{
			{ID: 10, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 100, Kind: "topic", Subject: "Keep me", Seen: false, ActiveAt: "2026-12-05T10:00:00Z", UpdatedAt: "2026-12-05T10:00:00Z", EntryCount: 1},
			{ID: 11, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 101, Kind: "topic", Subject: "Offline deleted", Seen: false, ActiveAt: "2026-12-05T09:00:00Z", UpdatedAt: "2026-12-05T09:00:00Z", EntryCount: 1},
		},
		FetchStartedAt: staleFetchStarted,
		IsHistory:      true,
	}); err != nil {
		t.Fatal(err)
	}

	p10, ok10, _ := s.PostingByID(ctx, 10)
	if !ok10 || !p10.Seen {
		t.Fatalf("stale history overwrote MarkSeen on posting 10: %+v", p10)
	}
	if _, ok11, _ := s.PostingByID(ctx, 11); ok11 {
		t.Fatal("stale history resurrected deleted posting 11")
	}

	// Full resync generation 2 with only posting 10 must prune any stale posting from gen 1.
	if err := s.UpsertPostings(ctx, []PostingRecord{
		{ID: 12, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 102, Kind: "topic", Subject: "Stale offline move", ActiveAt: "2026-12-05T08:00:00Z", EntryCount: 1},
	}); err != nil {
		t.Fatal(err)
	}
	gen2, err := s.ResetBoxSync(ctx, 1)
	if err != nil || gen2 != 2 {
		t.Fatalf("ResetBoxSync gen2 = %d, %v", gen2, err)
	}
	if err := s.CommitBoxPage(ctx, BoxPageCommit{
		BoxID: 1,
		Postings: []PostingRecord{
			{ID: 10, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 100, Kind: "topic", Subject: "Keep me", Seen: true, ActiveAt: "2026-12-05T10:00:00Z", EntryCount: 1},
		},
		SyncGen:     gen2,
		FullySynced: true,
		Reconcile:   true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok12, _ := s.PostingByID(ctx, 12); ok12 {
		t.Fatal("full resync reconciliation did not prune stale posting 12")
	}
}

func TestSaveTopicEntriesCompletionReplacementAndInvalidation(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	if err := s.UpsertPostings(ctx, []PostingRecord{
		{ID: 10, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 900, Kind: "topic", Subject: "Launch plan", ActiveAt: "2026-12-05T12:00:00Z", EntryCount: 2},
	}); err != nil {
		t.Fatal(err)
	}

	// Partial fetch must NOT mark topic_sync complete or postings hydrated.
	if err := s.SaveTopicEntries(ctx, 900, 1, nil, []EntryRecord{
		{ID: 1001, TopicID: 900, AccountID: 1, Kind: "message", BodyHTML: "<p>Partial</p>", BodyText: "Partial", HasBody: true, HasFullMeta: true},
		{ID: 1002, TopicID: 900, AccountID: 1, Kind: "message", BodyHTML: "<p>Old removed</p>", BodyText: "Old removed", HasBody: true, HasFullMeta: true},
	}, false, false, false, false); err != nil {
		t.Fatal(err)
	}
	if ts, found, _ := s.TopicSyncState(ctx, 900); found && ts.IndexComplete {
		t.Fatalf("partial fetch marked topic_sync complete: %+v", ts)
	}
	if p, _, _ := s.PostingByTopicID(ctx, 900); p.Hydrated {
		t.Fatal("partial fetch marked posting hydrated")
	}

	// Complete fetch replaces entry membership (removes 1002) and sets completion flags.
	screened := true
	if err := s.SaveTopicEntries(ctx, 900, 1, nil, []EntryRecord{
		{
			ID: 1001, TopicID: 900, AccountID: 1, Kind: "message",
			SenderName: "Ada Lovelace", SenderEmail: "ada@example.com",
			ScreenedIn: &screened, BodyState: "hydrated",
			BodyHTML: "<p>Ready for launch.</p>", BodyText: "Ready for launch.",
			CreatedAt: "2026-12-05T12:00:00Z", HasBody: true, HasFullMeta: true,
		},
	}, true, true, true, true); err != nil {
		t.Fatal(err)
	}

	entries, err := s.EntriesForTopic(ctx, 900)
	if err != nil || len(entries) != 1 || entries[0].ID != 1001 {
		t.Fatalf("expected entry membership replaced to [1001], got %+v err=%v", entries, err)
	}
	ts, found, err := s.TopicSyncState(ctx, 900)
	if err != nil || !found || !ts.IndexComplete || !ts.BodiesComplete || !ts.FullMetaComplete {
		t.Fatalf("unexpected topic_sync after complete fetch: %+v found=%v err=%v", ts, found, err)
	}

	// InvalidateTopic clears topic_sync completion flags alongside hydrated/has_full_meta.
	if err := s.InvalidateTopic(ctx, 900, "Updated launch plan"); err != nil {
		t.Fatal(err)
	}
	ts, _, _ = s.TopicSyncState(ctx, 900)
	p, _, _ := s.PostingByTopicID(ctx, 900)
	if ts.IndexComplete || ts.BodiesComplete || ts.FullMetaComplete || p.Hydrated || p.Subject != "Updated launch plan" {
		t.Fatalf("InvalidateTopic did not clear completion: ts=%+v p=%+v", ts, p)
	}
}

func TestConcurrentReadOnlyAndWriterWAL(t *testing.T) {
	ctx := t.Context()
	writer := openTestStore(t)
	if err := writer.UpsertBoxes(ctx, []BoxRecord{{ID: 1, AccountID: 1, Kind: "imbox", Name: "Imbox"}}); err != nil {
		t.Fatal(err)
	}

	reader, err := Open(ctx, Options{DBPath: writer.Path(), ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 20 {
			_ = writer.UpsertPostings(ctx, []PostingRecord{{
				ID:        int64(100 + i),
				AccountID: 1,
				BoxID:     1,
				BoxKind:   "imbox",
				TopicID:   int64(1000 + i),
				Kind:      "topic",
				Subject:   "Concurrent write",
				ActiveAt:  "2026-12-05T12:00:00Z",
			}})
		}
	}()
	go func() {
		defer wg.Done()
		for range 20 {
			if _, _, rErr := reader.PostingsForBoxID(ctx, 1, "imbox", 10, 0); rErr != nil {
				t.Errorf("concurrent read failed: %v", rErr)
			}
		}
	}()
	wg.Wait()

	st, err := reader.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.TotalPostings != 20 {
		t.Fatalf("TotalPostings = %d, want 20", st.TotalPostings)
	}
	_ = sql.ErrNoRows
}
