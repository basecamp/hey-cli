package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/zalando/go-keyring"
)

const (
	serviceName               = "hey"
	keyringAvailability       = "hey::availability"
	storagePreferenceFilename = "credential-storage"
)

// ErrCredentialsNotFound means the store has no credential for an origin. It
// does not cover a credential that could not be read from otherwise available
// storage.
var ErrCredentialsNotFound = errors.New("credentials not found")

// ErrKeyringRefused means the system keyring would not hand a credential to this
// process. Signing in again cannot fix that: the refusal is about where the process
// runs, not about the login.
var ErrKeyringRefused = errors.New("system keyring refused access")

// keychainInteractionNotAllowed is the exit status macOS's security tool reports for
// errSecInteractionNotAllowed (-25308, whose low byte is 36). The Keychain answers it to
// a process outside the logged-in desktop session, such as one started over SSH or by a
// background server launched from there.
const keychainInteractionNotAllowed = 36

// keyringRefusalError keeps the keyring's own message and adds ErrKeyringRefused to its chain.
type keyringRefusalError struct{ err error }

func (r keyringRefusalError) Error() string   { return r.err.Error() }
func (r keyringRefusalError) Unwrap() []error { return []error{r.err, ErrKeyringRefused} }

func classifyKeyringError(err error) error {
	var exit interface{ ExitCode() int }
	if errors.As(err, &exit) && exit.ExitCode() == keychainInteractionNotAllowed {
		return keyringRefusalError{err}
	}
	return err
}

type credentialKeyring struct {
	set    func(service, user, password string) error
	get    func(service, user string) (string, error)
	delete func(service, user string) error
}

// Credentials holds OAuth tokens and metadata.
type Credentials struct {
	AccessToken   string `json:"access_token"`  //nolint:gosec // G117: legitimate credential field
	RefreshToken  string `json:"refresh_token"` //nolint:gosec // G117: legitimate credential field
	ExpiresAt     int64  `json:"expires_at"`
	OAuthType     string `json:"oauth_type"`
	TokenEndpoint string `json:"token_endpoint"`
	// ResourceURL is the base URL the sign-in was made for, which its access token is
	// sent to. It differs from TokenEndpoint's server under a profile's oauth_token_url.
	ResourceURL string `json:"resource_url,omitempty"`
	// SessionCookie is inert legacy data, read only to explain why sign-in is required.
	// New logins replace the record; it must never authenticate or become a bearer.
	SessionCookie string `json:"session_cookie,omitempty"`
	// InstallID is the install these tokens were issued to. HEY binds a refresh token's
	// lineage to it and revokes the session when another install presents the token, so it
	// travels with the tokens: every config directory that shares this keychain entry
	// refreshes as the same install.
	InstallID string `json:"install_id,omitempty"`

	// The fields below are set only by a scoped sign-in, hey mcp's (mcp.go). The CLI's own
	// credential asks for no scope, holds full, and leaves them empty.

	// Scope is what HEY granted these tokens, space-separated, e.g. "read write send".
	Scope string `json:"scope,omitempty"`
	// ClientID is the OAuth client the tokens were issued to, which a refresh names.
	ClientID string `json:"client_id,omitempty"`
	// GrantKey names this sign-in locally. A running hey mcp stays on the sign-in it
	// started with, and binds each send confirmation to it.
	GrantKey string `json:"grant_key,omitempty"`
	// GrantedAt is when the sign-in completed, in Unix seconds, for hey auth status.
	GrantedAt int64 `json:"granted_at,omitempty"`
}

// CredentialStore abstracts secure secret persistence for hosts (such as
// AndroidKeyStore via gomobile) that provide their own encrypted storage.
type CredentialStore interface {
	Get(service, user string) (string, error)
	Set(service, user, secret string) error
	Delete(service, user string) error
}

// Store handles credential storage, preferring system keychain.
type Store struct {
	initOnce    sync.Once
	useKeyring  bool
	noKeyring   bool
	customStore bool
	fallbackDir string
	keyring     credentialKeyring
	lockMu      sync.Mutex
	authEpoch   uint64 // guarded by s.lock()
}

// NewStore creates a credential store. Keyring availability is probed lazily
// on first credential operation, not at construction time.
func NewStore(fallbackDir string) *Store {
	return &Store{
		fallbackDir: fallbackDir,
		noKeyring:   os.Getenv("HEY_NO_KEYRING") != "",
		keyring: credentialKeyring{
			set:    keyring.Set,
			get:    keyring.Get,
			delete: keyring.Delete,
		},
	}
}

// NewStoreWithCredentialStore creates a Store backed by a caller-supplied
// CredentialStore, bypassing system keyring probing. If cs is nil, it falls
// back to NewStore(fallbackDir).
func NewStoreWithCredentialStore(fallbackDir string, cs CredentialStore) *Store {
	if cs == nil {
		return NewStore(fallbackDir)
	}
	s := &Store{
		fallbackDir: fallbackDir,
		useKeyring:  true,
		customStore: true,
		keyring: credentialKeyring{
			get: func(service, user string) (string, error) {
				secret, err := cs.Get(service, user)
				if err != nil {
					if isNotFoundStoreError(err) {
						return "", keyring.ErrNotFound
					}
					return "", err
				}
				return secret, nil
			},
			set: cs.Set,
			delete: func(service, user string) error {
				err := cs.Delete(service, user)
				if err != nil && isNotFoundStoreError(err) {
					return nil
				}
				return err
			},
		},
	}
	s.initOnce.Do(func() {})
	return s
}

func isNotFoundStoreError(err error) bool {
	return errors.Is(err, ErrCredentialsNotFound) ||
		errors.Is(err, keyring.ErrNotFound) ||
		err.Error() == ErrCredentialsNotFound.Error()
}

func (s *Store) ensureInit() {
	s.initOnce.Do(func() {
		if s.noKeyring {
			return
		}
		_, err := s.keyring.get(serviceName, keyringAvailability)
		if err == nil || errors.Is(err, keyring.ErrNotFound) {
			s.useKeyring = true
			s.rememberKeyringChoice()
			return
		}
		if s.keyringWasChosen() {
			// Keep using the selected backend, but do not cache this probe failure:
			// each real operation must be able to recover after the keyring unlocks.
			s.useKeyring = true
			return
		}
		fmt.Fprintf(os.Stderr, "warning: system keyring unavailable, credentials stored in plaintext at %s\n",
			filepath.Join(s.fallbackDir, "credentials.json"))
	})
}

func (s *Store) credentialStoragePath() string {
	return filepath.Join(s.fallbackDir, storagePreferenceFilename)
}

func (s *Store) rememberKeyringChoice() {
	if err := os.MkdirAll(s.fallbackDir, 0700); err != nil {
		return
	}
	_ = os.WriteFile(s.credentialStoragePath(), []byte("keyring\n"), 0600)
}

func (s *Store) keyringWasChosen() bool {
	choice, err := os.ReadFile(s.credentialStoragePath())
	return err == nil && string(choice) == "keyring\n"
}

func key(origin string) string {
	return fmt.Sprintf("hey::%s", origin)
}

// Load retrieves credentials for the given origin.
func (s *Store) Load(origin string) (*Credentials, error) {
	return s.load(origin)
}

// Save stores credentials for the given origin.
func (s *Store) Save(origin string, creds *Credentials) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()

	s.bumpEpochLocked()
	return s.save(origin, creds)
}

// SaveIfEpoch stores credentials for origin only if the store's authEpoch still
// equals expectedEpoch, preventing in-flight OAuth exchanges from outliving a
// concurrent Logout, CancelLogin, or replacement sign-in across managers/stores.
func (s *Store) SaveIfEpoch(origin string, creds *Credentials, expectedEpoch uint64) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()

	if s.readEpochLocked() != expectedEpoch {
		return ErrLoginCancelled
	}
	s.bumpEpochLocked()
	return s.save(origin, creds)
}

// Delete removes credentials for the given origin.
func (s *Store) Delete(origin string) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()

	s.bumpEpochLocked()
	return s.delete(origin)
}

func (s *Store) authEpochPath() string {
	return filepath.Join(s.fallbackDir, "auth_epoch")
}

func (s *Store) readEpochLocked() uint64 {
	ep := s.authEpoch
	if s.fallbackDir != "" {
		if data, err := os.ReadFile(s.authEpochPath()); err == nil {
			if n, pErr := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64); pErr == nil && n > ep {
				ep = n
				s.authEpoch = n
			}
		}
	}
	return ep
}

func (s *Store) bumpEpochLocked() {
	next := s.readEpochLocked() + 1
	s.authEpoch = next
	if s.fallbackDir != "" {
		if err := os.MkdirAll(s.fallbackDir, 0700); err == nil {
			_ = os.WriteFile(s.authEpochPath(), []byte(strconv.FormatUint(next, 10)), 0600)
		}
	}
}

// load, save and delete are the unlocked set, for a caller already holding the lock over
// a whole read-modify-write. Everything else goes through Load, Save and Delete.
func (s *Store) load(origin string) (*Credentials, error) {
	s.ensureInit()
	if s.useKeyring {
		return s.loadFromKeyring(origin)
	}
	return s.loadFromFile(origin)
}

func (s *Store) save(origin string, creds *Credentials) error {
	s.ensureInit()
	if s.useKeyring {
		return s.saveToKeyring(origin, creds)
	}
	return s.saveToFile(origin, creds)
}

func (s *Store) delete(origin string) error {
	s.ensureInit()
	if s.useKeyring {
		return s.keyring.delete(serviceName, key(origin))
	}
	return s.deleteFile(origin)
}

func (s *Store) loadFromKeyring(origin string) (*Credentials, error) {
	data, err := s.keyring.get(serviceName, key(origin))
	if errors.Is(err, keyring.ErrNotFound) {
		return nil, fmt.Errorf("%w for %s", ErrCredentialsNotFound, origin)
	}
	if err != nil {
		return nil, fmt.Errorf("read credentials from system keyring: %w", classifyKeyringError(err))
	}

	var creds Credentials
	if err := json.Unmarshal([]byte(data), &creds); err != nil {
		return nil, fmt.Errorf("invalid credentials: %w", err)
	}
	return &creds, nil
}

func (s *Store) saveToKeyring(origin string, creds *Credentials) error {
	data, err := json.Marshal(creds) // #nosec G117 -- credentials are intentionally serialized into the system keyring
	if err != nil {
		return err
	}
	return s.keyring.set(serviceName, key(origin), string(data))
}

func (s *Store) credentialsPath() string {
	return filepath.Join(s.fallbackDir, "credentials.json")
}

func (s *Store) loadAllFromFile() (map[string]*Credentials, error) {
	data, err := os.ReadFile(s.credentialsPath())
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]*Credentials), nil
		}
		return nil, err
	}

	var all map[string]*Credentials
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, err
	}
	return all, nil
}

func (s *Store) saveAllToFile(all map[string]*Credentials) error {
	if err := os.MkdirAll(s.fallbackDir, 0700); err != nil {
		return err
	}

	data, err := json.MarshalIndent(all, "", "  ") // #nosec G117 -- credentials are intentionally serialized into a mode-0600 fallback file
	if err != nil {
		return err
	}

	tmpFile, err := os.CreateTemp(s.fallbackDir, "credentials-*.json.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath) //nolint:gosec // G703: path from os.CreateTemp
		return err
	}
	if err := tmpFile.Chmod(0600); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath) //nolint:gosec // G703: path from os.CreateTemp
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath) //nolint:gosec // G703: path from os.CreateTemp
		return err
	}

	destPath := s.credentialsPath()
	if err := os.Rename(tmpPath, destPath); err != nil { //nolint:gosec // G703: paths constructed internally
		if runtime.GOOS == "windows" {
			_ = os.Remove(destPath)
			return os.Rename(tmpPath, destPath) //nolint:gosec // G703: same
		}
		_ = os.Remove(tmpPath) //nolint:gosec // G703: path from os.CreateTemp
		return err
	}
	return nil
}

func (s *Store) loadFromFile(origin string) (*Credentials, error) {
	all, err := s.loadAllFromFile()
	if err != nil {
		return nil, err
	}

	creds, ok := all[origin]
	if !ok {
		return nil, fmt.Errorf("%w for %s", ErrCredentialsNotFound, origin)
	}
	return creds, nil
}

func (s *Store) saveToFile(origin string, creds *Credentials) error {
	all, err := s.loadAllFromFile()
	if err != nil {
		return err
	}

	all[origin] = creds
	return s.saveAllToFile(all)
}

func (s *Store) deleteFile(origin string) error {
	all, err := s.loadAllFromFile()
	if err != nil {
		return err
	}

	delete(all, origin)
	return s.saveAllToFile(all)
}

// MigrateToKeyring migrates credentials from file to keyring.
func (s *Store) MigrateToKeyring() error {
	s.ensureInit()
	if !s.useKeyring {
		return nil
	}

	all, err := s.loadAllFromFile()
	if err != nil {
		return nil //nolint:nilerr // No file to migrate is not an error
	}

	for origin, creds := range all {
		if err := s.saveToKeyring(origin, creds); err != nil {
			return fmt.Errorf("failed to migrate %s: %w", origin, err)
		}
	}

	_ = os.Remove(s.credentialsPath())
	return nil
}

// UsingKeyring returns true if the store is using the system keyring.
func (s *Store) UsingKeyring() bool {
	s.ensureInit()
	return s.useKeyring
}

func (s *Store) getSecretLocked(secretKey string) (string, error) {
	if s.useKeyring {
		val, gErr := s.keyring.get(serviceName, secretKey)
		if errors.Is(gErr, keyring.ErrNotFound) {
			return "", ErrCredentialsNotFound
		}
		if gErr != nil {
			return "", fmt.Errorf("read secret from system keyring: %w", classifyKeyringError(gErr))
		}
		return val, nil
	}

	all, err := s.loadSecretsFile()
	if err != nil {
		return "", err
	}
	val, ok := all[secretKey]
	if !ok {
		return "", ErrCredentialsNotFound
	}
	return val, nil
}

func (s *Store) setSecret(secretKey, value string) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()

	s.bumpEpochLocked()
	s.ensureInit()
	if s.useKeyring {
		return s.keyring.set(serviceName, secretKey, value)
	}

	all, err := s.loadSecretsFile()
	if err != nil {
		return err
	}
	all[secretKey] = value
	return s.saveSecretsFile(all)
}

func (s *Store) deleteSecret(secretKey string) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()

	s.bumpEpochLocked()
	s.ensureInit()
	return s.deleteSecretLocked(secretKey)
}

func (s *Store) deleteSecretLocked(secretKey string) error {
	if s.useKeyring {
		delErr := s.keyring.delete(serviceName, secretKey)
		if delErr != nil && isNotFoundStoreError(delErr) {
			return nil
		}
		return delErr
	}

	all, err := s.loadSecretsFile()
	if err != nil {
		return err
	}
	if _, ok := all[secretKey]; !ok {
		return nil
	}
	delete(all, secretKey)
	return s.saveSecretsFile(all)
}

// takeSecret reads, validates, and deletes secretKey under the shared store lock,
// returning the store authEpoch captured atomically at consumption time.
func (s *Store) takeSecret(secretKey string, validate func(raw string) (deleteOnErr bool, err error)) (string, uint64, error) {
	unlock, err := s.lock()
	if err != nil {
		return "", 0, err
	}
	defer unlock()

	s.ensureInit()
	raw, err := s.getSecretLocked(secretKey)
	if err != nil {
		return "", 0, err
	}
	deleteOnErr, err := validate(raw)
	if err != nil {
		if deleteOnErr {
			_ = s.deleteSecretLocked(secretKey)
		}
		return "", 0, err
	}
	if delErr := s.deleteSecretLocked(secretKey); delErr != nil {
		return "", 0, delErr
	}
	return raw, s.readEpochLocked(), nil
}

func (s *Store) secretsFilePath() string {
	return filepath.Join(s.fallbackDir, "pending_logins.json")
}

func (s *Store) loadSecretsFile() (map[string]string, error) {
	data, err := os.ReadFile(s.secretsFilePath())
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]string), nil
		}
		return nil, err
	}
	var all map[string]string
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, err
	}
	if all == nil {
		all = make(map[string]string)
	}
	return all, nil
}

func (s *Store) saveSecretsFile(all map[string]string) error {
	if err := os.MkdirAll(s.fallbackDir, 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(s.fallbackDir, "pending-*.json.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath) //nolint:gosec // G703: path from os.CreateTemp
		return err
	}
	if err := tmpFile.Chmod(0600); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath) //nolint:gosec // G703: path from os.CreateTemp
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath) //nolint:gosec // G703: path from os.CreateTemp
		return err
	}
	destPath := s.secretsFilePath()
	if err := os.Rename(tmpPath, destPath); err != nil { //nolint:gosec // G703: paths constructed internally
		if runtime.GOOS == "windows" {
			_ = os.Remove(destPath)
			return os.Rename(tmpPath, destPath) //nolint:gosec // G703: same
		}
		_ = os.Remove(tmpPath) //nolint:gosec // G703: path from os.CreateTemp
		return err
	}
	return nil
}
