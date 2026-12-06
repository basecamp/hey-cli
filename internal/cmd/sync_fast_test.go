package cmd

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/basecamp/hey-cli/internal/auth"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/store"
)

func buildTestArchiveGZ(t *testing.T, lines []any) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	for _, line := range lines {
		b, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = gz.Write(append(b, '\n'))
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestTwoPhaseFastSyncEndToEndAndSteadyStateIncremental(t *testing.T) {
	t.Setenv("HEY_TOKEN", "secret-hey-token")
	t.Setenv("HEY_NO_KEYRING", "1")
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	dbPath := filepath.Join(dataHome, "hey", "mail.db")

	var (
		s3SawAuthHeader  atomic.Bool
		s3Downloads      atomic.Int32
		snapshotCalls    atomic.Int32
		exportCreateHits atomic.Int32
		exportPollHits   atomic.Int32
		folderPostHits   atomic.Int32
		entriesCalls     atomic.Int32
		changesCalls     atomic.Int32
		steadyMode       atomic.Bool
		conflictOnce     atomic.Bool
	)

	archiveBytes := buildTestArchiveGZ(t, []any{
		map[string]any{"t": "header", "v": 1, "server_time": "2026-12-06T12:00:00.000Z", "changes_since": "2026-12-06T11:59:30.000Z", "changes_version": 1},
		map[string]any{"t": "box", "id": 11, "account_id": 1001, "kind": "imbox", "name": "Imbox"},
		map[string]any{"t": "box", "id": 12, "account_id": 1001, "kind": "trailbox", "name": "Paper Trail"},
		map[string]any{"t": "folder", "id": 50, "name": "Receipts", "created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z"},
		// Stale version of Phase 1 posting 1001 (Phase 1 has seen=true, archive has seen=false -> must NOT clobber!).
		map[string]any{
			"t": "posting", "id": 1001, "account_id": 1001, "box_id": 11, "box_kind": "imbox", "topic_id": 5001,
			"kind": "topic", "name": "Stale Phase 1", "seen": false, "active_at": "2026-12-06T10:00:00Z",
			"created_at": "2026-12-06T10:00:00Z", "visible_entry_count": 1, "folder_ids": []int{},
		},
		// Historical archive-only posting 1003 (older email in Paper Trail, labeled 50).
		map[string]any{
			"t": "posting", "id": 1003, "account_id": 1001, "box_id": 12, "box_kind": "trailbox", "topic_id": 5003,
			"kind": "topic", "name": "Old tax receipt", "summary": "2025 filing", "seen": true,
			"active_at": "2025-04-15T08:00:00Z", "created_at": "2025-04-15T08:00:00Z", "visible_entry_count": 1,
			"folder_ids": []int{50},
			"creator":    map[string]any{"id": 203, "name": "IRS Bot", "email_address": "tax@example.gov"},
		},
		// Posting 1004 present in archive, but deleted before catch-up!
		map[string]any{
			"t": "posting", "id": 1004, "account_id": 1001, "box_id": 11, "box_kind": "imbox", "topic_id": 5004,
			"kind": "topic", "name": "Deleted during export", "seen": false,
			"active_at": "2026-12-06T09:00:00Z", "created_at": "2026-12-06T09:00:00Z", "visible_entry_count": 1,
		},
		map[string]any{
			"t": "entry", "id": 7003, "topic_id": 5003, "account_id": 1001, "kind": "message",
			"subject": "Old tax receipt", "content": "<p>Refund confirmation <b>TAX777</b></p>",
			"created_at": "2025-04-15T08:00:00Z",
		},
		map[string]any{"t": "footer", "posting_count": 3, "entry_count": 1},
	})

	// Separate S3 mock server to verify NO Authorization header leaks to S3.
	s3Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			s3SawAuthHeader.Store(true)
			http.Error(w, "auth leaked to S3", http.StatusBadRequest)
			return
		}
		s3Downloads.Add(1)
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(archiveBytes)
	}))
	defer s3Server.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-hey-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1001,"name":"Personal","purpose":"personal","status":"active"}]}`))

		case "/sync/snapshot.json":
			snapshotCalls.Add(1)
			_, _ = w.Write([]byte(`{
				"server_time": "2026-12-06T12:00:00.000Z",
				"changes_since": "2026-12-06T11:59:30.000Z",
				"changes_version": 1,
				"identity": {"id": 10, "name": "Ada", "primary_contact": {"id": 100, "name": "Ada", "email_address": "ada@example.com"}},
				"accounts": [{"id": 1001, "name": "Personal", "purpose": "personal", "status": "active", "user_id": 1}],
				"boxes": [
					{"id": 11, "account_id": 1001, "kind": "imbox", "name": "Imbox"},
					{"id": 12, "account_id": 1001, "kind": "trailbox", "name": "Paper Trail"}
				],
				"folders": [
					{"id": 50, "name": "Receipts", "created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z"}
				],
				"clearances": {
					"items": [{
						"id": 901, "account_id": 1001, "status": "pending", "created_at": "2026-12-06T11:00:00Z",
						"petitioner": {"id": 301, "name": "Grace", "email_address": "grace@example.org"},
						"most_recent_entry": {"id": 601, "topic_id": 5099, "subject": "Screener hi", "summary": "First email"}
					}],
					"truncated": false
				}
			}`))

		case "/sync/boxes/11/postings.json":
			_, _ = w.Write([]byte(`{
				"box_id": 11, "box_kind": "imbox", "has_more": false,
				"postings": [{
					"id": 1001, "account_id": 1001, "box_id": 11, "box_kind": "imbox", "topic_id": 5001,
					"kind": "topic", "name": "Fresh Phase 1", "summary": "Latest", "seen": true,
					"active_at": "2026-12-06T12:00:00Z", "created_at": "2026-12-06T12:00:00Z", "visible_entry_count": 2,
					"folder_ids": [50],
					"creator": {"id": 201, "name": "Linus", "email_address": "linus@example.com"}
				}]
			}`))

		case "/sync/boxes/12/postings.json":
			_, _ = w.Write([]byte(`{"box_id": 12, "box_kind": "trailbox", "has_more": true, "next_cursor": "trail-p2", "postings": []}`))

		case "/sync/folders/postings.json":
			folderPostHits.Add(1)
			_, _ = w.Write([]byte(`{
				"folder_ids": [50],
				"postings": [{
					"id": 1002, "account_id": 1001, "box_id": 12, "box_kind": "trailbox", "topic_id": 5002,
					"kind": "topic", "name": "Recent labeled receipt", "seen": true,
					"active_at": "2026-12-04T12:00:00Z", "created_at": "2026-12-04T12:00:00Z", "visible_entry_count": 1,
					"folder_ids": [50],
					"creator": {"id": 202, "name": "Stripe", "email_address": "receipts@stripe.test"}
				}]
			}`))

		case "/sync/entries.json":
			entriesCalls.Add(1)
			rawIDs := r.URL.Query().Get("topic_ids")
			afterID := r.URL.Query().Get("after_id")

			// Test multi-page topic pagination for topic 5001 AND remaining_topic_ids split!
			if rawIDs == "5001" && afterID == "7001" {
				_, _ = w.Write([]byte(`{
					"topics": [{
						"topic_id": 5001, "account_id": 1001, "complete": true, "next_after_id": null,
						"entries": [{"id": 7002, "topic_id": 5001, "kind": "message", "subject": "Fresh Phase 1", "content": "<p>Second reply in thread</p>", "created_at": "2026-12-06T12:00:00Z"}]
					}],
					"omitted_topic_ids": [], "remaining_topic_ids": []
				}`))
				return
			}

			var topics []map[string]any
			var remaining []int64
			for _, tok := range strings.Split(rawIDs, ",") {
				switch strings.TrimSpace(tok) {
				case "5001":
					topics = append(topics, map[string]any{
						"topic_id": 5001, "account_id": 1001, "complete": false, "next_after_id": 7001,
						"entries": []any{map[string]any{"id": 7001, "topic_id": 5001, "kind": "message", "subject": "Fresh Phase 1", "content": "<p>First msg</p>", "created_at": "2026-12-06T11:00:00Z"}},
					})
				case "5002":
					// Defer 5002 on first multi-topic request to exercise remaining_topic_ids re-queue!
					if strings.Contains(rawIDs, ",") {
						remaining = append(remaining, 5002)
					} else {
						topics = append(topics, map[string]any{
							"topic_id": 5002, "account_id": 1001, "complete": true,
							"entries": []any{map[string]any{"id": 70020, "topic_id": 5002, "kind": "message", "subject": "Recent labeled receipt", "content": "<p>Paid $42</p>", "created_at": "2026-12-04T12:00:00Z"}},
						})
					}
				case "5099":
					topics = append(topics, map[string]any{
						"topic_id": 5099, "account_id": 1001, "complete": true,
						"entries": []any{map[string]any{"id": 7099, "topic_id": 5099, "kind": "message", "subject": "Screener hi", "content": "<p>Screener body</p>", "created_at": "2026-12-06T11:00:00Z"}},
					})
				case "5005":
					topics = append(topics, map[string]any{
						"topic_id": 5005, "account_id": 1001, "complete": true,
						"entries": []any{map[string]any{"id": 7005, "topic_id": 5005, "kind": "message", "subject": "Arrived during export", "content": "<p>Brand new live arrival</p>", "created_at": "2026-12-06T12:01:00Z"}},
					})
				case "5006":
					topics = append(topics, map[string]any{
						"topic_id": 5006, "account_id": 1001, "complete": true,
						"entries": []any{map[string]any{"id": 7006, "topic_id": 5006, "kind": "message", "subject": "Steady incremental", "content": "<p>Steady state body</p>", "created_at": "2026-12-06T12:10:00Z"}},
					})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"topics":              topics,
				"omitted_topic_ids":   []int64{},
				"remaining_topic_ids": remaining,
			})

		case "/sync/exports.json":
			exportCreateHits.Add(1)
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id": 77, "status": "pending", "changes_since": "2026-12-06T11:59:30.000Z", "changes_version": 1}`))

		case "/sync/exports/77.json":
			poll := exportPollHits.Add(1)
			if poll == 1 {
				_, _ = w.Write([]byte(`{"id": 77, "status": "processing", "changes_since": "2026-12-06T11:59:30.000Z", "changes_version": 1}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"id": 77, "status": "processed", "changes_since": "2026-12-06T11:59:30.000Z", "changes_version": 1, "posting_count": 3, "entry_count": 1, "download_url": "%s/exports/77.ndjson.gz?sig=abc"}`, s3Server.URL)

		case "/sync/changes.json":
			changesCalls.Add(1)
			if conflictOnce.CompareAndSwap(true, false) {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error": "full_sync_required", "reason": "since_too_old"}`))
				return
			}
			if steadyMode.Load() {
				_, _ = w.Write([]byte(`{
					"next_since": "2026-12-06T12:10:00.000Z",
					"postings": {
						"upserted": [{
							"id": 1006, "account_id": 1001, "box_id": 11, "box_kind": "imbox", "topic_id": 5006,
							"kind": "topic", "name": "Steady incremental", "seen": false,
							"active_at": "2026-12-06T12:10:00Z", "created_at": "2026-12-06T12:10:00Z", "visible_entry_count": 1,
							"folder_ids": []
						}],
						"deleted": []
					},
					"folders": {"upserted": [], "all_ids": [50]},
					"clearances": {"upserted": [], "pending_ids": [], "truncated": false}
				}`))
				return
			}
			// Mandatory catch-up after export: adds posting 1005, deletes posting 1004, clears Screener 901!
			_, _ = w.Write([]byte(`{
				"next_since": "2026-12-06T12:02:00.000Z",
				"postings": {
					"upserted": [{
						"id": 1005, "account_id": 1001, "box_id": 11, "box_kind": "imbox", "topic_id": 5005,
						"kind": "topic", "name": "Arrived during export", "seen": false,
						"active_at": "2026-12-06T12:01:00Z", "created_at": "2026-12-06T12:01:00Z", "visible_entry_count": 1,
						"folder_ids": [50]
					}],
					"deleted": [{"id": 1004, "box_id": 11, "reason": "destroyed", "deleted_at": "2026-12-06T12:00:30.000Z"}]
				},
				"folders": {"upserted": [], "all_ids": [50]},
				"clearances": {"upserted": [], "pending_ids": [], "truncated": false}
			}`))

		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	cfg = config.Defaults()
	cfg.BaseURL = apiServer.URL
	authMgr = auth.NewManager(apiServer.URL, apiServer.Client(), t.TempDir())
	initSDK(authMgr, apiServer.URL)

	s, err := store.Open(t.Context(), store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	engine := newSyncEngine(s, rootSDK, sdk, authMgr, cfg)
	engine.exportPollBase = 2 * time.Millisecond

	// 1. Run full Two-Phase Fast Sync.
	res, err := engine.runFastSync(t.Context(), fastSyncOptions{})
	if err != nil {
		t.Fatalf("runFastSync: %v", err)
	}
	if !res.UsedFastSync || !res.ArchiveImported {
		t.Fatalf("expected UsedFastSync & ArchiveImported, got %+v", res)
	}
	if s3SawAuthHeader.Load() {
		t.Fatal("Authorization/Cookie header leaked to S3 download_url!")
	}
	if s3Downloads.Load() != 1 || exportCreateHits.Load() != 1 || exportPollHits.Load() < 2 || folderPostHits.Load() != 1 {
		t.Fatalf("unexpected call counts: s3=%d create=%d poll=%d folderPost=%d",
			s3Downloads.Load(), exportCreateHits.Load(), exportPollHits.Load(), folderPostHits.Load())
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawDB.Close() }()

	// Posting 1001 kept Phase 1 seen=true + both multi-page entries (7001, 7002).
	p1, ok, _ := s.PostingByTopicID(t.Context(), 5001)
	if !ok || !p1.Seen || p1.Subject != "Fresh Phase 1" || !p1.Hydrated {
		t.Fatalf("posting 1001 = ok=%v %+v", ok, p1)
	}
	var cnt5001 int
	_ = rawDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM entries WHERE topic_id = 5001 AND has_body = 1`).Scan(&cnt5001)
	if cnt5001 != 2 {
		t.Fatalf("topic 5001 entry count = %d, want 2 (multi-page after_id pagination)", cnt5001)
	}

	// Phase 1 folder posting 1002 hydrated via remaining_topic_ids re-queue.
	p2, ok, _ := s.PostingByTopicID(t.Context(), 5002)
	if !ok || !p2.Hydrated {
		t.Fatalf("folder posting 1002 not hydrated: ok=%v %+v", ok, p2)
	}

	// Historical archive posting 1003 imported, labeled [50], and searchable in FTS5!
	p3, ok, _ := s.PostingByTopicID(t.Context(), 5003)
	if !ok || !p3.Hydrated {
		t.Fatalf("archive posting 1003 missing/unhydrated: ok=%v %+v", ok, p3)
	}
	var ftsMatch int64
	if err := rawDB.QueryRowContext(t.Context(), `SELECT topic_id FROM mail_fts WHERE mail_fts MATCH 'TAX777'`).Scan(&ftsMatch); err != nil || ftsMatch != 5003 {
		t.Fatalf("archive FTS5 search failed: topic=%d err=%v", ftsMatch, err)
	}

	// Catch-up deleted posting 1004, added & hydrated posting 1005, pruned clearance 901, marked boxes fully_synced=1!
	if _, exists, _ := s.PostingByTopicID(t.Context(), 5004); exists {
		t.Fatal("catch-up did not delete posting 1004")
	}
	p5, ok, _ := s.PostingByTopicID(t.Context(), 5005)
	if !ok || !p5.Hydrated {
		t.Fatalf("catch-up posting 1005 not hydrated: ok=%v %+v", ok, p5)
	}
	var clrCount int
	_ = rawDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM clearances`).Scan(&clrCount)
	if clrCount != 0 {
		t.Fatalf("catch-up did not prune cleared Screener clearance 901, count=%d", clrCount)
	}
	b12, _, _ := s.BoxByID(t.Context(), 12)
	if !b12.FullySynced {
		t.Fatalf("expected box 12 fully_synced=1 after catch-up, got %+v", b12)
	}
	if since, _ := s.GetMeta(t.Context(), "sync_changes_since"); since != "2026-12-06T12:02:00.000Z" {
		t.Fatalf("sync_changes_since = %q", since)
	}
	if replay, _ := s.GetMeta(t.Context(), "archive_replay_since"); replay != "" {
		t.Fatalf("archive_replay_since should be cleared after catch-up, got %q", replay)
	}

	// 2. Steady-state incremental sync: must NOT call snapshot or exports, only changes + entries!
	steadyMode.Store(true)
	prevSnapshots, prevExports := snapshotCalls.Load(), exportCreateHits.Load()
	incRes, err := engine.runFastSync(t.Context(), fastSyncOptions{})
	if err != nil {
		t.Fatalf("steady-state runFastSync: %v", err)
	}
	if !incRes.UsedFastSync || snapshotCalls.Load() != prevSnapshots || exportCreateHits.Load() != prevExports {
		t.Fatalf("steady-state sync unexpectedly called snapshot/exports: snap %d->%d exp %d->%d",
			prevSnapshots, snapshotCalls.Load(), prevExports, exportCreateHits.Load())
	}
	p6, ok, _ := s.PostingByTopicID(t.Context(), 5006)
	if !ok || !p6.Hydrated {
		t.Fatalf("steady-state posting 1006 not hydrated: ok=%v %+v", ok, p6)
	}
	if since, _ := s.GetMeta(t.Context(), "sync_changes_since"); since != "2026-12-06T12:10:00.000Z" {
		t.Fatalf("steady-state sync_changes_since = %q", since)
	}

	// 3. 409 full_sync_required from /sync/changes.json automatically triggers fresh two-phase sync!
	conflictOnce.Store(true)
	prevSnapshots = snapshotCalls.Load()
	if _, err := engine.runFastSync(t.Context(), fastSyncOptions{}); err != nil {
		t.Fatalf("409 resync failed: %v", err)
	}
	if snapshotCalls.Load() <= prevSnapshots {
		t.Fatal("expected 409 full_sync_required to trigger fresh snapshot")
	}
}

func TestTwoPhaseFastSyncExport403FallsBackToBoxPaginationAndPhase1Only(t *testing.T) {
	t.Setenv("HEY_TOKEN", "ro-token")
	t.Setenv("HEY_NO_KEYRING", "1")
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	dbPath := filepath.Join(dataHome, "hey", "mail.db")

	var boxPage2Hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sync/snapshot.json":
			_, _ = w.Write([]byte(`{
				"server_time": "2026-12-06T12:00:00.000Z",
				"changes_since": "2026-12-06T11:59:30.000Z",
				"changes_version": 1,
				"identity": {"id": 10, "name": "Ada", "primary_contact": {"id": 100, "name": "Ada", "email_address": "ada@example.com"}},
				"accounts": [{"id": 1001, "name": "Personal", "purpose": "personal", "status": "active"}],
				"boxes": [{"id": 12, "account_id": 1001, "kind": "feedbox", "name": "The Feed"}],
				"folders": [],
				"clearances": {"items": [], "truncated": false}
			}`))
		case "/sync/exports.json":
			// Simulate read-only token returning 403 Forbidden.
			http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		case "/sync/boxes/12/postings.json":
			if r.URL.Query().Get("cursor") == "feed-p2" {
				boxPage2Hits.Add(1)
				_, _ = w.Write([]byte(`{
					"box_id": 12, "box_kind": "feedbox", "has_more": false,
					"postings": [{"id": 2002, "account_id": 1001, "box_id": 12, "box_kind": "feedbox", "topic_id": 6002, "kind": "topic", "name": "Older Feed", "active_at": "2026-11-01T00:00:00Z", "created_at": "2026-11-01T00:00:00Z", "visible_entry_count": 1}]
				}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"box_id": 12, "box_kind": "feedbox", "has_more": true, "next_cursor": "feed-p2",
				"postings": [{"id": 2001, "account_id": 1001, "box_id": 12, "box_kind": "feedbox", "topic_id": 6001, "kind": "topic", "name": "Recent Feed", "active_at": "2026-12-06T00:00:00Z", "created_at": "2026-12-06T00:00:00Z", "visible_entry_count": 1}]
			}`))
		case "/sync/entries.json":
			var topics []map[string]any
			for _, tok := range strings.Split(r.URL.Query().Get("topic_ids"), ",") {
				switch strings.TrimSpace(tok) {
				case "6001":
					topics = append(topics, map[string]any{"topic_id": 6001, "account_id": 1001, "complete": true, "entries": []any{map[string]any{"id": 8001, "topic_id": 6001, "content": "<p>Recent feed body</p>"}}})
				case "6002":
					topics = append(topics, map[string]any{"topic_id": 6002, "account_id": 1001, "complete": true, "entries": []any{map[string]any{"id": 8002, "topic_id": 6002, "content": "<p>Older feed body</p>"}}})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"topics": topics, "omitted_topic_ids": []int64{}, "remaining_topic_ids": []int64{}})
		case "/sync/changes.json":
			_, _ = w.Write([]byte(`{"next_since":"2026-12-06T12:00:30.000Z","postings":{"upserted":[],"deleted":[]},"folders":{"upserted":[],"all_ids":[]},"clearances":{"upserted":[],"pending_ids":[],"truncated":false}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg = config.Defaults()
	cfg.BaseURL = server.URL
	authMgr = auth.NewManager(server.URL, server.Client(), t.TempDir())
	initSDK(authMgr, server.URL)

	s, err := store.Open(t.Context(), store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	engine := newSyncEngine(s, rootSDK, sdk, authMgr, cfg)

	// --phase1-only hydrates recent page 1 without walking page 2.
	p1Res, err := engine.runFastSync(t.Context(), fastSyncOptions{Phase1Only: true})
	if err != nil || !p1Res.UsedFastSync {
		t.Fatalf("phase1-only failed: res=%+v err=%v", p1Res, err)
	}
	if boxPage2Hits.Load() != 0 {
		t.Fatalf("phase1-only should not paginate page 2, hits=%d", boxPage2Hits.Load())
	}
	if p, ok, _ := s.PostingByTopicID(t.Context(), 6001); !ok || !p.Hydrated {
		t.Fatalf("phase1 posting 2001 not hydrated: ok=%v %+v", ok, p)
	}

	// Full run with 403 export falls back cleanly to paginating page 2 + batch hydrating 6002.
	res, err := engine.runFastSync(t.Context(), fastSyncOptions{})
	if err != nil || !res.UsedFastSync {
		t.Fatalf("403 fallback runFastSync failed: res=%+v err=%v", res, err)
	}
	if boxPage2Hits.Load() != 1 {
		t.Fatalf("expected 1 fallback box page 2 hit, got %d", boxPage2Hits.Load())
	}
	if p, ok, _ := s.PostingByTopicID(t.Context(), 6002); !ok || !p.Hydrated {
		t.Fatalf("fallback posting 2002 not hydrated: ok=%v %+v", ok, p)
	}
	if b, _, _ := s.BoxByID(t.Context(), 12); !b.FullySynced {
		t.Fatalf("expected box 12 fully_synced=1 after fallback, got %+v", b)
	}
}

func TestLabelWriteThroughUpdatesLocalStore(t *testing.T) {
	t.Setenv("HEY_TOKEN", "test-token")
	t.Setenv("HEY_NO_KEYRING", "1")
	t.Setenv("HEY_BASE_URL", "")
	cfgHome := t.TempDir()
	dataHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_STATE_HOME", cfgHome)
	t.Setenv("XDG_CACHE_HOME", cfgHome)
	t.Setenv("XDG_DATA_HOME", dataHome)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "filing"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "filing"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "folder"):
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && r.URL.Path == "/my/navigation.json":
			_, _ = w.Write([]byte(`{"items":[{"title":"Labels","icon":{"name":"folders"},"menu_items":[{"title":"Travel","app_url":"/folders/88"}]}]}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()

	// Seed bound local store so writeThroughStore activates.
	s, err := store.Open(t.Context(), store.Options{DBPath: filepath.Join(dataHome, "hey", "mail.db")})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.BindIdentity(t.Context(), server.URL, 10, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceFolders(t.Context(), []store.FolderRecord{{ID: 50, Name: "Receipts"}}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	runLabel := func(args ...string) {
		t.Helper()
		root := newRootCmd()
		var out, errBuf bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&errBuf)
		root.SetArgs(append([]string{"--base-url", server.URL, "--json"}, args...))
		if err := root.Execute(); err != nil {
			t.Fatalf("hey %v failed: %v (stderr=%s)", args, err, errBuf.String())
		}
	}

	runLabel("label", "add", "1001", "--to", "50")
	s, _ = store.Open(t.Context(), store.Options{DBPath: filepath.Join(dataHome, "hey", "mail.db")})
	fids, _ := s.PostingFolderIDs(t.Context(), 1001)
	_ = s.Close()
	if len(fids) != 1 || fids[0] != 50 {
		t.Fatalf("after label add: posting_folders = %v, want [50]", fids)
	}

	runLabel("label", "create", "Travel", "1001")
	s, _ = store.Open(t.Context(), store.Options{DBPath: filepath.Join(dataHome, "hey", "mail.db")})
	fids, _ = s.PostingFolderIDs(t.Context(), 1001)
	folders, _ := s.Folders(t.Context())
	_ = s.Close()
	if len(fids) != 2 || fids[0] != 50 || fids[1] != 88 {
		t.Fatalf("after label create: posting_folders = %v, want [50 88]", fids)
	}
	if len(folders) != 2 {
		t.Fatalf("after label create: folders = %+v, want 2", folders)
	}

	runLabel("label", "remove", "1001", "--from", "50")
	s, _ = store.Open(t.Context(), store.Options{DBPath: filepath.Join(dataHome, "hey", "mail.db")})
	fids, _ = s.PostingFolderIDs(t.Context(), 1001)
	_ = s.Close()
	if len(fids) != 1 || fids[0] != 88 {
		t.Fatalf("after label remove 50: posting_folders = %v, want [88]", fids)
	}

	runLabel("label", "remove", "1001", "--from", "all")
	s, _ = store.Open(t.Context(), store.Options{DBPath: filepath.Join(dataHome, "hey", "mail.db")})
	fids, _ = s.PostingFolderIDs(t.Context(), 1001)
	_ = s.Close()
	if len(fids) != 0 {
		t.Fatalf("after label remove all: posting_folders = %v, want []", fids)
	}
}
