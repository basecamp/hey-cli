package heybrain

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/auth"
	"github.com/basecamp/hey-cli/internal/mailhtml"
	"github.com/basecamp/hey-cli/internal/store"
	"github.com/basecamp/hey-cli/internal/version"
)

const (
	defaultBaseURL            = "https://app.hey.com"
	notifyDebounce            = 75 * time.Millisecond
	maxPendingNotifies        = 64
	directoryCacheTTL         = 60 * time.Second
	defaultAvatarBase         = "https://appassets.androidplatform.net/avatars/"
	incrementalMaxSteps       = 12
	incrementalMaxDuration    = 12 * time.Second
	managedAttachmentsMetaKey = "managed_attachment_paths"
)

type authStrategy struct {
	mgr *auth.Manager
}

func (a *authStrategy) Authenticate(ctx context.Context, req *http.Request) error {
	return a.mgr.AuthenticateRequest(ctx, req)
}

func (a *authStrategy) Refresh(ctx context.Context) error {
	return a.mgr.Refresh(ctx)
}

// Engine is the shared, single-profile HEY local-first brain used by both
// hey-cli and mobile/heybrain.
type Engine struct {
	cfg          Config
	authMgr      *auth.Manager
	store        *store.Store
	readDB       *sql.DB
	sdkMu        sync.RWMutex
	rootSDK      *hey.Client
	sdkCfg       *hey.Config
	sdkOpts      []hey.ClientOption
	httpCacheDir string
	draftStore   *DraftStore
	syncer       *Syncer

	rootCtx    context.Context
	rootCancel context.CancelFunc

	syncMu  sync.Mutex
	loginMu sync.Mutex
	closed  atomic.Bool

	identityVerified atomic.Bool
	inNotifyCallback atomic.Bool
	closeStoresOnce  sync.Once
	closeStoresErr   error

	watchMu     sync.Mutex
	activeWatch *watchHandle

	hydrateMu       sync.Mutex
	identityResetMu sync.RWMutex
	identityEpoch   uint64
	topicGen        map[int64]uint64
	hydrateInflight map[int64]*hydrateFlight

	beforeSaveCommitHook        func()       // optional test hook right before commit lock/epoch check
	beforeDraftSaveHook         func()       // optional test hook right before acquiring identityResetMu in SaveLocalDraft
	beforeAttachmentPublishHook func()       // optional test hook right before acquiring identityResetMu to publish download
	clearDraftsHook             func() error // optional test hook for draft clear failures

	topicSaveMu    sync.Mutex
	topicSaveLocks map[int64]*sync.Mutex
	downloadMetaMu sync.Mutex

	outboxMu       sync.Mutex
	outboxWake     chan struct{}
	bgAvatarMu     sync.Mutex
	bgAvatarCancel context.CancelFunc
	bgAvatarWG     sync.WaitGroup
	bgWG           sync.WaitGroup

	agentMu      sync.RWMutex
	agentHandler AgentHandler

	cacheMu          sync.Mutex
	cacheEpoch       uint64
	labelsCache      []mailhtml.LabelDTO
	labelsCachedAt   time.Time
	contactsCache    []ContactDTO
	contactsCachedAt time.Time

	listener        ChangeListener
	notifyMu        sync.Mutex
	notifyPending   []ChangeEvent
	notifyImmediate bool
	notifyOverflow  bool
	notifyWake      chan struct{}
	notifyStop      chan struct{}
	notifyWG        sync.WaitGroup
	shutdownCh      chan struct{}
	closing         atomic.Bool
	closeDone       chan struct{}
	closeDoneOnce   sync.Once
}

// Open initializes a heybrain.Engine owning auth, SQLite store, HTTP cache,
// drafts, syncer, and coalesced post-commit invalidation dispatcher.
func Open(ctx context.Context, cfg Config, cs auth.CredentialStore, listener ChangeListener) (*Engine, error) {
	if cfg.BaseURL == "" {
		cfg.BaseURL = defaultBaseURL
	}
	if cfg.AccountID == "" {
		cfg.AccountID = "all"
	}

	heyDir := ""
	if cfg.FilesDir != "" {
		heyDir = filepath.Join(cfg.FilesDir, "hey")
	} else if cfg.DBPath != "" {
		heyDir = filepath.Dir(cfg.DBPath)
	}
	if heyDir == "" {
		return nil, errors.New("FilesDir or DBPath is required")
	}

	dbPath := cfg.DBPath
	if dbPath == "" {
		dbPath = filepath.Join(heyDir, "mail.db")
	}
	avatarsDir := cfg.AvatarsDir
	if avatarsDir == "" {
		avatarsDir = filepath.Join(heyDir, "avatars")
	}
	if err := os.MkdirAll(heyDir, 0o700); err != nil {
		return nil, fmt.Errorf("create hey data dir: %w", err)
	}

	var authMgr *auth.Manager
	if existing, ok := cfg.AuthManager.(*auth.Manager); ok && existing != nil {
		authMgr = existing
	} else {
		authHTTP := &http.Client{Timeout: 30 * time.Second}
		authMgr = auth.NewManagerWithStore(cfg.BaseURL, authHTTP, heyDir, cs)
		if cfg.OAuthIssuerURL != "" || cfg.OAuthTokenURL != "" {
			authMgr.UseOAuthServer(cfg.OAuthIssuerURL, cfg.OAuthTokenURL)
		}
		if cfg.ClientID != "" {
			authMgr.SetClientID(cfg.ClientID)
		}
	}

	st, err := store.Open(ctx, store.Options{DBPath: dbPath, AvatarsDir: avatarsDir})
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}

	readURI, err := store.SQLiteURI(dbPath, "mode=ro&_pragma=busy_timeout(10000)")
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("resolve read db: %w", err)
	}
	readDB, err := sql.Open("sqlite", readURI)
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("open read db: %w", err)
	}

	sdkCfg := &hey.Config{BaseURL: cfg.BaseURL}
	httpCacheDir := ""
	if cfg.CacheDir != "" {
		httpCacheDir = filepath.Join(cfg.CacheDir, "hey-http")
		sdkCfg.CacheDir = httpCacheDir
		sdkCfg.CacheEnabled = true
	}
	sdkOpts := []hey.ClientOption{
		hey.WithAuthStrategy(&authStrategy{mgr: authMgr}),
		hey.WithUserAgent(version.UserAgent() + " " + hey.DefaultUserAgent),
	}
	rootSDK := hey.NewClient(sdkCfg, nil, sdkOpts...)

	rootCtx, rootCancel := context.WithCancel(context.Background())

	e := &Engine{
		cfg:             cfg,
		authMgr:         authMgr,
		store:           st,
		readDB:          readDB,
		rootSDK:         rootSDK,
		sdkCfg:          sdkCfg,
		sdkOpts:         sdkOpts,
		httpCacheDir:    httpCacheDir,
		draftStore:      NewDraftStore(filepath.Join(heyDir, "drafts.json")),
		rootCtx:         rootCtx,
		rootCancel:      rootCancel,
		topicGen:        make(map[int64]uint64),
		hydrateInflight: make(map[int64]*hydrateFlight),
		topicSaveLocks:  make(map[int64]*sync.Mutex),
		listener:        listener,
		outboxWake:      make(chan struct{}, 1),
		notifyWake:      make(chan struct{}, 1),
		notifyStop:      make(chan struct{}),
		shutdownCh:      make(chan struct{}),
		closeDone:       make(chan struct{}),
	}

	syncer := NewSyncer(st, rootSDK, rootSDK, sdkCfg, sdkOpts, authMgr, cfg.BaseURL, cfg.AccountID)
	syncer.OnCommitted = func(ev ChangeEvent) {
		e.scheduleNotify(ev, false)
	}
	syncer.HydrateFn = func(hCtx context.Context, client *hey.Client, topicID, accID int64, complete bool) (int, bool, error) {
		return e.hydrateTopicWithClient(hCtx, client, topicID, accID, complete)
	}
	syncer.OnTopicsMutated = e.bumpTopicGens
	e.syncer = syncer

	authMgr.OnCredentialCleared(func() {
		e.clearHTTPCache()
		e.clearDirectoryCaches()
		e.scheduleNotify(ChangeEvent{Kind: "auth", Reason: "credential_cleared"}, true)
	})

	e.notifyWG.Add(1)
	go e.notifyLoop()

	unverified, metaErr := st.GetMeta(ctx, "identity_unverified")
	if metaErr != nil {
		_ = e.Close()
		return nil, fmt.Errorf("check identity state: %w", metaErr)
	}
	storedBaseURL, baseErr := st.GetMeta(ctx, "base_url")
	if baseErr != nil {
		_ = e.Close()
		return nil, fmt.Errorf("check bound base_url: %w", baseErr)
	}
	if storedBaseURL != "" && storedBaseURL != NormalizedBaseURL(cfg.BaseURL) {
		if setErr := st.SetMeta(ctx, "identity_unverified", "1"); setErr != nil {
			_ = e.Close()
			return nil, fmt.Errorf("quarantine base_url mismatch: %w", setErr)
		}
		unverified = "1"
	}
	if unverified != "1" {
		e.identityVerified.Store(true)
	}

	e.RecoverStaleInFlightSends(ctx)
	e.startOutboxWorker()

	return e, nil
}

func (e *Engine) closeStores() error {
	e.closeStoresOnce.Do(func() {
		if e.readDB != nil {
			if err := e.readDB.Close(); err != nil && e.closeStoresErr == nil {
				e.closeStoresErr = err
			}
		}
		if e.store != nil {
			if err := e.store.Close(); err != nil && e.closeStoresErr == nil {
				e.closeStoresErr = err
			}
		}
	})
	return e.closeStoresErr
}

func (e *Engine) finishCloseDone() {
	e.closeDoneOnce.Do(func() {
		close(e.closeDone)
	})
}

// Close cancels active watch/sync contexts, drains coalesced callbacks without
// deadlocking if invoked re-entrantly from OnStoreChanged (before or during drain),
// and closes SQLite.
func (e *Engine) Close() error {
	if !e.closing.CompareAndSwap(false, true) {
		if e.inNotifyCallback.Load() {
			return nil
		}
		<-e.closeDone
		return e.closeStoresErr
	}

	close(e.shutdownCh)
	e.rootCancel()
	_ = e.StopWatch()
	e.syncMu.Lock()
	e.closed.Store(true)
	e.syncMu.Unlock()

	if !e.inNotifyCallback.Load() {
		e.bgWG.Wait()
	}

	close(e.notifyStop)
	notifyDone := make(chan struct{})
	go func() {
		e.notifyWG.Wait()
		close(notifyDone)
	}()

	if e.inNotifyCallback.Load() {
		select {
		case <-notifyDone:
			_ = e.closeStores()
			e.finishCloseDone()
		case <-time.After(150 * time.Millisecond):
			// Re-entrant Close() inside OnStoreChanged: notifyLoop defer closes stores on unwind.
		}
	} else {
		<-notifyDone
		_ = e.closeStores()
		e.finishCloseDone()
	}
	return e.closeStoresErr
}

// Store returns the underlying local SQLite store.
func (e *Engine) Store() *store.Store { return e.store }

// ReadDB returns the read-only SQLite connection pool.
func (e *Engine) ReadDB() *sql.DB { return e.readDB }

// Syncer returns the underlying Syncer.
func (e *Engine) Syncer() *Syncer { return e.syncer }

// Drafts returns the local DraftStore.
func (e *Engine) Drafts() *DraftStore { return e.draftStore }

// IsIdentityVerified reports whether the active store identity has been verified.
func (e *Engine) IsIdentityVerified() bool { return e.identityVerified.Load() }

// SetAgentHandler registers the Tier 0/1/2 fastagent handler (used by M3).
func (e *Engine) SetAgentHandler(h AgentHandler) {
	e.agentMu.Lock()
	e.agentHandler = h
	e.agentMu.Unlock()
}

// AgentHandler returns the registered AgentHandler, if any.
func (e *Engine) AgentHandler() AgentHandler {
	e.agentMu.RLock()
	defer e.agentMu.RUnlock()
	return e.agentHandler
}

// AuthManager returns the underlying auth manager.
func (e *Engine) AuthManager() *auth.Manager { return e.authMgr }

// AvatarsDir returns the configured avatar cache directory.
func (e *Engine) AvatarsDir() string {
	if e.store != nil {
		return e.store.AvatarsDir()
	}
	return e.cfg.AvatarsDir
}

func (e *Engine) attachmentsDir() string {
	if e.cfg.CacheDir != "" {
		return filepath.Join(e.cfg.CacheDir, "attachments")
	}
	if e.cfg.FilesDir != "" {
		return filepath.Join(e.cfg.FilesDir, "attachments")
	}
	return ""
}

func removeDirContents(dir string) error {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if remErr := os.RemoveAll(filepath.Join(dir, entry.Name())); remErr != nil {
			return remErr
		}
	}
	return nil
}

func (e *Engine) sdk() *hey.Client {
	e.sdkMu.RLock()
	defer e.sdkMu.RUnlock()
	return e.rootSDK
}

func (e *Engine) currentIdentityEpoch() uint64 {
	e.hydrateMu.Lock()
	defer e.hydrateMu.Unlock()
	return e.identityEpoch
}

func (e *Engine) bumpTopicGens(topicIDs []int64) {
	if len(topicIDs) == 0 {
		return
	}
	e.hydrateMu.Lock()
	for _, tid := range topicIDs {
		if tid > 0 {
			e.topicGen[tid]++
		}
	}
	e.hydrateMu.Unlock()
}

func (e *Engine) resetSDKClientsLocked() {
	if e.sdkCfg == nil {
		return
	}
	fresh := hey.NewClient(e.sdkCfg, nil, e.sdkOpts...)
	e.sdkMu.Lock()
	e.rootSDK = fresh
	e.sdkMu.Unlock()
	if e.syncer != nil {
		e.syncer.ResetClients(fresh, fresh)
	}
}

func (e *Engine) clearManagedAttachmentPathsLocked(ctx context.Context) error {
	if e.store == nil {
		return nil
	}
	e.downloadMetaMu.Lock()
	defer e.downloadMetaMu.Unlock()

	raw, err := e.store.GetMeta(ctx, managedAttachmentsMetaKey)
	if err != nil || strings.TrimSpace(raw) == "" {
		return err
	}
	var paths []string
	if err := json.Unmarshal([]byte(raw), &paths); err != nil {
		return nil
	}
	for _, p := range paths {
		if p == "" {
			continue
		}
		if remErr := os.Remove(p); remErr != nil && !os.IsNotExist(remErr) {
			return remErr
		}
	}
	return nil
}

func (e *Engine) clearHTTPCache() {
	if e.httpCacheDir != "" {
		_ = hey.NewCache(e.httpCacheDir).Clear()
	}
}

func (e *Engine) clearDirectoryCaches() {
	e.cacheMu.Lock()
	e.cacheEpoch++
	e.labelsCache = nil
	e.labelsCachedAt = time.Time{}
	e.contactsCache = nil
	e.contactsCachedAt = time.Time{}
	e.cacheMu.Unlock()
}

// scheduleNotify enqueues a post-commit invalidation event without blocking or acquiring Engine locks.
func (e *Engine) scheduleNotify(ev ChangeEvent, immediate bool) {
	if e.listener == nil {
		return
	}
	select {
	case <-e.notifyStop:
		return
	default:
	}

	e.notifyMu.Lock()
	matched := false
	for i := range e.notifyPending {
		if e.notifyPending[i].Kind == ev.Kind && e.notifyPending[i].BoxKind == ev.BoxKind && e.notifyPending[i].TopicID == ev.TopicID {
			e.notifyPending[i] = ev
			matched = true
			break
		}
	}
	if !matched {
		if len(e.notifyPending) < maxPendingNotifies {
			e.notifyPending = append(e.notifyPending, ev)
		} else {
			e.notifyOverflow = true
			if ev.Kind == "auth" {
				for i := len(e.notifyPending) - 1; i >= 0; i-- {
					if e.notifyPending[i].Kind != "auth" {
						e.notifyPending[i] = ev
						break
					}
				}
			}
		}
	}
	if immediate {
		e.notifyImmediate = true
	}
	e.notifyMu.Unlock()

	select {
	case e.notifyWake <- struct{}{}:
	default:
	}
}

func (e *Engine) notifyLoop() {
	defer func() {
		e.notifyWG.Done()
		if e.closed.Load() {
			_ = e.closeStores()
			e.finishCloseDone()
		}
	}()
	var timer *time.Timer
	var timerC <-chan time.Time

	drainPending := func() []ChangeEvent {
		e.notifyMu.Lock()
		batch := e.notifyPending
		overflow := e.notifyOverflow
		e.notifyPending = nil
		e.notifyOverflow = false
		e.notifyImmediate = false
		e.notifyMu.Unlock()
		if overflow {
			hasFullSync := false
			for _, ev := range batch {
				if ev.Kind == "sync" && ev.BoxKind == "" && ev.TopicID == 0 {
					hasFullSync = true
					break
				}
			}
			if !hasFullSync {
				batch = append(batch, ChangeEvent{Kind: "sync", Reason: "overflow"})
			}
		}
		return batch
	}

	flush := func() {
		if timer != nil {
			timer.Stop()
			timer = nil
			timerC = nil
		}
		if e.listener == nil {
			e.notifyMu.Lock()
			e.notifyPending = nil
			e.notifyOverflow = false
			e.notifyImmediate = false
			e.notifyMu.Unlock()
			return
		}
		for {
			batch := drainPending()
			if len(batch) == 0 {
				return
			}
			for _, ev := range batch {
				data, err := json.Marshal(ev)
				if err == nil {
					e.inNotifyCallback.Store(true)
					e.listener.OnStoreChanged(string(data))
					e.inNotifyCallback.Store(false)
				}
			}
			e.notifyMu.Lock()
			again := len(e.notifyPending) > 0 && (e.notifyImmediate || e.notifyOverflow)
			e.notifyMu.Unlock()
			if !again {
				return
			}
		}
	}

	for {
		select {
		case <-e.notifyStop:
			flush()
			return
		case <-e.notifyWake:
			e.notifyMu.Lock()
			hasPending := len(e.notifyPending) > 0 || e.notifyOverflow
			imm := e.notifyImmediate || e.notifyOverflow
			e.notifyMu.Unlock()
			if !hasPending {
				continue
			}
			if imm {
				flush()
				continue
			}
			if timer == nil {
				timer = time.NewTimer(notifyDebounce)
				timerC = timer.C
			}
		case <-timerC:
			flush()
		}
	}
}

// AuthStatus returns the current authentication state and cached user profile metadata.
func (e *Engine) AuthStatus(ctx context.Context) (AuthStatusDTO, error) {
	authed, err := e.authMgr.AuthenticationStatus()
	if err != nil {
		return AuthStatusDTO{}, err
	}
	installID, _ := e.authMgr.GetStore().InstallID()
	var name, email, avatarPath, initials string
	if e.identityVerified.Load() {
		name, _ = e.store.GetMeta(ctx, "user_name")
		email, _ = e.store.GetMeta(ctx, "user_email")
		avatarPath, _ = e.store.GetMeta(ctx, "user_avatar_path")
		initials, _ = e.store.GetMeta(ctx, "user_initials")
		if initials == "" && (name != "" || email != "") {
			initials = mailhtml.InitialsFor(name, email)
		}
	}
	return AuthStatusDTO{
		Authenticated:  authed,
		BaseURL:        e.cfg.BaseURL,
		UserName:       name,
		UserEmail:      email,
		UserAvatarPath: avatarPath,
		UserInitials:   initials,
		InstallID:      installID,
	}, nil
}

// BeginLogin starts a process-death-safe PKCE mobile login flow.
func (e *Engine) BeginLogin(redirectURI string) (string, error) {
	if redirectURI == "" {
		redirectURI = e.cfg.RedirectURI
	}
	return e.authMgr.BeginLogin(redirectURI)
}

// CompleteLogin finishes a mobile PKCE OAuth login from callbackURI,
// serializing login completion and marking any existing local state unverified
// before persisting credentials so even a mid-switch process kill isolates the previous user.
func (e *Engine) CompleteLogin(ctx context.Context, callbackURI string) error {
	loginCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	loginDone := make(chan struct{})
	defer close(loginDone)
	go func() {
		select {
		case <-e.shutdownCh:
			cancel()
		case <-loginDone:
		}
	}()

	e.loginMu.Lock()
	defer e.loginMu.Unlock()

	state, err := e.prepareIdentitySwitch(loginCtx)
	if err != nil {
		return err
	}
	if err := e.authMgr.CompleteLogin(loginCtx, callbackURI); err != nil {
		e.rollbackPreparedIdentitySwitch(loginCtx, state)
		return err
	}
	if err := e.isolateIdentityOnLogin(loginCtx, state); err != nil {
		return err
	}
	e.scheduleNotify(ChangeEvent{Kind: "auth", Reason: "login"}, true)
	return nil
}

// CancelLogin discards any persisted pending OAuth login state.
func (e *Engine) CancelLogin() error {
	return e.authMgr.CancelLogin()
}

// LoginWithToken stores a bearer token for dev/CLI login, isolating any
// previously cached user data if the token belongs to a different or unverified identity.
func (e *Engine) LoginWithToken(token string) error {
	e.loginMu.Lock()
	defer e.loginMu.Unlock()

	state, err := e.prepareIdentitySwitch(e.rootCtx)
	if err != nil {
		return err
	}
	if err := e.authMgr.LoginWithToken(token); err != nil {
		e.rollbackPreparedIdentitySwitch(e.rootCtx, state)
		return err
	}
	if err := e.isolateIdentityOnLogin(e.rootCtx, state); err != nil {
		return err
	}
	e.scheduleNotify(ChangeEvent{Kind: "auth", Reason: "login_token"}, true)
	return nil
}

type identitySwitchState struct {
	hadBoundIdentity     bool
	hadLocalDrafts       bool
	wasAlreadyUnverified bool
	wasDraftsUnverified  bool
	wasQuarantineReset   bool
}

func (e *Engine) prepareIdentitySwitch(ctx context.Context) (identitySwitchState, error) {
	e.syncMu.Lock()
	defer e.syncMu.Unlock()
	if e.closed.Load() || e.store == nil {
		return identitySwitchState{}, context.Canceled
	}
	prevUnverified, uvErr := e.store.GetMeta(ctx, "identity_unverified")
	if uvErr != nil {
		return identitySwitchState{}, fmt.Errorf("read identity guard: %w", uvErr)
	}
	prevDraftsUnverified, duErr := e.store.GetMeta(ctx, "drafts_unverified")
	if duErr != nil {
		return identitySwitchState{}, fmt.Errorf("read drafts guard: %w", duErr)
	}
	prevQuarantineReset, qrErr := e.store.GetMeta(ctx, "quarantine_reset")
	if qrErr != nil {
		return identitySwitchState{}, fmt.Errorf("read quarantine reset guard: %w", qrErr)
	}
	existingUser, uErr := e.store.GetMeta(ctx, "user_id")
	if uErr != nil {
		return identitySwitchState{}, fmt.Errorf("read bound user_id: %w", uErr)
	}
	existingBase, bErr := e.store.GetMeta(ctx, "base_url")
	if bErr != nil {
		return identitySwitchState{}, fmt.Errorf("read bound base_url: %w", bErr)
	}
	e.identityResetMu.Lock()
	drafts, dErr := e.draftStore.List()
	if dErr != nil {
		e.identityResetMu.Unlock()
		return identitySwitchState{}, fmt.Errorf("read local drafts: %w", dErr)
	}
	st := identitySwitchState{
		hadBoundIdentity:     existingUser != "" || existingBase != "",
		hadLocalDrafts:       len(drafts) > 0,
		wasAlreadyUnverified: prevUnverified == "1" || !e.identityVerified.Load(),
		wasDraftsUnverified:  prevDraftsUnverified == "1",
		wasQuarantineReset:   prevQuarantineReset == "1",
	}
	if st.hadBoundIdentity || st.hadLocalDrafts || st.wasDraftsUnverified || st.wasQuarantineReset {
		if err := e.store.SetMeta(ctx, "identity_unverified", "1"); err != nil {
			e.identityResetMu.Unlock()
			return identitySwitchState{}, fmt.Errorf("mark identity unverified: %w", err)
		}
		if !st.hadBoundIdentity && st.hadLocalDrafts {
			if err := e.store.SetMeta(ctx, "drafts_unverified", "1"); err != nil {
				if !st.wasAlreadyUnverified {
					_ = e.store.SetMeta(ctx, "identity_unverified", "")
				}
				e.identityResetMu.Unlock()
				return identitySwitchState{}, fmt.Errorf("mark drafts unverified: %w", err)
			}
		}
		e.identityVerified.Store(false)
	}
	e.identityResetMu.Unlock()
	return st, nil
}

func (e *Engine) rollbackPreparedIdentitySwitch(ctx context.Context, st identitySwitchState) {
	if (!st.hadBoundIdentity && !st.hadLocalDrafts && !st.wasDraftsUnverified && !st.wasQuarantineReset) || st.wasAlreadyUnverified {
		return
	}
	if e.closed.Load() {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	e.syncMu.Lock()
	defer e.syncMu.Unlock()
	if !e.closed.Load() && e.store != nil {
		if !st.wasDraftsUnverified {
			if err := e.store.SetMeta(cleanupCtx, "drafts_unverified", ""); err != nil {
				return
			}
		}
		if err := e.store.SetMeta(cleanupCtx, "identity_unverified", ""); err != nil {
			return
		}
		e.identityVerified.Store(true)
	}
}

func (e *Engine) isolateIdentityOnLogin(ctx context.Context, st identitySwitchState) error {
	_ = e.StopWatch()
	e.syncMu.Lock()
	defer e.syncMu.Unlock()
	if e.closed.Load() {
		return context.Canceled
	}
	if st.wasQuarantineReset {
		if resetErr := e.resetLocalUserDataLocked(ctx); resetErr != nil {
			return resetErr
		}
		e.identityVerified.Store(true)
		return nil
	}
	if !st.hadBoundIdentity {
		// No synced user_id existed yet: any pre-existing local drafts or caches
		// have unverified ownership and must be wiped so they cannot leak across users.
		if st.hadLocalDrafts || st.wasDraftsUnverified {
			if resetErr := e.resetLocalUserDataLocked(ctx); resetErr != nil {
				return resetErr
			}
		} else {
			e.clearHTTPCache()
			e.clearDirectoryCaches()
			e.resetSDKClientsLocked()
			_ = e.store.SetMeta(ctx, "identity_unverified", "")
		}
		e.identityVerified.Store(true)
		return nil
	}
	// A previous identity was bound in mail.db. Verify the newly persisted credential
	// before exposing local data; only a confirmed ErrIdentityMismatch triggers
	// destructive reset, while transient errors keep old data hidden and preserved.
	if _, err := e.syncer.VerifyAndBind(ctx); err != nil {
		if !errors.Is(err, store.ErrIdentityMismatch) {
			return err
		}
		if resetErr := e.resetLocalUserDataLocked(ctx); resetErr != nil {
			return resetErr
		}
		if _, bindErr := e.syncer.VerifyAndBind(ctx); bindErr != nil {
			return bindErr
		}
	} else {
		if clearErr := e.store.SetMeta(ctx, "identity_unverified", ""); clearErr != nil {
			return clearErr
		}
	}
	e.identityVerified.Store(true)
	return nil
}

// Logout persists a durable quarantine before removing credentials, wipes cached
// user mail, drafts, avatars, and HTTP cache, and only clears the quarantine once
// local cleanup succeeds.
func (e *Engine) Logout() error {
	_ = e.StopWatch()
	e.loginMu.Lock()
	defer e.loginMu.Unlock()
	e.syncMu.Lock()
	defer e.syncMu.Unlock()

	if e.closed.Load() {
		return context.Canceled
	}

	prevUnverified := false
	prevQuarantineReset := false
	if e.store != nil {
		if uv, err := e.store.GetMeta(e.rootCtx, "identity_unverified"); err == nil && uv == "1" {
			prevUnverified = true
		}
		if qr, err := e.store.GetMeta(e.rootCtx, "quarantine_reset"); err == nil && qr == "1" {
			prevQuarantineReset = true
		}
		if err := e.store.SetMeta(e.rootCtx, "identity_unverified", "1"); err != nil {
			return fmt.Errorf("quarantine local store before logout: %w", err)
		}
		if err := e.store.SetMeta(e.rootCtx, "quarantine_reset", "1"); err != nil {
			if !prevUnverified {
				_ = e.store.SetMeta(e.rootCtx, "identity_unverified", "")
			}
			return fmt.Errorf("quarantine reset state before logout: %w", err)
		}
	}
	e.identityResetMu.Lock()
	e.identityVerified.Store(false)
	e.identityResetMu.Unlock()

	logoutErr := e.authMgr.Logout()
	pendingErr := e.authMgr.CancelLogin()
	authed, statusErr := e.authMgr.AuthenticationStatus()
	if logoutErr == nil || (statusErr == nil && !authed) {
		resetErr := e.resetLocalUserDataLocked(e.rootCtx)
		if resetErr == nil {
			e.identityVerified.Store(true)
		} else if logoutErr == nil {
			logoutErr = resetErr
		}
		if logoutErr == nil && pendingErr != nil {
			logoutErr = pendingErr
		}
		e.scheduleNotify(ChangeEvent{Kind: "auth", Reason: "logout"}, true)
		return logoutErr
	}

	// Credential deletion failed while credentials remain active: restore previous guard state.
	if e.store != nil {
		if !prevQuarantineReset {
			_ = e.store.SetMeta(e.rootCtx, "quarantine_reset", "")
		}
		if !prevUnverified {
			_ = e.store.SetMeta(e.rootCtx, "identity_unverified", "")
			e.identityVerified.Store(true)
		}
	}
	return logoutErr
}

// resetLocalUserDataLocked wipes identity-scoped local state (SQLite mail/meta rows,
// avatars, drafts, HTTP cache, directory caches) so a subsequent user never sees
// or fails identity binding against the previous user's data. Caller holds syncMu.
func (e *Engine) resetLocalUserDataLocked(ctx context.Context) error {
	e.stopBackgroundAvatars()
	e.identityResetMu.Lock()
	defer e.identityResetMu.Unlock()

	e.clearHTTPCache()
	e.clearDirectoryCaches()
	e.resetSDKClientsLocked()

	e.hydrateMu.Lock()
	e.identityEpoch++
	clear(e.topicGen)
	e.hydrateMu.Unlock()

	var draftErr error
	if e.clearDraftsHook != nil {
		draftErr = e.clearDraftsHook()
	} else {
		draftErr = e.draftStore.Clear()
	}
	if draftErr != nil {
		return fmt.Errorf("clear local drafts: %w", draftErr)
	}

	e.topicSaveMu.Lock()
	for tid, mu := range e.topicSaveLocks {
		if mu.TryLock() {
			delete(e.topicSaveLocks, tid)
			mu.Unlock()
		}
	}
	e.topicSaveMu.Unlock()

	if attDir := e.attachmentsDir(); attDir != "" {
		if err := removeDirContents(attDir); err != nil {
			return fmt.Errorf("clear cached attachments: %w", err)
		}
	}
	if err := e.clearManagedAttachmentPathsLocked(ctx); err != nil {
		return fmt.Errorf("clear managed download paths: %w", err)
	}

	if e.store != nil {
		if avatarsDir := e.store.AvatarsDir(); avatarsDir != "" {
			if entries, err := os.ReadDir(avatarsDir); err == nil {
				for _, entry := range entries {
					_ = os.RemoveAll(filepath.Join(avatarsDir, entry.Name()))
				}
			}
		}
		if dbPath := e.store.Path(); dbPath != "" {
			return WithSyncLock(ctx, dbPath, func() error {
				return e.store.ClearUserData(ctx)
			})
		}
	}
	return nil
}

// SyncOnce executes a fast two-phase (or incremental) sync pass, falling back
// cleanly to legacy sync when /sync/* is unsupported by the server.
func (e *Engine) SyncOnce(ctx context.Context, full bool) (SyncResultDTO, error) {
	return e.SyncOnceWithOptions(ctx, FastSyncOptions{Full: full})
}

// SyncOnceWithOptions executes a sync pass with explicit FastSyncOptions.
func (e *Engine) SyncOnceWithOptions(ctx context.Context, opts FastSyncOptions) (SyncResultDTO, error) {
	syncCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	syncDone := make(chan struct{})
	defer close(syncDone)
	go func() {
		select {
		case <-e.shutdownCh:
			cancel()
		case <-syncDone:
		}
	}()

	e.loginMu.Lock()
	defer e.loginMu.Unlock()
	e.syncMu.Lock()
	defer e.syncMu.Unlock()
	if e.closed.Load() || syncCtx.Err() != nil {
		return SyncResultDTO{}, context.Canceled
	}

	qReset, qErr := e.store.GetMeta(syncCtx, "quarantine_reset")
	if qErr != nil {
		return SyncResultDTO{}, qErr
	}
	dUnverified, dErr := e.store.GetMeta(syncCtx, "drafts_unverified")
	if dErr != nil {
		return SyncResultDTO{}, dErr
	}
	if qReset == "1" || dUnverified == "1" {
		if resetErr := e.resetLocalUserDataLocked(syncCtx); resetErr != nil {
			return SyncResultDTO{}, resetErr
		}
	}

	// If already bound & verified, flush pending outbox ops before sync reconciliation.
	if e.identityVerified.Load() {
		if uid, _ := e.store.GetMeta(syncCtx, "user_id"); uid != "" {
			_, _ = e.FlushOutbox(syncCtx)
		}
	}

	// Try two-phase fast sync (/sync/*) first.
	fastRes, fastErr := e.syncer.RunFastSync(syncCtx, opts)
	if fastErr != nil {
		if errors.Is(fastErr, store.ErrIdentityMismatch) {
			if resetErr := e.resetLocalUserDataLocked(syncCtx); resetErr != nil {
				return SyncResultDTO{}, resetErr
			}
			fastRes, fastErr = e.syncer.RunFastSync(syncCtx, opts)
		}
		if fastErr != nil {
			return SyncResultDTO{}, fastErr
		}
	}

	if fastRes.UsedFastSync {
		if !e.identityVerified.Load() {
			if clearErr := e.store.SetMeta(syncCtx, "identity_unverified", ""); clearErr != nil {
				return SyncResultDTO{}, clearErr
			}
			e.identityVerified.Store(true)
		}
		// Top 50 hot Imbox + user avatars were already fetched inside RunFastSync;
		// stream any remaining avatars in background.
		e.startBackgroundAvatars() //nolint:contextcheck // background avatar sync uses engine lifecycle context
		_, _ = e.FlushOutbox(syncCtx)
		return SyncResultDTO{
			DBPath:            e.store.Path(),
			BoxesSynced:       fastRes.BoxesSynced,
			ClearancesSynced:  fastRes.ClearancesSynced,
			TopicsHydrated:    fastRes.TopicsHydrated,
			AvatarsDownloaded: fastRes.AvatarsDownloaded,
		}, nil
	}

	accounts, err := e.syncer.VerifyAndBind(syncCtx)
	if errors.Is(err, store.ErrIdentityMismatch) {
		if resetErr := e.resetLocalUserDataLocked(syncCtx); resetErr != nil {
			return SyncResultDTO{}, resetErr
		}
		accounts, err = e.syncer.VerifyAndBind(syncCtx)
	}
	if err != nil {
		return SyncResultDTO{}, err
	}
	if !e.identityVerified.Load() {
		if clearErr := e.store.SetMeta(syncCtx, "identity_unverified", ""); clearErr != nil {
			return SyncResultDTO{}, clearErr
		}
		e.identityVerified.Store(true)
	}
	_, _ = e.FlushOutbox(syncCtx)

	boxesSynced, err := e.syncer.DiscoverAndRefreshBoxes(syncCtx, accounts, opts.Full)
	if err != nil {
		return SyncResultDTO{}, err
	}
	cleared, clrErr := e.syncer.RefreshClearances(syncCtx, accounts)
	if clrErr != nil && !errors.Is(clrErr, ErrIncompleteClearances) {
		return SyncResultDTO{}, clrErr
	}
	e.syncer.SyncSentBestEffort(syncCtx, opts.Full)

	skip := make(map[int64]bool)
	topicsHydrated := 0
	startedAt := time.Now()
	for steps := 0; ; steps++ {
		if !opts.Full && (steps >= incrementalMaxSteps || time.Since(startedAt) >= incrementalMaxDuration) {
			break
		}
		// Hydrate hot Imbox threads (New For You, Bubbled Up, top recent) before
		// spending steps walking deep box history pages.
		if prioWorked, hydrated, prioErr := e.syncer.HydratePriorityImboxBatch(syncCtx, accounts, skip); prioErr != nil {
			return SyncResultDTO{}, prioErr
		} else if prioWorked {
			topicsHydrated += hydrated
			continue
		}
		didWork, lockBusy, hydrated, stepErr := e.syncer.Step(syncCtx, accounts, skip)
		topicsHydrated += hydrated
		if stepErr != nil {
			return SyncResultDTO{}, stepErr
		}
		if !didWork || lockBusy {
			break
		}
	}

	// Offline Feed Guarantee: ensure up to 100 latest feedbox items are hydrated.
	if feedHydrated, fErr := e.syncer.EnsureFeedHydrated(syncCtx, 100); fErr == nil {
		topicsHydrated += feedHydrated
	}

	avatarStats, err := e.syncer.SyncPriorityAvatars(syncCtx, syncFastPhase1AvatarMax)
	if err != nil {
		return SyncResultDTO{}, fmt.Errorf("sync avatars: %w", err)
	}
	e.startBackgroundAvatars() //nolint:contextcheck // background avatar sync uses engine lifecycle context

	return SyncResultDTO{
		DBPath:            e.store.Path(),
		BoxesSynced:       boxesSynced,
		ClearancesSynced:  cleared,
		TopicsHydrated:    topicsHydrated,
		AvatarsDownloaded: avatarStats.Downloaded,
	}, nil
}

func (e *Engine) startBackgroundAvatars() {
	if e.closed.Load() || e.syncer == nil {
		return
	}
	e.bgAvatarMu.Lock()
	if e.bgAvatarCancel != nil || e.closed.Load() {
		e.bgAvatarMu.Unlock()
		return
	}
	bgCtx, cancel := context.WithCancel(e.rootCtx)
	e.bgAvatarCancel = cancel
	e.bgAvatarWG.Add(1)
	e.bgWG.Add(1)
	e.bgAvatarMu.Unlock()

	go func() {
		defer e.bgWG.Done()
		defer e.bgAvatarWG.Done()
		defer func() {
			cancel()
			e.bgAvatarMu.Lock()
			e.bgAvatarCancel = nil
			e.bgAvatarMu.Unlock()
		}()
		if bgCtx.Err() != nil {
			return
		}
		_, _ = e.syncer.SyncAvatars(bgCtx)
	}()
}

func (e *Engine) stopBackgroundAvatars() {
	e.bgAvatarMu.Lock()
	cancel := e.bgAvatarCancel
	e.bgAvatarMu.Unlock()
	if cancel != nil {
		cancel()
	}
	e.bgAvatarWG.Wait()
}

// VerifySQLiteHealth runs an isolated WAL + unicode61 FTS5 write/search/close/reopen probe.
func (e *Engine) VerifySQLiteHealth(ctx context.Context, probeText string) (map[string]any, error) {
	if probeText == "" {
		probeText = "heybrain sqlite unicode61 probe"
	}
	baseDir := e.cfg.CacheDir
	if baseDir == "" {
		baseDir = filepath.Dir(e.store.Path())
	}
	probeDB := filepath.Join(baseDir, "sqlite-health-probe.db")
	_ = os.Remove(probeDB)
	_ = os.Remove(probeDB + "-wal")
	_ = os.Remove(probeDB + "-shm")
	defer func() {
		_ = os.Remove(probeDB)
		_ = os.Remove(probeDB + "-wal")
		_ = os.Remove(probeDB + "-shm")
	}()

	s1, err := store.Open(ctx, store.Options{DBPath: probeDB})
	if err != nil {
		return nil, err
	}
	if commitErr := s1.CommitBoxPage(ctx, store.BoxPageCommit{
		BoxID: 1,
		Postings: []store.PostingRecord{{
			ID: 1, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 99,
			Kind: "topic", Subject: probeText, SenderName: "Probe", SenderEmail: "probe@example.com",
		}},
	}); commitErr != nil {
		_ = s1.Close()
		return nil, commitErr
	}
	if closeErr := s1.Close(); closeErr != nil {
		return nil, closeErr
	}

	s2, err := store.Open(ctx, store.Options{DBPath: probeDB})
	if err != nil {
		return nil, err
	}
	defer func() { _ = s2.Close() }()

	readURI, err := store.SQLiteURI(probeDB, "mode=ro&_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, err
	}
	rdb, err := sql.Open("sqlite", readURI)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rdb.Close() }()

	var hits int
	if err := rdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM mail_fts WHERE mail_fts MATCH ?`, sanitizeFTSQuery(probeText)).Scan(&hits); err != nil {
		return nil, err
	}
	var journalMode string
	_ = rdb.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journalMode)

	return map[string]any{
		"ok":             hits > 0,
		"fts_hits":       hits,
		"journal_mode":   journalMode,
		"schema_version": store.CurrentSchemaVersion,
	}, nil
}
