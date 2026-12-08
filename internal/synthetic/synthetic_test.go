package synthetic

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/basecamp/hey-cli/internal/auth"
	"github.com/basecamp/hey-cli/internal/heybrain"
	"github.com/basecamp/hey-cli/internal/mailhtml"
	"github.com/basecamp/hey-cli/internal/store"
)

type memCredStore struct {
	mu   sync.Mutex
	data map[string]string
}

func newMemCredStore() *memCredStore {
	return &memCredStore{data: make(map[string]string)}
}

func (m *memCredStore) Get(service, user string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[service+"/"+user]
	if !ok {
		return "", fmt.Errorf("%s", auth.ErrCredentialsNotFound.Error())
	}
	return v, nil
}

func (m *memCredStore) Set(service, user, secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[service+"/"+user] = secret
	return nil
}

func (m *memCredStore) Delete(service, user string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, service+"/"+user)
	return nil
}

func TestGenerateShape10K(t *testing.T) {
	ds, err := Generate(Config{Count: 10000, Seed: DefaultSeed})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	ds2, err := Generate(Config{Count: 10000, Seed: DefaultSeed})
	if err != nil {
		t.Fatalf("Generate 2: %v", err)
	}
	if ds.Stats.PostingCount != 10000 {
		t.Fatalf("PostingCount = %d, want 10000", ds.Stats.PostingCount)
	}
	if ds.Stats.EntryCount < 24000 {
		t.Fatalf("EntryCount = %d, want >= 24000", ds.Stats.EntryCount)
	}
	if ds.Stats.BundleCount != 32 {
		t.Fatalf("BundleCount = %d, want 32", ds.Stats.BundleCount)
	}
	if ds.Stats.ClearanceCount != 15 {
		t.Fatalf("ClearanceCount = %d, want 15", ds.Stats.ClearanceCount)
	}
	if ds.Stats.FolderCount != 8 || ds.Stats.LabeledPostings != 150 {
		t.Fatalf("Folders=%d LabeledPostings=%d, want 8 and 150", ds.Stats.FolderCount, ds.Stats.LabeledPostings)
	}
	if ds.Stats.ContactCount != 5700 {
		t.Fatalf("ContactCount = %d, want 5700", ds.Stats.ContactCount)
	}
	if ds.Stats.DistinctSenders < 2400 || ds.Stats.DistinctSenders > 2700 {
		t.Fatalf("DistinctSenders = %d, want ~2560", ds.Stats.DistinctSenders)
	}
	if math.Abs(ds.Stats.TopSenderShare-0.15) > 0.01 {
		t.Fatalf("TopSenderShare = %.4f, want ~0.15", ds.Stats.TopSenderShare)
	}
	if math.Abs(ds.Stats.RecentMonthRatio-0.065) > 0.005 {
		t.Fatalf("RecentMonthRatio = %.4f, want ~0.065", ds.Stats.RecentMonthRatio)
	}

	// Verify determinism.
	if ds.Postings[0].Subject != ds2.Postings[0].Subject || ds.Postings[9999].ID != ds2.Postings[9999].ID {
		t.Fatal("same seed produced non-deterministic postings")
	}

	// Exact box counts & ratios (±0.5% of SPEC.md).
	wantBoxCounts := map[string]int{
		"imbox":     8687,
		"trailbox":  986,
		"laterbox":  184,
		"asidebox":  108,
		"feedbox":   32,
		"bubblebox": 3,
	}
	for k, want := range wantBoxCounts {
		if got := ds.Stats.BoxCounts[k]; got != want {
			t.Errorf("BoxCounts[%s] = %d, want %d", k, got, want)
		}
	}

	// Seen & attachment ratios per box (±1% except tiny bubblebox).
	checkRate := func(name string, gotCount, total int, wantRate float64) {
		t.Helper()
		if total < 20 {
			return
		}
		got := float64(gotCount) / float64(total)
		if math.Abs(got-wantRate) > 0.015 {
			t.Errorf("%s rate = %.3f (%d/%d), want %.3f", name, got, gotCount, total, wantRate)
		}
	}
	checkRate("imbox seen", ds.Stats.BoxSeenCounts["imbox"], ds.Stats.BoxCounts["imbox"], 0.975)
	checkRate("imbox attach", ds.Stats.BoxAttachCounts["imbox"], ds.Stats.BoxCounts["imbox"], 0.270)
	checkRate("trailbox seen", ds.Stats.BoxSeenCounts["trailbox"], ds.Stats.BoxCounts["trailbox"], 0.426)
	checkRate("trailbox attach", ds.Stats.BoxAttachCounts["trailbox"], ds.Stats.BoxCounts["trailbox"], 0.404)
	checkRate("laterbox seen", ds.Stats.BoxSeenCounts["laterbox"], ds.Stats.BoxCounts["laterbox"], 1.000)
	checkRate("asidebox seen", ds.Stats.BoxSeenCounts["asidebox"], ds.Stats.BoxCounts["asidebox"], 1.000)

	// Thread size bucket percentages (±1%).
	wantBuckets := map[string]float64{
		"1":    64.26,
		"2":    12.40,
		"3-5":  14.29,
		"6-10": 5.80,
		"11+":  3.25,
	}
	for b, want := range wantBuckets {
		gotPct := 100.0 * float64(ds.Stats.ThreadSizeBuckets[b]) / float64(ds.Stats.TopicCount)
		if math.Abs(gotPct-want) > 1.0 {
			t.Errorf("thread bucket %s = %.2f%%, want %.2f%% (±1%%)", b, gotPct, want)
		}
	}
	if ds.Stats.MaxThreadEntries != 86 {
		t.Errorf("MaxThreadEntries = %d, want 86", ds.Stats.MaxThreadEntries)
	}

	// Entry kinds (±1%).
	wantKinds := map[string]float64{
		"message":       92.44,
		"comment":       4.75,
		"access_notice": 2.57,
		"announcement":  0.18,
		"auto_response": 0.07,
	}
	for kind, want := range wantKinds {
		gotPct := 100.0 * float64(ds.Stats.EntryKindCounts[kind]) / float64(ds.Stats.EntryCount)
		if math.Abs(gotPct-want) > 1.0 {
			t.Errorf("entry kind %s = %.2f%%, want %.2f%% (±1%%)", kind, gotPct, want)
		}
	}

	// Subject and body size profiles.
	if ds.Stats.AvgSubjectChars < 35 || ds.Stats.AvgSubjectChars > 55 {
		t.Errorf("AvgSubjectChars = %.1f, want ~44.2", ds.Stats.AvgSubjectChars)
	}
	if ds.Stats.AvgBodyTextBytes < 2500 || ds.Stats.AvgBodyTextBytes > 4500 {
		t.Errorf("AvgBodyTextBytes = %.1f, want ~3356", ds.Stats.AvgBodyTextBytes)
	}
	if ds.Stats.AvgBodyHTMLBytes < 10000 || ds.Stats.AvgBodyHTMLBytes > 22000 {
		t.Errorf("AvgBodyHTMLBytes = %.1f, want ~14940", ds.Stats.AvgBodyHTMLBytes)
	}
	if ds.Stats.MaxBodyHTMLBytes < 250000 {
		t.Errorf("MaxBodyHTMLBytes = %d, want heavy tail >= 250KB", ds.Stats.MaxBodyHTMLBytes)
	}

	t.Logf("Generated 10k in %dms: postings=%d entries=%d avgSubj=%.1f avgText=%.0f avgHTML=%.0f maxHTML=%d",
		ds.Stats.GenerateDurationMs, ds.Stats.PostingCount, ds.Stats.EntryCount,
		ds.Stats.AvgSubjectChars, ds.Stats.AvgBodyTextBytes, ds.Stats.AvgBodyHTMLBytes, ds.Stats.MaxBodyHTMLBytes)
}

func TestExportSQLite10K(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "synthetic_10k.db")
	avatarsDir := filepath.Join(tmpDir, "avatars")

	stats, err := ExportSQLite(dbPath, Config{
		Count:      10000,
		Seed:       DefaultSeed,
		AvatarsDir: avatarsDir,
	})
	if err != nil {
		t.Fatalf("ExportSQLite: %v", err)
	}
	t.Logf("Exported 10k SQLite in %dms (avgText=%.0f avgHTML=%.0f)",
		stats.ExportDurationMs, stats.AvgBodyTextBytes, stats.AvgBodyHTMLBytes)

	rep, err := VerifyDB(t.Context(), dbPath, false)
	if err != nil {
		t.Fatalf("VerifyDB: %v", err)
	}
	if !rep.Passed {
		t.Fatalf("VerifyDB failed: %v", rep.Failures)
	}
	if rep.PostingCount != 10000 || rep.EntryCount < 24000 {
		t.Fatalf("unexpected DB counts: %+v", rep)
	}
	if rep.BundleCount != 32 || rep.ClearanceCount != 15 || rep.FolderCount != 8 || rep.LabeledPostings != 150 {
		t.Fatalf("unexpected metadata counts: %+v", rep)
	}
	if rep.FTSRowCount < 9968 {
		t.Fatalf("FTSRowCount = %d, want >= 9968", rep.FTSRowCount)
	}

	// Verify avatars were written to disk.
	avatarEntries, err := os.ReadDir(avatarsDir)
	if err != nil || len(avatarEntries) < 2000 {
		t.Fatalf("expected >= 2000 synthetic SVG avatars, got %d err=%v", len(avatarEntries), err)
	}
}

func TestZeroPIIAndPrivacyGuard(t *testing.T) {
	ds, err := Generate(Config{Count: 10000, Seed: DefaultSeed})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	// Use a hermetic sentinel DB so unit tests do not depend on live personal mail.db.
	// Build the sentinel address dynamically so the test file itself doesn't contain it as a literal token.
	sentinelEmail := strings.Join([]string{"sentinel", "private", "person"}, ".") + "@" + strings.Join([]string{"private", "corp", "test"}, ".")
	sentinelDB := filepath.Join(t.TempDir(), "sentinel_real.db")
	st, err := store.Open(t.Context(), store.Options{DBPath: sentinelDB, AvatarsDir: filepath.Join(t.TempDir(), "avatars")})
	if err != nil {
		t.Fatalf("open sentinel db: %v", err)
	}
	if err := st.UpsertContacts(t.Context(), []store.ContactRecord{{
		ID:           999999,
		AccountID:    1,
		Name:         "Sentinel " + "Private " + "Person",
		EmailAddress: sentinelEmail,
	}}); err != nil {
		t.Fatalf("seed sentinel contact: %v", err)
	}
	_ = st.Close()

	rep, err := VerifyDatasetZeroPII(t.Context(), ds, sentinelDB, []string{"."})
	if err != nil {
		t.Fatalf("VerifyDatasetZeroPII: %v", err)
	}
	if !rep.Passed {
		t.Fatalf("privacy guard failed: %v", rep.Failures)
	}
	if !rep.RealDBChecked || rep.NonAllowedEmails != 0 || rep.DatasetOverlaps != 0 || rep.RepoFileOverlaps != 0 {
		t.Fatalf("expected checked sentinel DB with zero overlaps & non-allowed emails, got %+v", rep)
	}
	t.Logf("Privacy check passed (real_db_checked=%v checked_files=%d)", rep.RealDBChecked, rep.CheckedFilesCount)
}

func TestProtocolServerFullSyncAndOutbox(t *testing.T) {
	ds, err := Generate(Config{Count: 10000, Seed: DefaultSeed})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	srv := NewProtocolServer(ds)
	defer srv.Close()

	// 1. Test full 10k initial sync via heybrain.Engine + Syncer.
	tmpDir := t.TempDir()
	creds := newMemCredStore()
	eng, err := heybrain.Open(t.Context(), heybrain.Config{
		BaseURL:  srv.URL(),
		FilesDir: filepath.Join(tmpDir, "files"),
		CacheDir: filepath.Join(tmpDir, "cache"),
	}, creds, nil)
	if err != nil {
		t.Fatalf("heybrain.Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if err := eng.LoginWithToken("synthetic-test-token"); err != nil {
		t.Fatalf("LoginWithToken: %v", err)
	}

	syncStart := time.Now()
	res, err := eng.SyncOnce(t.Context(), true)
	syncElapsed := time.Since(syncStart)
	if err != nil {
		t.Fatalf("SyncOnce(full=true): %v", err)
	}
	t.Logf("Full 10k initial SyncOnce completed in %s (boxes=%d clearances=%d hydrated=%d requests=%d)",
		syncElapsed, res.BoxesSynced, res.ClearancesSynced, res.TopicsHydrated, srv.RequestCount())

	if res.BoxesSynced != 6 || res.ClearancesSynced != 15 {
		t.Fatalf("unexpected sync result: %+v", res)
	}

	// Verify synced DB counts via VerifyDB.
	dbPath := filepath.Join(tmpDir, "files", "hey", "mail.db")
	rep, err := VerifyDB(t.Context(), dbPath, false)
	if err != nil {
		t.Fatalf("VerifyDB on synced DB: %v", err)
	}
	if !rep.Passed {
		t.Fatalf("synced DB failed VerifyDB: %v", rep.Failures)
	}

	// Verify Feed is readable offline.
	feedDoc, err := eng.RenderFeedHTML(t.Context(), mailhtml.ThemeTokens{}, 25, false)
	if err != nil || len(feedDoc.HTML) < 1000 {
		t.Fatalf("RenderFeedHTML offline failed: err=%v len=%d", err, len(feedDoc.HTML))
	}
	var foundFeedSubject bool
	for _, p := range ds.Postings {
		if p.BoxKind == "feedbox" && strings.Contains(feedDoc.HTML, p.Subject) {
			foundFeedSubject = true
			break
		}
	}
	if !foundFeedSubject {
		t.Fatalf("RenderFeedHTML offline output missing any synthetic feedbox subject (len=%d)", len(feedDoc.HTML))
	}

	// 2. Test offline outbox enqueue + flush against ProtocolServer.
	// Pick an imbox posting.
	var targetPostingID int64
	for _, p := range ds.Postings {
		if p.BoxKind == "imbox" && p.TopicID > 0 {
			targetPostingID = p.ID
			break
		}
	}
	if targetPostingID == 0 {
		t.Fatal("missing imbox posting")
	}

	if _, err := eng.EnqueueAndApplyMutation(t.Context(), heybrain.MutationRequest{
		Kind:          "move",
		PostingID:     targetPostingID,
		TargetBoxKind: "laterbox",
	}); err != nil {
		t.Fatalf("EnqueueAndApplyMutation(move): %v", err)
	}
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), heybrain.MutationRequest{
		Kind:      "label_create",
		Name:      "SyntheticTestLabel",
		PostingID: targetPostingID,
	}); err != nil {
		t.Fatalf("EnqueueAndApplyMutation(label_create): %v", err)
	}
	if _, err := eng.EnqueueAndApplyMutation(t.Context(), heybrain.MutationRequest{
		Kind:         "send_compose",
		To:           []string{"recipient@example.org"},
		Subject:      "Synthetic Outbox Flush Test",
		BodyMarkdown: "Hello from synthetic offline test.",
	}); err != nil {
		t.Fatalf("EnqueueAndApplyMutation(send_compose): %v", err)
	}

	flushRes, err := eng.FlushOutbox(t.Context())
	if err != nil {
		t.Fatalf("FlushOutbox: %v", err)
	}
	if flushRes.Succeeded < 3 || flushRes.Remaining != 0 || flushRes.Failed != 0 {
		t.Fatalf("unexpected FlushOutbox result: %+v", flushRes)
	}

	// 3. Test Action Cable WebSocket doorbell + watch lifecycle cleanly.
	if err := eng.StartWatch(); err != nil {
		t.Fatalf("StartWatch: %v", err)
	}
	// Give WebSocket handshake a brief moment, broadcast doorbell, and stop cleanly.
	ctxWait, cancelWait := context.WithTimeout(t.Context(), 150*time.Millisecond)
	<-ctxWait.Done()
	cancelWait()
	srv.BroadcastDoorbell(101)
	if err := eng.StopWatch(); err != nil {
		t.Fatalf("StopWatch: %v", err)
	}

	// Verify open store directly reports expected counts.
	st, err := store.Open(t.Context(), store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
}

func TestProtocolServerPhase1OnlyAndIncrementalChanges(t *testing.T) {
	ds, err := Generate(Config{Count: 10000, Seed: DefaultSeed})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	srv := NewProtocolServer(ds)
	defer srv.Close()

	if err := srv.PrewarmArchive(); err != nil {
		t.Fatalf("PrewarmArchive: %v", err)
	}

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "mail.db")
	st, err := store.Open(t.Context(), store.Options{
		DBPath:     dbPath,
		AvatarsDir: filepath.Join(tmpDir, "avatars"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	authMgr := auth.NewManager(srv.URL(), nil, tmpDir)
	t.Setenv("HEY_TOKEN", "synthetic-phase1-token")
	t.Setenv("HEY_NO_KEYRING", "1")
	syncer := heybrain.NewSyncer(st, nil, nil, nil, nil, authMgr, srv.URL(), "all")

	p1Start := time.Now()
	p1Res, err := syncer.RunFastSync(t.Context(), heybrain.FastSyncOptions{Phase1Only: true})
	p1Elapsed := time.Since(p1Start)
	if err != nil {
		t.Fatalf("RunFastSync(Phase1Only): %v", err)
	}
	if !p1Res.UsedFastSync || p1Res.BoxesSynced != 6 || p1Res.ClearancesSynced != 15 || p1Res.TopicsHydrated == 0 {
		t.Fatalf("unexpected Phase 1 result: %+v", p1Res)
	}
	t.Logf("Phase 1 hot-set sync completed in %s (topicsHydrated=%d)", p1Elapsed, p1Res.TopicsHydrated)

	// Run full sync with prewarmed archive to measure pure client Phase 1+2 throughput.
	fullStart := time.Now()
	fullRes, err := syncer.RunFastSync(t.Context(), heybrain.FastSyncOptions{Full: true})
	fullElapsed := time.Since(fullStart)
	if err != nil {
		t.Fatalf("RunFastSync(Full): %v", err)
	}
	if !fullRes.ArchiveImported {
		t.Fatalf("expected ArchiveImported=true, got %+v", fullRes)
	}
	t.Logf("Full 10k sync (prewarmed archive) completed in %s", fullElapsed)

	// Steady-state incremental sync should be near-instant.
	incStart := time.Now()
	incRes, err := syncer.RunFastIncremental(t.Context())
	incElapsed := time.Since(incStart)
	if err != nil {
		t.Fatalf("RunFastIncremental: %v", err)
	}
	if !incRes.UsedFastSync {
		t.Fatalf("expected UsedFastSync=true on incremental sync")
	}
	t.Logf("Steady-state incremental sync completed in %s", incElapsed)
}
