package store

import "testing"

func TestBundledPostingsFollowTheServerAndNeverShadowTheirTopic(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	if err := s.UpsertBoxes(ctx, []BoxRecord{
		{ID: 1, AccountID: 100, Kind: "imbox", Name: "Imbox", FullySynced: true},
		{ID: 2, AccountID: 100, Kind: "laterbox", Name: "Reply Later", FullySynced: true},
	}); err != nil {
		t.Fatal(err)
	}

	topic := PostingRecord{ID: 20, AccountID: 100, BoxID: 1, BoxKind: "imbox", TopicID: 900, Kind: "topic", Subject: "Build failed", ActiveAt: "2026-12-05T12:00:00Z", EntryCount: 1, Bundled: true}
	bundle := PostingRecord{ID: 21, AccountID: 100, BoxID: 1, BoxKind: "imbox", TopicID: 900, Kind: "bundle", Subject: "GitHub", ActiveAt: "2026-12-05T12:00:00Z", EntryCount: 1}
	bundled := PostingRecord{ID: 22, AccountID: 100, BoxID: 1, BoxKind: "imbox", TopicID: 901, Kind: "topic", Subject: "Build passed", ActiveAt: "2026-12-05T11:00:00Z", EntryCount: 1, Bundled: true}
	if err := s.CommitBoxPage(ctx, BoxPageCommit{BoxID: 1, Postings: []PostingRecord{bundle, topic, bundled}}); err != nil {
		t.Fatal(err)
	}

	byTopic, ok, err := s.PostingByTopicID(ctx, 900)
	if err != nil || !ok || byTopic.ID != 20 {
		t.Fatalf("PostingByTopicID(900) = %+v, %v, %v; want the topic posting 20, not its bundle", byTopic, ok, err)
	}
	if err := s.InvalidateTopic(ctx, 900, "Build fixed"); err != nil {
		t.Fatal(err)
	}
	renamedBundle, _, _ := s.PostingByID(ctx, 21)
	renamedTopic, _, _ := s.PostingByID(ctx, 20)
	if renamedBundle.Subject != "GitHub" || renamedTopic.Subject != "Build fixed" {
		t.Fatalf("rename touched bundle=%q topic=%q; want bundle \"GitHub\" and topic \"Build fixed\"", renamedBundle.Subject, renamedTopic.Subject)
	}

	unbundled := bundled
	unbundled.Bundled = false
	if err := s.CommitBoxPage(ctx, BoxPageCommit{BoxID: 1, Postings: []PostingRecord{unbundled}}); err != nil {
		t.Fatal(err)
	}
	if p, _, _ := s.PostingByID(ctx, 22); p.Bundled {
		t.Fatal("an unbundling change from the server did not clear bundled")
	}
	if err := s.CommitBoxPage(ctx, BoxPageCommit{BoxID: 1, Postings: []PostingRecord{bundled}}); err != nil {
		t.Fatal(err)
	}
	if p, _, _ := s.PostingByID(ctx, 22); !p.Bundled {
		t.Fatal("a bundling change from the server did not set bundled")
	}

	if err := s.MovePostings(ctx, []int64{22}, 2, "laterbox"); err != nil {
		t.Fatal(err)
	}
	if p, _, _ := s.PostingByID(ctx, 22); p.Bundled || p.BoxKind != "laterbox" {
		t.Fatalf("moving a bundled posting gave %+v; want it unbundled in laterbox", p)
	}
	if err := s.SetBubble(ctx, []int64{20}, true); err != nil {
		t.Fatal(err)
	}
	if p, _, _ := s.PostingByID(ctx, 20); p.Bundled || !p.BubbledUp {
		t.Fatalf("bubbling up a bundled posting gave %+v; want it unbundled and bubbled up", p)
	}

	stillBundled := PostingRecord{ID: 23, AccountID: 100, BoxID: 1, BoxKind: "imbox", TopicID: 902, Kind: "topic", Subject: "Deploy finished", ActiveAt: "2026-12-05T10:00:00Z", EntryCount: 1, Bundled: true}
	if err := s.CommitBoxPage(ctx, BoxPageCommit{BoxID: 1, Postings: []PostingRecord{stillBundled}}); err != nil {
		t.Fatal(err)
	}
	gen, err := s.ResetBoxSync(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CommitBoxPage(ctx, BoxPageCommit{BoxID: 1, SyncGen: gen, Postings: []PostingRecord{bundle}, FullySynced: true, Reconcile: true}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.PostingByID(ctx, 23); ok {
		t.Fatal("reconcile kept a bundled posting the box listing no longer returns")
	}
	if _, ok, _ := s.PostingByID(ctx, 21); !ok {
		t.Fatal("reconcile pruned the bundle the box listing returned")
	}
	if p, ok, _ := s.PostingByTopicID(ctx, 900); ok {
		t.Fatalf("PostingByTopicID(900) = %+v once only the bundle row is left; want no posting", p)
	}
}

func TestV6StoreResyncsTheBoxesHeyBundlesOnce(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	if err := s.UpsertBoxes(ctx, []BoxRecord{
		{ID: 1, AccountID: 100, Kind: "imbox", Name: "Imbox", FullySynced: true, NextHistoryURL: "/boxes/1?page=3", FeedSince: "2026-12-05T12:00:00Z"},
		{ID: 2, AccountID: 100, Kind: "feedbox", Name: "The Feed", FullySynced: true, NextHistoryURL: "/boxes/2?page=2", FeedSince: "2026-12-05T12:00:00Z"},
		{ID: 3, AccountID: 100, Kind: "trailbox", Name: "Paper Trail", FullySynced: true, NextHistoryURL: "/boxes/3?page=4", FeedSince: "2026-12-05T12:00:00Z"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `PRAGMA user_version = 6`); err != nil {
		t.Fatal(err)
	}
	path := s.Path()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	type boxState struct {
		id          int64
		fullySynced bool
		syncGen     int64
		nextHistory string
	}
	check := func(st *Store, want []boxState) {
		t.Helper()
		for _, w := range want {
			box, ok, err := st.BoxByID(ctx, w.id)
			if err != nil || !ok || box.FullySynced != w.fullySynced || box.SyncGen != w.syncGen || box.NextHistoryURL != w.nextHistory || box.FeedSince != "2026-12-05T12:00:00Z" {
				t.Fatalf("box %d = %+v, %v, %v; want fully_synced=%v sync_gen=%d next_history_url=%q and the feed cursor kept", w.id, box, ok, err, w.fullySynced, w.syncGen, w.nextHistory)
			}
		}
	}
	afterUpgrade := []boxState{{1, false, 1, ""}, {2, true, 0, "/boxes/2?page=2"}, {3, false, 1, ""}}

	upgraded, err := Open(ctx, Options{DBPath: path})
	if err != nil {
		t.Fatal(err)
	}
	check(upgraded, afterUpgrade)

	if _, err := upgraded.db.ExecContext(ctx, `DROP INDEX `+incrementalIndexDDL[0].name); err != nil {
		t.Fatal(err)
	}
	if err := upgraded.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, Options{DBPath: path})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	check(reopened, afterUpgrade)
}
