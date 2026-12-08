package auth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const pendingLoginTTLSeconds int64 = 15 * 60

var (
	// ErrNoPendingLogin reports that no in-progress mobile OAuth login exists.
	ErrNoPendingLogin = errors.New("no pending OAuth login")
	// ErrLoginCancelled reports that the user denied or cancelled OAuth authorization.
	ErrLoginCancelled = errors.New("OAuth login cancelled")
	// ErrLoginExpired reports that the persisted PKCE login state exceeded its 15-minute TTL.
	ErrLoginExpired = errors.New("OAuth login expired")
	// ErrStateMismatch reports a CSRF state mismatch on OAuth callback.
	ErrStateMismatch = errors.New("OAuth state mismatch")
)

// PendingLogin holds the process-death-safe PKCE state for an in-progress mobile OAuth flow.
type PendingLogin struct {
	State        string `json:"state"`
	CodeVerifier string `json:"code_verifier"`
	RedirectURI  string `json:"redirect_uri"`
	IssuerURL    string `json:"issuer_url"`
	TokenURL     string `json:"token_url"`
	ClientID     string `json:"client_id"`
	InstallID    string `json:"install_id"`
	CreatedAt    int64  `json:"created_at"`
}

func pendingLoginKey(storeKey string) string {
	return "hey::pending_login::" + storeKey
}

func validateRedirectURI(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return errors.New("redirect URI is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid redirect URI: %w", err)
	}
	if u.Scheme == "" {
		return errors.New("redirect URI must include a scheme")
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme == "http" || scheme == "https") && u.Host == "" {
		return errors.New("HTTP redirect URI must include a host")
	}
	return nil
}

// BeginLogin creates and atomically persists a PKCE PendingLogin record before
// returning the HEY OAuth authorization URL for a system browser / Custom Tab.
func (m *Manager) BeginLogin(redirectURI string) (string, error) {
	if err := validateRedirectURI(redirectURI); err != nil {
		return "", err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	installID, err := m.store.InstallID()
	if err != nil {
		return "", fmt.Errorf("install id: %w", err)
	}

	state := generateState()
	codeVerifier := generateCodeVerifier()
	codeChallenge := generateCodeChallenge(codeVerifier)

	pending := PendingLogin{
		State:        state,
		CodeVerifier: codeVerifier,
		RedirectURI:  redirectURI,
		IssuerURL:    m.issuerURL,
		TokenURL:     m.tokenURL,
		ClientID:     m.clientID,
		InstallID:    installID,
		CreatedAt:    time.Now().Unix(),
	}

	authEndpoint := m.issuerURL + "/oauth/authorizations/new"
	u, err := url.Parse(authEndpoint)
	if err != nil {
		return "", fmt.Errorf("invalid auth endpoint: %w", err)
	}
	q := u.Query()
	q.Set("client_id", m.clientID)
	if m.scope != "" {
		q.Set("scope", m.scope)
	}
	q.Set("grant_type", "authorization_code")
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	q.Set("code_challenge", codeChallenge)
	q.Set("code_challenge_method", "S256")
	q.Set("install_id", installID)
	u.RawQuery = q.Encode()

	data, err := json.Marshal(pending)
	if err != nil {
		return "", fmt.Errorf("encode pending login: %w", err)
	}
	if err := m.store.setSecret(pendingLoginKey(m.storeKey), string(data)); err != nil {
		return "", fmt.Errorf("persist pending login: %w", err)
	}
	return u.String(), nil
}

// CompleteLogin finishes a mobile PKCE OAuth login from the received callback URI.
// It validates TTL and state, atomically consumes the pending login before token
// exchange so duplicate intents cannot replay, and stores the resulting credentials.
func (m *Manager) CompleteLogin(ctx context.Context, callbackURI string) error {
	u, err := url.Parse(strings.TrimSpace(callbackURI))
	if err != nil {
		return fmt.Errorf("invalid callback URI: %w", err)
	}
	q := u.Query()
	code := q.Get("code")
	state := q.Get("state")
	errParam := q.Get("error")
	errDesc := q.Get("error_description")

	pending, startEpoch, err := m.takePendingLogin(state)
	if err != nil {
		return err
	}

	if errParam != "" {
		if errParam == "access_denied" {
			return ErrLoginCancelled
		}
		if errDesc != "" {
			return fmt.Errorf("OAuth error %s: %s", errParam, errDesc)
		}
		return fmt.Errorf("OAuth error: %s", errParam)
	}
	if code == "" {
		return errors.New("OAuth callback missing authorization code")
	}

	tokenEndpoint := resolveTokenEndpoint(pending.TokenURL)
	token, err := exchangeCode(ctx, m.httpClient, tokenEndpoint, code, pending.RedirectURI, pending.ClientID, pending.CodeVerifier, pending.InstallID)
	if err != nil {
		return fmt.Errorf("token exchange failed: %w", err)
	}

	creds, err := m.signedInCredentials(token, tokenEndpoint, pending.InstallID)
	if err != nil {
		return err
	}
	if pending.ClientID != "" && creds.ClientID == "" {
		creds.ClientID = pending.ClientID
	}
	return m.saveCredentialsForEpoch(creds, startEpoch)
}

// takePendingLogin validates and atomically consumes the stored PendingLogin if state matches.
// State mismatches leave the valid PendingLogin intact.
func (m *Manager) takePendingLogin(state string) (*PendingLogin, uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	key := pendingLoginKey(m.storeKey)
	var pending PendingLogin
	_, epoch, err := m.store.takeSecret(key, func(raw string) (bool, error) {
		if err := json.Unmarshal([]byte(raw), &pending); err != nil {
			return true, fmt.Errorf("corrupt pending login: %w", err)
		}
		now := time.Now().Unix()
		if pending.CreatedAt <= 0 || now-pending.CreatedAt > pendingLoginTTLSeconds {
			return true, ErrLoginExpired
		}
		if state == "" || pending.State == "" || subtle.ConstantTimeCompare([]byte(state), []byte(pending.State)) != 1 {
			return false, ErrStateMismatch
		}
		return false, nil
	})
	if errors.Is(err, ErrCredentialsNotFound) {
		return nil, 0, ErrNoPendingLogin
	}
	if err != nil {
		if errors.Is(err, ErrLoginExpired) || errors.Is(err, ErrStateMismatch) {
			return nil, 0, err
		}
		if strings.HasPrefix(err.Error(), "corrupt pending login:") {
			return nil, 0, err
		}
		return nil, 0, fmt.Errorf("consume pending login: %w", err)
	}
	return &pending, epoch, nil
}

// CancelLogin discards any persisted in-progress mobile OAuth login state.
func (m *Manager) CancelLogin() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.store.deleteSecret(pendingLoginKey(m.storeKey))
}

// resolveTokenEndpoint preserves an explicit endpoint path (such as /token) when
// configured via UseOAuthServer, appending /oauth/tokens only for origin/base URLs.
func resolveTokenEndpoint(rawTokenURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(rawTokenURL), "/")
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err == nil && u.Path != "" && u.Path != "/" {
		return trimmed
	}
	return trimmed + "/oauth/tokens"
}
