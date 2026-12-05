package store

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "hey", "mail.db")
	s, err := Open(t.Context(), Options{
		DBPath:      dbPath,
		SkipMigrate: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestOpenPermissionsAndMeta(t *testing.T) {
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

	if err := s.SetMetaMap(ctx, map[string]string{
		"base_url": "https://app.hey.com",
		"profile":  "work",
		"user_id":  "42",
	}); err != nil {
		t.Fatal(err)
	}
	all, err := s.AllMeta(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if all["base_url"] != "https://app.hey.com" || all["profile"] != "work" || all["user_id"] != "42" {
		t.Fatalf("AllMeta = %#v", all)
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

func TestBoxesAndPostingsOrderingAndMutations(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	if err := s.UpsertBoxes(ctx, []BoxRecord{
		{ID: 1, AccountID: 100, Kind: "imbox", Name: "Imbox", FullySynced: true, SyncedAt: "2026-12-05T10:00:00Z"},
		{ID: 2, AccountID: 100, Kind: "feedbox", Name: "The Feed"},
		{ID: 3, AccountID: 200, Kind: "imbox", Name: "Imbox"},
	}); err != nil {
		t.Fatal(err)
	}

	unsynced, err := s.AnyBoxUnsynced(ctx, 100)
	if err != nil || !unsynced {
		t.Fatalf("AnyBoxUnsynced(100) = %v, %v; want true", unsynced, err)
	}
	if err := s.UpdateBoxSyncState(ctx, 2, "", "", true, "2026-12-05T11:00:00Z"); err != nil {
		t.Fatal(err)
	}
	unsynced, err = s.AnyBoxUnsynced(ctx, 100)
	if err != nil || unsynced {
		t.Fatalf("AnyBoxUnsynced(100) after update = %v, %v; want false", unsynced, err)
	}

	cnt, err := s.CountBoxesForAccount(ctx, 100)
	if err != nil || cnt != 2 {
		t.Fatalf("CountBoxesForAccount = %d, %v; want 2", cnt, err)
	}

	err = s.UpsertPostings(ctx, []PostingRecord{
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

	rows, total, err := s.PostingsForBox(ctx, 100, "imbox", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 4 || len(rows) != 4 {
		t.Fatalf("total=%d len=%d, want 4", total, len(rows))
	}
	wantOrder := []int64{3, 4, 2, 1}
	for i, wantID := range wantOrder {
		if rows[i].ID != wantID {
			t.Fatalf("imbox[%d].ID = %d, want %d", i, rows[i].ID, wantID)
		}
	}

	// BubbledPostings
	bubbled, scheduled, err := s.BubbledPostings(ctx, 100, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(bubbled) != 1 || bubbled[0].ID != 3 || len(scheduled) != 1 || scheduled[0].ID != 6 {
		t.Fatalf("BubbledPostings = %#v / %#v", bubbled, scheduled)
	}

	// MarkSeen pops bubbles too.
	if err := s.MarkSeen(ctx, []int64{3}); err != nil {
		t.Fatal(err)
	}
	p3, ok, err := s.PostingByID(ctx, 3)
	if err != nil || !ok || !p3.Seen || p3.BubbledUp {
		t.Fatalf("after MarkSeen(3): %#v, ok=%v, err=%v", p3, ok, err)
	}

	// MarkUnseen
	if err := s.MarkUnseen(ctx, []int64{3}); err != nil {
		t.Fatal(err)
	}
	p3, _, _ = s.PostingByID(ctx, 3)
	if p3.Seen {
		t.Fatalf("expected p3 unseen after MarkUnseen")
	}

	// SetBubble up & pop
	if err := s.SetBubble(ctx, []int64{2}, true); err != nil {
		t.Fatal(err)
	}
	p2, _, _ := s.PostingByID(ctx, 2)
	if !p2.BubbledUp || p2.BoxKind != "imbox" {
		t.Fatalf("SetBubble(true) got %#v", p2)
	}
	if err := s.SetBubble(ctx, []int64{2}, false); err != nil {
		t.Fatal(err)
	}
	p2, _, _ = s.PostingByID(ctx, 2)
	if p2.BubbledUp || !p2.Seen {
		t.Fatalf("SetBubble(false) got %#v", p2)
	}

	// MovePostings out of imbox marks seen=1
	if err := s.MovePostings(ctx, []int64{4}, 2, "feedbox"); err != nil {
		t.Fatal(err)
	}
	p4, _, _ := s.PostingByID(ctx, 4)
	if p4.BoxID != 2 || p4.BoxKind != "feedbox" || !p4.Seen {
		t.Fatalf("MovePostings got %#v", p4)
	}

	// SetMuted
	if err := s.SetMuted(ctx, []int64{4}, true); err != nil {
		t.Fatal(err)
	}
	p4, _, _ = s.PostingByID(ctx, 4)
	if !p4.Muted {
		t.Fatalf("expected p4 muted")
	}

	// DeletePostings prunes orphaned mail_fts row
	if err := s.DeletePostings(ctx, []int64{4}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.PostingByID(ctx, 4); ok {
		t.Fatalf("expected posting 4 deleted")
	}
	matches, _, err := s.Search(ctx, SearchQuery{Query: "Unseen newest"})
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("expected orphaned FTS row for topic 504 deleted, got %#v", matches)
	}
}

func TestEntriesHydrationAndInvalidation(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	if err := s.UpsertPostings(ctx, []PostingRecord{
		{ID: 10, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 900, Kind: "topic", Subject: "Launch plan", ActiveAt: "2026-12-05T12:00:00Z", EntryCount: 1},
		{ID: 11, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 0, Kind: "bundle", Subject: "Bundle", ActiveAt: "2026-12-05T13:00:00Z", EntryCount: 2},
	}); err != nil {
		t.Fatal(err)
	}

	unhydrated, err := s.NextUnhydratedTopics(ctx, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(unhydrated) != 1 || unhydrated[0] != 900 {
		t.Fatalf("NextUnhydratedTopics = %v, want [900]", unhydrated)
	}

	screened := true
	if err := s.UpsertEntries(ctx, []EntryRecord{
		{
			ID:                    1001,
			TopicID:               900,
			AccountID:             1,
			Kind:                  "message",
			SenderName:            "Ada Lovelace",
			SenderEmail:           "ada@example.com",
			AlternativeSenderName: "Ada L.",
			ToList:                "Grace Hopper <grace@example.org>",
			Subject:               "Launch plan",
			Summary:               "Drafting notes",
			AppURL:                "https://app.hey.com/topics/900#entry_1001",
			ScreenedIn:            &screened,
			BodyState:             "hydrated",
			CreatorJSON:           `{"id":1,"name":"Ada Lovelace","email_address":"ada@example.com"}`,
			RecipientsJSON:        `{"to":[{"id":2,"name":"Grace Hopper","email_address":"grace@example.org"}],"cc":[],"bcc":[]}`,
			BodyHTML:              "<p>Ready for launch.</p>",
			BodyText:              "Ready for launch.",
			CreatedAt:             "2026-12-05T12:00:00Z",
			HasBody:               true,
			HasFullMeta:           true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	p, ok, err := s.PostingByTopicID(ctx, 900)
	if err != nil || !ok || !p.Hydrated {
		t.Fatalf("expected posting hydrated after UpsertEntries, got %#v, ok=%v, err=%v", p, ok, err)
	}

	entries, err := s.EntriesForTopic(ctx, 900)
	if err != nil || len(entries) != 1 {
		t.Fatalf("EntriesForTopic = %#v, err=%v", entries, err)
	}
	if entries[0].ScreenedIn == nil || !*entries[0].ScreenedIn || !entries[0].HasFullMeta || entries[0].BodyState != "hydrated" {
		t.Fatalf("unexpected entry fields: %#v", entries[0])
	}

	if err := s.InvalidateTopic(ctx, 900, "Updated launch plan"); err != nil {
		t.Fatal(err)
	}
	p, _, _ = s.PostingByTopicID(ctx, 900)
	entries, _ = s.EntriesForTopic(ctx, 900)
	if p.Hydrated || p.Subject != "Updated launch plan" || entries[0].HasFullMeta {
		t.Fatalf("InvalidateTopic did not reset/update: posting=%#v entry=%#v", p, entries[0])
	}
}

func TestClearancesAndLegacyAccountReconciliation(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	// Migrated rows start with account_id = 0.
	if err := s.UpsertBoxes(ctx, []BoxRecord{{ID: 1, AccountID: 0, Kind: "imbox", Name: "Imbox"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertPostings(ctx, []PostingRecord{{ID: 10, AccountID: 0, BoxID: 1, BoxKind: "imbox", TopicID: 100, Kind: "topic", Subject: "Hi", EntryCount: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertEntries(ctx, []EntryRecord{{ID: 20, TopicID: 100, AccountID: 0, Kind: "message", CreatedAt: "2026-12-05T10:00:00Z"}}); err != nil {
		t.Fatal(err)
	}

	// Sync updates box account_id to 77; reconcile propagates it to postings and entries.
	if err := s.UpsertBoxes(ctx, []BoxRecord{{ID: 1, AccountID: 77, Kind: "imbox", Name: "Imbox"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileLegacyAccounts(ctx); err != nil {
		t.Fatal(err)
	}
	p, _, _ := s.PostingByID(ctx, 10)
	entries, _ := s.EntriesForTopic(ctx, 100)
	if p.AccountID != 77 || entries[0].AccountID != 77 {
		t.Fatalf("reconcile failed: posting.AccountID=%d entry.AccountID=%d", p.AccountID, entries[0].AccountID)
	}

	// Clearances replacement & deletion
	if err := s.ReplaceClearances(ctx, 77, []ClearanceRecord{
		{ID: 1, TopicID: 301, SenderName: "Sender One", SenderEmail: "one@example.com", Subject: "Hello", CreatedAt: "2026-12-05T10:00:00Z"},
		{ID: 2, TopicID: 302, SenderName: "Sender Two", SenderEmail: "two@example.org", Subject: "World", CreatedAt: "2026-12-05T11:00:00Z"},
	}); err != nil {
		t.Fatal(err)
	}
	list, total, err := s.Clearances(ctx, 77, 10, 0)
	if err != nil || total != 2 || len(list) != 2 {
		t.Fatalf("Clearances = %d, %d, %v", len(list), total, err)
	}
	if list[0].ID != 2 {
		t.Fatalf("expected newest clearance first, got ID %d", list[0].ID)
	}
	if err := s.DeleteClearances(ctx, []int64{2}); err != nil {
		t.Fatal(err)
	}
	list, total, err = s.Clearances(ctx, 77, 10, 0)
	if err != nil || total != 1 || len(list) != 1 || list[0].ID != 1 {
		t.Fatalf("Clearances after delete = %#v, total=%d, err=%v", list, total, err)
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
			if _, _, rErr := reader.PostingsForBox(ctx, 1, "imbox", 10, 0); rErr != nil {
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
}
