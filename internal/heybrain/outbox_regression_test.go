package heybrain

import (
	"net"
	"testing"
	"time"
)

// Regression test: queueing a compose while offline (unreachable server) and
// cleanly shutting down Engine while ScheduleOutboxFlush is active must NOT
// drop the pending outbox item or duplicate it into DraftStore.
func TestOutboxCleanShutdownWhileOfflineDoesNotDropOrDuplicateSend(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()
	offlineURL := "http://" + closedAddr

	filesDir := t.TempDir()
	cacheDir := t.TempDir()
	creds := newMemCredStore()

	eng, err := Open(t.Context(), Config{BaseURL: offlineURL, FilesDir: filesDir, CacheDir: cacheDir}, creds, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.LoginWithToken("tok"); err != nil {
		t.Fatal(err)
	}

	res, err := eng.EnqueueAndApplyMutation(t.Context(), MutationRequest{
		Kind:         "send_compose",
		To:           []string{"alice@example.com"},
		Subject:      "Offline Queued Email",
		BodyMarkdown: "Must survive clean shutdown while offline",
	})
	if err != nil {
		t.Fatalf("EnqueueAndApplyMutation: %v", err)
	}
	if res.TempPostingID >= 0 {
		t.Fatalf("expected negative TempPostingID, got %d", res.TempPostingID)
	}

	eng.ScheduleOutboxFlush()
	time.Sleep(150 * time.Millisecond)

	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	eng2, err := Open(t.Context(), Config{BaseURL: offlineURL, FilesDir: filesDir, CacheDir: cacheDir}, creds, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng2.Close() }()

	cnt, err := eng2.PendingOutboxCount(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	drafts, err := eng2.ListLocalDrafts()
	if err != nil {
		t.Fatal(err)
	}
	if cnt != 1 {
		t.Fatalf("PendingOutboxCount after clean offline shutdown = %d, want 1 (drafts=%d)", cnt, len(drafts))
	}
	if len(drafts) != 0 {
		t.Fatalf("ListLocalDrafts after clean offline shutdown = %d drafts (%+v), want 0", len(drafts), drafts)
	}
}
