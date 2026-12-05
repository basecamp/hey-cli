package store

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

	// Seed contacts, postings, entries, clearances, and user_avatar_url.
	redirectURL := originServer.URL + "/avatar/redirect"
	directURL := originServer.URL + "/avatar/direct.jpg"
	userURL := originServer.URL + "/avatar/user.svg"
	badTypeURL := originServer.URL + "/avatar/bad-type"
	tooBigURL := originServer.URL + "/avatar/too-big"
	missingURL := originServer.URL + "/avatar/404.png"

	if err := s.SetMeta(ctx, "user_avatar_url", userURL); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertContacts(ctx, []ContactRecord{
		{ID: 1, AccountID: 1, Name: "Grace Hopper", EmailAddress: "grace@example.com", AvatarURL: redirectURL, AvatarBackgroundColor: "#112233", Initials: "GH"},
		{ID: 2, AccountID: 1, Name: "Alan Turing", EmailAddress: "alan@example.org", AvatarURL: directURL},
		{ID: 3, AccountID: 1, Name: "Bad Type", EmailAddress: "bad@example.com", AvatarURL: badTypeURL},
		{ID: 4, AccountID: 1, Name: "Too Big", EmailAddress: "big@example.com", AvatarURL: tooBigURL},
		{ID: 5, AccountID: 1, Name: "Missing", EmailAddress: "missing@example.com", AvatarURL: missingURL},
		{ID: 6, AccountID: 1, Name: "Data URI", EmailAddress: "data@example.com", AvatarURL: "data:image/png;base64,AAAA"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertPostings(ctx, []PostingRecord{
		{ID: 10, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 100, Subject: "Redirect avatar", SenderContactID: 1, SenderAvatarURL: redirectURL},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertEntries(ctx, []EntryRecord{
		{ID: 20, TopicID: 100, AccountID: 1, SenderContactID: 1, SenderAvatarURL: redirectURL},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceClearances(ctx, 1, []ClearanceRecord{
		{ID: 30, AccountID: 1, TopicID: 200, SenderContactID: 2, SenderAvatarURL: directURL},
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

	// 5 valid URLs (data: skipped); 3 succeed (redirect, direct, user), 3 fail (bad-type, too-big, 404).
	if stats.Downloaded != 3 || stats.Failed != 3 {
		t.Fatalf("stats = %#v, want Downloaded=3 Failed=3", stats)
	}

	// Same-origin got Bearer token; cross-origin CDN redirect had Authorization stripped!
	if got, _ := sameOriginAuth.Load().(string); got != "Bearer secret-token" {
		t.Fatalf("same-origin Authorization = %q, want Bearer secret-token", got)
	}
	if got, _ := cdnAuthHeader.Load().(string); got != "" {
		t.Fatalf("cross-origin redirect leaked Authorization = %q", got)
	}

	// Verify propagation to postings, entries, clearances, and meta.
	wantRedirectFile := AvatarFilename(redirectURL, "image/png")
	wantDirectFile := AvatarFilename(directURL, "image/jpeg")
	wantUserFile := AvatarFilename(userURL, "image/svg+xml")

	p, _, _ := s.PostingByID(ctx, 10)
	if p.SenderAvatarPath != wantRedirectFile {
		t.Fatalf("posting.SenderAvatarPath = %q, want %q", p.SenderAvatarPath, wantRedirectFile)
	}
	entries, _ := s.EntriesForTopic(ctx, 100)
	if entries[0].SenderAvatarPath != wantRedirectFile {
		t.Fatalf("entry.SenderAvatarPath = %q, want %q", entries[0].SenderAvatarPath, wantRedirectFile)
	}
	clearances, _, _ := s.Clearances(ctx, 1, 10, 0)
	if clearances[0].SenderAvatarPath != wantDirectFile {
		t.Fatalf("clearance.SenderAvatarPath = %q, want %q", clearances[0].SenderAvatarPath, wantDirectFile)
	}
	userPath, _ := s.GetMeta(ctx, "user_avatar_path")
	if userPath != wantUserFile {
		t.Fatalf("meta user_avatar_path = %q, want %q", userPath, wantUserFile)
	}

	// Verify 0600 permissions on cached file.
	info, err := os.Stat(filepath.Join(s.AvatarsDir(), wantDirectFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("cached avatar file stat = %v, %v; want perm 0600", info, err)
	}

	// Running SyncAvatars again skips already-cached files (0 additional calls to direct.jpg).
	callsBefore := sameOriginCalls.Load()
	stats2, err := s.SyncAvatars(ctx, AvatarSyncOptions{BaseURL: originServer.URL})
	if err != nil {
		t.Fatal(err)
	}
	if sameOriginCalls.Load() != callsBefore {
		t.Fatalf("expected cached direct.jpg not to be re-fetched")
	}
	_ = stats2
}

func TestIsAllowedAvatarURL(t *testing.T) {
	tests := []struct {
		url  string
		want bool
	}{
		{"https://app.hey.com/avatar/1.png", true},
		{"http://127.0.0.1:8080/a.png", true},
		{"http://localhost:3003/a.png", true},
		{"http://[::1]:3003/a.png", true},
		{"http://example.com/a.png", false},
		{"data:image/png;base64,AAA", false},
		{"file:///etc/passwd", false},
		{"", false},
	}
	for _, tc := range tests {
		if got := isAllowedAvatarURL(tc.url); got != tc.want {
			t.Errorf("isAllowedAvatarURL(%q) = %v, want %v", tc.url, got, tc.want)
		}
	}
}
