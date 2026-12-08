package store

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
)

func TestSyncAvatarsAuthOriginRedirectAndPropagation(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)

	var cdnAuthHeader atomic.Value
	cdnServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnAuthHeader.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG\r\n\x1a\nfake-png-bytes"))
	}))
	defer cdnServer.Close()

	var sameOriginCalls atomic.Int32
	var sameOriginAuth atomic.Value
	originServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/avatar/redirect":
			http.Redirect(w, r, cdnServer.URL+"/signed.png", http.StatusFound)
		case "/avatar/direct.jpg":
			sameOriginCalls.Add(1)
			sameOriginAuth.Store(r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("fake-jpg-bytes"))
		case "/avatar/user.svg":
			w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
			_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`))
		case "/avatar/bad-type":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>not an image</html>"))
		case "/avatar/too-big":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(bytes.Repeat([]byte("A"), maxAvatarBytes+10))
		default:
			http.NotFound(w, r)
		}
	}))
	defer originServer.Close()

	redirectURL := originServer.URL + "/avatar/redirect"
	directURL := originServer.URL + "/avatar/direct.jpg"
	userURL := originServer.URL + "/avatar/user.svg"
	badTypeURL := originServer.URL + "/avatar/bad-type"
	tooBigURL := originServer.URL + "/avatar/too-big"
	missingURL := originServer.URL + "/avatar/404.png"

	if err := s.SetMeta(ctx, "user_avatar_url", userURL); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitBoxPage(ctx, BoxPageCommit{
		Postings: []PostingRecord{
			{ID: 10, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 100, Subject: "Redirect", SenderAvatarURL: redirectURL},
			{ID: 11, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 101, Subject: "Bad", SenderAvatarURL: badTypeURL},
			{ID: 12, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 102, Subject: "Big", SenderAvatarURL: tooBigURL},
			{ID: 13, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 103, Subject: "Missing", SenderAvatarURL: missingURL},
			{ID: 14, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 104, Subject: "Data", SenderAvatarURL: "data:image/png;base64,AAAA"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveTopicEntries(ctx, 100, []EntryRecord{
		{ID: 20, TopicID: 100, AccountID: 1, SenderAvatarURL: redirectURL},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceClearances(ctx, 1, []ClearanceRecord{
		{ID: 30, AccountID: 1, TopicID: 200, SenderAvatarURL: directURL},
	}); err != nil {
		t.Fatal(err)
	}

	stats, err := s.SyncAvatars(ctx, AvatarSyncOptions{
		BaseURL: originServer.URL,
		Authenticate: func(_ context.Context, req *http.Request) error {
			req.Header.Set("Authorization", "Bearer secret-token")
			return nil
		},
	})
	if err != nil {
		t.Fatalf("SyncAvatars: %v", err)
	}
	if stats.Downloaded != 3 || stats.Failed != 3 {
		t.Fatalf("stats = %#v, want Downloaded=3 Failed=3", stats)
	}

	if got, _ := sameOriginAuth.Load().(string); got != "Bearer secret-token" {
		t.Fatalf("same-origin Authorization = %q, want Bearer secret-token", got)
	}
	if got, _ := cdnAuthHeader.Load().(string); got != "" {
		t.Fatalf("cross-origin redirect leaked Authorization = %q", got)
	}

	wantRedirectFile := AvatarFilename(redirectURL, "image/png")
	wantDirectFile := AvatarFilename(directURL, "image/jpeg")
	wantUserFile := AvatarFilename(userURL, "image/svg+xml")

	p, _, _ := s.PostingByTopicID(ctx, 100)
	if p.SenderAvatarPath != wantRedirectFile {
		t.Fatalf("posting.SenderAvatarPath = %q, want %q", p.SenderAvatarPath, wantRedirectFile)
	}
	var entryPath, clearancePath string
	_ = s.db.QueryRowContext(ctx, `SELECT sender_avatar_path FROM entries WHERE id = 20`).Scan(&entryPath)
	_ = s.db.QueryRowContext(ctx, `SELECT sender_avatar_path FROM clearances WHERE id = 30`).Scan(&clearancePath)
	if entryPath != wantRedirectFile || clearancePath != wantDirectFile {
		t.Fatalf("entry=%q clearance=%q, want %q / %q", entryPath, clearancePath, wantRedirectFile, wantDirectFile)
	}
	if userPath, _ := s.GetMeta(ctx, "user_avatar_path"); userPath != wantUserFile {
		t.Fatalf("meta user_avatar_path = %q, want %q", userPath, wantUserFile)
	}

	info, err := os.Stat(filepath.Join(s.AvatarsDir(), wantDirectFile))
	// Windows uses inherited ACLs rather than POSIX mode bits.
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("cached avatar file stat = %v, %v; want perm 0600", info, err)
	}

	// Re-running skips cached files (0 additional calls to direct.jpg).
	callsBefore := sameOriginCalls.Load()
	if _, err := s.SyncAvatars(ctx, AvatarSyncOptions{BaseURL: originServer.URL}); err != nil {
		t.Fatal(err)
	}
	if sameOriginCalls.Load() != callsBefore {
		t.Fatalf("expected cached direct.jpg not to be re-fetched")
	}
}
