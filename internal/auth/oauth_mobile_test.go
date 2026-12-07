package auth

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memoryCredentialStore struct {
	mu       sync.Mutex
	values   map[string]string
	deleteFn func(service, user string) error
}

func newMemoryCredentialStore() *memoryCredentialStore {
	return &memoryCredentialStore{values: make(map[string]string)}
}

func (m *memoryCredentialStore) Get(service, user string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.values[service+"/"+user]
	if !ok {
		// Simulate gomobile JNI exception message crossing boundary as fresh error.
		return "", errors.New(ErrCredentialsNotFound.Error())
	}
	return v, nil
}

func (m *memoryCredentialStore) Set(service, user, secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[service+"/"+user] = secret
	return nil
}

func (m *memoryCredentialStore) Delete(service, user string) error {
	if m.deleteFn != nil {
		if err := m.deleteFn(service, user); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.values[service+"/"+user]; !ok {
		return errors.New(ErrCredentialsNotFound.Error())
	}
	delete(m.values, service+"/"+user)
	return nil
}

func TestCredentialStoreAdapterAndJNINotFoundMapping(t *testing.T) {
	cs := newMemoryCredentialStore()
	dir := t.TempDir()
	mgr := NewManagerWithStore("https://app.hey.com", nil, dir, cs)

	authd, err := mgr.AuthenticationStatus()
	if err != nil {
		t.Fatalf("AuthenticationStatus: %v", err)
	}
	if authd {
		t.Fatal("expected unauthenticated before login")
	}

	if _, err := mgr.GetStore().Load(mgr.CredentialKey()); !errors.Is(err, ErrCredentialsNotFound) {
		t.Fatalf("Load missing = %v, want ErrCredentialsNotFound", err)
	}

	if err := mgr.LoginWithToken("mobile-tok"); err != nil {
		t.Fatalf("LoginWithToken: %v", err)
	}
	creds, err := mgr.GetStore().Load(mgr.CredentialKey())
	if err != nil {
		t.Fatalf("Load after LoginWithToken: %v", err)
	}
	if creds.AccessToken != "mobile-tok" || creds.ResourceURL != "https://app.hey.com" || creds.TokenEndpoint != "https://app.hey.com/oauth/tokens" {
		t.Fatalf("unexpected creds: %+v", creds)
	}

	if err := mgr.Logout(); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	// Second logout on missing credential must also succeed cleanly.
	if err := mgr.Logout(); err != nil {
		t.Fatalf("second Logout: %v", err)
	}
}

func TestMobileOAuthProcessDeathAndSingleConsume(t *testing.T) {
	var tokenCalls atomic.Int32
	var gotVerifier, gotInstallID, gotClientID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		gotVerifier = r.Form.Get("code_verifier")
		gotInstallID = r.Form.Get("install_id")
		gotClientID = r.Form.Get("client_id")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"mob-access","refresh_token":"mob-refresh","expires_in":3600}`)
	}))
	defer server.Close()

	cs := newMemoryCredentialStore()
	cfgDir := t.TempDir()

	// Process 1 starts login and dies before callback arrives.
	mgr1 := NewManagerWithStore(server.URL, server.Client(), cfgDir, cs)
	mgr1.SetClientID("oyE9HDFNhNDuKkFtTn4JPfjw")

	authURL, err := mgr1.BeginLogin("heyemail://oauth/callback")
	if err != nil {
		t.Fatalf("BeginLogin: %v", err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("Parse authURL: %v", err)
	}
	q := u.Query()
	state := q.Get("state")
	challenge := q.Get("code_challenge")
	installID := q.Get("install_id")
	if state == "" || challenge == "" || installID == "" {
		t.Fatalf("missing query params in %q", authURL)
	}
	if q.Get("code_challenge_method") != "S256" || q.Get("client_id") != "oyE9HDFNhNDuKkFtTn4JPfjw" {
		t.Fatalf("unexpected auth query: %v", q)
	}

	// Process 2 cold-starts with fresh Manager sharing only CredentialStore and cfgDir.
	mgr2 := NewManagerWithStore(server.URL, server.Client(), cfgDir, cs)
	mgr2.SetClientID("oyE9HDFNhNDuKkFtTn4JPfjw")

	// CSRF mismatch must be rejected AND must not consume valid pending login.
	err = mgr2.CompleteLogin(t.Context(), "heyemail://oauth/callback?code=evil&state=wrong-state")
	if !errors.Is(err, ErrStateMismatch) {
		t.Fatalf("state mismatch error = %v, want ErrStateMismatch", err)
	}

	// Valid callback completes login.
	cb := "heyemail://oauth/callback?code=auth-code-123&state=" + url.QueryEscape(state)
	if err := mgr2.CompleteLogin(t.Context(), cb); err != nil {
		t.Fatalf("CompleteLogin: %v", err)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("token endpoint calls = %d, want 1", tokenCalls.Load())
	}
	if generateCodeChallenge(gotVerifier) != challenge {
		t.Fatalf("PKCE verifier challenge mismatch")
	}
	if gotInstallID != installID || gotClientID != "oyE9HDFNhNDuKkFtTn4JPfjw" {
		t.Fatalf("install/client mismatch: install=%q/%q client=%q", gotInstallID, installID, gotClientID)
	}

	creds, err := mgr2.GetStore().Load(mgr2.CredentialKey())
	if err != nil {
		t.Fatalf("Load creds: %v", err)
	}
	if creds.AccessToken != "mob-access" || creds.InstallID != installID || creds.ClientID != "oyE9HDFNhNDuKkFtTn4JPfjw" {
		t.Fatalf("stored creds = %+v", creds)
	}

	// Duplicate callback delivery must not replay or hit token endpoint again.
	err = mgr2.CompleteLogin(t.Context(), cb)
	if !errors.Is(err, ErrNoPendingLogin) {
		t.Fatalf("duplicate callback error = %v, want ErrNoPendingLogin", err)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("duplicate callback hit token endpoint (%d calls)", tokenCalls.Load())
	}
}

func TestMobileOAuthCancelDeniedTTLExpiryAndFileFallback(t *testing.T) {
	t.Setenv("HEY_NO_KEYRING", "1")
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	cfgDir := t.TempDir()
	mgr := NewManager(server.URL, server.Client(), cfgDir)

	if _, err := mgr.BeginLogin(""); err == nil {
		t.Fatal("expected error for empty redirectURI")
	}

	authURL, err := mgr.BeginLogin("http://127.0.0.1:8976/callback")
	if err != nil {
		t.Fatalf("BeginLogin: %v", err)
	}
	// Verify file fallback created 0600 pending_logins.json.
	info, err := os.Stat(filepath.Join(cfgDir, "pending_logins.json"))
	if err != nil {
		t.Fatalf("pending_logins.json missing: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("pending_logins.json mode = %o, want 0600", perm)
	}

	u, _ := url.Parse(authURL)
	state := u.Query().Get("state")

	// access_denied consumes pending login and returns ErrLoginCancelled.
	err = mgr.CompleteLogin(t.Context(), "http://127.0.0.1:8976/callback?error=access_denied&state="+url.QueryEscape(state))
	if !errors.Is(err, ErrLoginCancelled) {
		t.Fatalf("access_denied error = %v, want ErrLoginCancelled", err)
	}
	if err := mgr.CompleteLogin(t.Context(), "http://127.0.0.1:8976/callback?code=c&state="+url.QueryEscape(state)); !errors.Is(err, ErrNoPendingLogin) {
		t.Fatalf("post-cancel replay = %v, want ErrNoPendingLogin", err)
	}

	// CancelLogin clears an active attempt.
	authURL, err = mgr.BeginLogin("heyemail://oauth/callback")
	if err != nil {
		t.Fatalf("BeginLogin 2: %v", err)
	}
	u, _ = url.Parse(authURL)
	state = u.Query().Get("state")
	if err := mgr.CancelLogin(); err != nil {
		t.Fatalf("CancelLogin: %v", err)
	}
	if err := mgr.CancelLogin(); err != nil {
		t.Fatalf("idempotent CancelLogin: %v", err)
	}
	if err := mgr.CompleteLogin(t.Context(), "heyemail://oauth/callback?code=c&state="+url.QueryEscape(state)); !errors.Is(err, ErrNoPendingLogin) {
		t.Fatalf("post-CancelLogin error = %v, want ErrNoPendingLogin", err)
	}

	// Expired pending login (older than 15m) is rejected and deleted.
	stale := PendingLogin{
		State:        "expired-state",
		CodeVerifier: "v",
		RedirectURI:  "heyemail://oauth/callback",
		IssuerURL:    server.URL,
		TokenURL:     server.URL,
		ClientID:     oauthClientID,
		InstallID:    newInstallID(),
		CreatedAt:    time.Now().Add(-16 * time.Minute).Unix(),
	}
	raw, _ := json.Marshal(stale)
	if err := mgr.GetStore().setSecret(pendingLoginKey(mgr.CredentialKey()), string(raw)); err != nil {
		t.Fatalf("seed stale pending login: %v", err)
	}
	if err := mgr.CompleteLogin(t.Context(), "heyemail://oauth/callback?code=c&state=expired-state"); !errors.Is(err, ErrLoginExpired) {
		t.Fatalf("expired error = %v, want ErrLoginExpired", err)
	}
	if err := mgr.CompleteLogin(t.Context(), "heyemail://oauth/callback?code=c&state=expired-state"); !errors.Is(err, ErrNoPendingLogin) {
		t.Fatalf("post-expiry error = %v, want ErrNoPendingLogin", err)
	}
}

func TestMobileOAuthConcurrentLogoutDuringExchange(t *testing.T) {
	t.Setenv("HEY_NO_KEYRING", "1")
	t.Setenv("HEY_TOKEN", "")

	entered := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/tokens" {
			http.NotFound(w, r)
			return
		}
		close(entered)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"late-token","refresh_token":"late-ref","token_type":"Bearer","expires_in":3600}`))
	}))
	defer server.Close()

	mgr := NewManagerWithStore(server.URL, server.Client(), t.TempDir(), newMemoryCredentialStore())
	authURL, err := mgr.BeginLogin("heyemail://oauth/callback")
	if err != nil {
		t.Fatalf("BeginLogin: %v", err)
	}
	u, _ := url.Parse(authURL)
	cb := "heyemail://oauth/callback?code=code-1&state=" + url.QueryEscape(u.Query().Get("state"))

	done := make(chan error, 1)
	go func() {
		done <- mgr.CompleteLogin(t.Context(), cb)
	}()

	<-entered
	if err := mgr.Logout(); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	close(release)

	if err := <-done; !errors.Is(err, ErrLoginCancelled) {
		t.Fatalf("CompleteLogin after concurrent Logout = %v, want ErrLoginCancelled", err)
	}
	authed, err := mgr.AuthenticationStatus()
	if err != nil {
		t.Fatalf("AuthenticationStatus: %v", err)
	}
	if authed {
		t.Fatal("expected user to remain signed out after Logout during token exchange")
	}
}

func TestMobileOAuthSupersededBeginLoginPreventsStaleExchange(t *testing.T) {
	t.Setenv("HEY_NO_KEYRING", "1")
	t.Setenv("HEY_TOKEN", "")

	entered := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/tokens" {
			http.NotFound(w, r)
			return
		}
		close(entered)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"stale-attempt-token","refresh_token":"stale-ref","token_type":"Bearer","expires_in":3600}`))
	}))
	defer server.Close()

	mgr := NewManagerWithStore(server.URL, server.Client(), t.TempDir(), newMemoryCredentialStore())
	authURL1, err := mgr.BeginLogin("heyemail://oauth/callback")
	if err != nil {
		t.Fatalf("BeginLogin 1: %v", err)
	}
	u1, _ := url.Parse(authURL1)
	cb1 := "heyemail://oauth/callback?code=code-1&state=" + url.QueryEscape(u1.Query().Get("state"))

	done := make(chan error, 1)
	go func() {
		done <- mgr.CompleteLogin(t.Context(), cb1)
	}()

	<-entered
	if _, err := mgr.BeginLogin("heyemail://oauth/callback"); err != nil {
		t.Fatalf("BeginLogin 2: %v", err)
	}
	close(release)

	if err := <-done; !errors.Is(err, ErrLoginCancelled) {
		t.Fatalf("CompleteLogin superseded by BeginLogin 2 = %v, want ErrLoginCancelled", err)
	}
	if authed, _ := mgr.AuthenticationStatus(); authed {
		t.Fatal("stale token from superseded attempt must not authenticate user")
	}
}

func TestLogoutFailsWhenPendingLoginDeletionFails(t *testing.T) {
	t.Setenv("HEY_NO_KEYRING", "1")
	t.Setenv("HEY_TOKEN", "")

	cs := newMemoryCredentialStore()
	mgr := NewManagerWithStore("https://app.hey.com", nil, t.TempDir(), cs)
	if err := mgr.LoginWithToken("tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.BeginLogin("heyemail://oauth/callback"); err != nil {
		t.Fatal(err)
	}
	cs.deleteFn = func(_ string, user string) error {
		if user == pendingLoginKey(mgr.CredentialKey()) {
			return errors.New("keystore delete failed")
		}
		return nil
	}

	if err := mgr.Logout(); err != nil {
		t.Fatalf("expected Manager.Logout to succeed when main credential deleted (so CLI clears cache), got %v", err)
	}
	if authed, _ := mgr.AuthenticationStatus(); authed {
		t.Fatal("main credential should still be cleared")
	}
	if err := mgr.CancelLogin(); err == nil {
		t.Fatal("expected CancelLogin to propagate pending login deletion failure")
	}
}

func TestCrossManagerLogoutFencesInFlightOAuth(t *testing.T) {
	t.Setenv("HEY_NO_KEYRING", "1")
	t.Setenv("HEY_TOKEN", "")

	entered := make(chan struct{})
	release := make(chan struct{})
	var relOnce sync.Once
	doRelease := func() { relOnce.Do(func() { close(release) }) }
	t.Cleanup(doRelease)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"zombie-token","refresh_token":"zombie-ref","token_type":"Bearer","expires_in":3600}`))
	}))
	defer srv.Close()

	sharedDir := t.TempDir()
	cs := newMemoryCredentialStore()
	// Use two independently constructed *Store instances sharing cs and sharedDir.
	mA := NewManagerWithStore(srv.URL, srv.Client(), sharedDir, cs)
	mB := NewManagerWithStore(srv.URL, srv.Client(), sharedDir, cs)

	if err := mB.LoginWithToken("initial-tok"); err != nil {
		t.Fatal(err)
	}
	authURL, err := mA.BeginLogin("heyemail://oauth/callback")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(authURL)
	cb := "heyemail://oauth/callback?code=c1&state=" + url.QueryEscape(u.Query().Get("state"))

	done := make(chan error, 1)
	go func() {
		done <- mA.CompleteLogin(t.Context(), cb)
	}()
	<-entered
	if err := mB.Logout(); err != nil {
		t.Fatalf("mB.Logout: %v", err)
	}
	doRelease()

	if err := <-done; !errors.Is(err, ErrLoginCancelled) {
		t.Fatalf("expected ErrLoginCancelled after concurrent mB.Logout, got %v", err)
	}
	if authed, _ := mA.AuthenticationStatus(); authed {
		t.Fatal("in-flight OAuth exchange restored credentials after concurrent mB.Logout")
	}
}

func TestResolveTokenEndpoint(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"https://app.hey.com", "https://app.hey.com/oauth/tokens"},
		{"https://app.hey.com/", "https://app.hey.com/oauth/tokens"},
		{"http://127.0.0.1:9999/token", "http://127.0.0.1:9999/token"},
		{"https://auth.example.org/v2/oauth/token/", "https://auth.example.org/v2/oauth/token"},
	}
	for _, tc := range cases {
		if got := resolveTokenEndpoint(tc.in); got != tc.want {
			t.Errorf("resolveTokenEndpoint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestLoginWithTokenInvalidatesPendingAndCrossManagerAtomicConsume(t *testing.T) {
	t.Setenv("HEY_NO_KEYRING", "1")
	t.Setenv("HEY_TOKEN", "")

	var tokenHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"oauth-tok","refresh_token":"oauth-ref","token_type":"Bearer","expires_in":3600}`))
	}))
	defer srv.Close()

	// 1. LoginWithToken invalidates stale pending browser login so late callback fails.
	dir1 := t.TempDir()
	mgr1 := NewManagerWithStore(srv.URL, srv.Client(), dir1, newMemoryCredentialStore())
	authURL, err := mgr1.BeginLogin("heyemail://oauth/callback")
	if err != nil {
		t.Fatalf("BeginLogin: %v", err)
	}
	u, _ := url.Parse(authURL)
	cb := "heyemail://oauth/callback?code=c1&state=" + url.QueryEscape(u.Query().Get("state"))
	if err := mgr1.LoginWithToken("pat-token"); err != nil {
		t.Fatalf("LoginWithToken: %v", err)
	}
	if err := mgr1.CompleteLogin(t.Context(), cb); !errors.Is(err, ErrNoPendingLogin) {
		t.Fatalf("expected ErrNoPendingLogin after LoginWithToken invalidated pending record, got %v", err)
	}

	// 2. Two Managers sharing the same Store race CompleteLogin -> at most one consumes & exchanges.
	sharedDir := t.TempDir()
	cs := newMemoryCredentialStore()
	// Use two independently constructed *Store instances sharing cs and sharedDir.
	mA := NewManagerWithStore(srv.URL, srv.Client(), sharedDir, cs)
	mB := NewManagerWithStore(srv.URL, srv.Client(), sharedDir, cs)

	authURL2, err := mA.BeginLogin("heyemail://oauth/callback")
	if err != nil {
		t.Fatalf("BeginLogin shared: %v", err)
	}
	u2, _ := url.Parse(authURL2)
	cb2 := "heyemail://oauth/callback?code=c2&state=" + url.QueryEscape(u2.Query().Get("state"))

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, mgr := range []*Manager{mA, mB} {
		wg.Add(1)
		go func(m *Manager) {
			defer wg.Done()
			<-start
			errs <- m.CompleteLogin(t.Context(), cb2)
		}(mgr)
	}
	close(start)
	wg.Wait()
	close(errs)

	successCount, noPendingCount := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			successCount++
		case errors.Is(err, ErrNoPendingLogin):
			noPendingCount++
		default:
			t.Fatalf("unexpected error in concurrent cross-manager CompleteLogin: %v", err)
		}
	}
	if successCount != 1 || noPendingCount != 1 {
		t.Fatalf("expected exactly 1 success and 1 ErrNoPendingLogin, got success=%d noPending=%d", successCount, noPendingCount)
	}
	if hits := tokenHits.Load(); hits != 1 {
		t.Fatalf("expected single token exchange across racing managers, got %d", hits)
	}
}
