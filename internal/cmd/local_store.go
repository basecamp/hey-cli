package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/auth"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/htmlutil"
	"github.com/basecamp/hey-cli/internal/mail"
	"github.com/basecamp/hey-cli/internal/store"
	"github.com/basecamp/hey-cli/internal/threadload"
)

const (
	localBoxPageSize     = 50
	syncHydrateWorkers   = 4
	localPageCursorPrefx = "local:"
)

var syncThreadLimits = threadload.Limits{
	MaxPages:           threadload.DefaultLimits.MaxPages,
	MaxEntries:         threadload.DefaultLimits.MaxEntries,
	MaxMessageRequests: threadload.DefaultLimits.MaxMessageRequests,
	MaxRetries:         1,
	Concurrency:        syncHydrateWorkers,
	MaxRetainedBytes:   threadload.DefaultLimits.MaxRetainedBytes,
	Deadline:           threadload.DefaultLimits.Deadline,
}

func openVerifiedLocalStore(ctx context.Context, readOnly bool) (*store.Store, bool) {
	if appEndpoint() || cfg == nil || !store.Exists(config.DBPath()) {
		return nil, false
	}
	s, err := store.Open(ctx, store.Options{ReadOnly: readOnly})
	if err != nil {
		return nil, false
	}
	meta, err := s.AllMeta(ctx)
	if err != nil || !storeMatchesVerifiedIdentity(ctx, meta) {
		_ = s.Close()
		return nil, false
	}
	return s, true
}

// canUseLocalStore reports whether the current invocation may read from the local
// SQLite store, returning an opened read-only Store and the effective account ID
// (0 means all accounts). Callers are responsible for closing the returned Store.
func canUseLocalStore(ctx context.Context) (*store.Store, int64, bool) {
	if liveFlag {
		return nil, 0, false
	}
	s, ok := openVerifiedLocalStore(ctx, true)
	if !ok {
		return nil, 0, false
	}
	accID, ok := resolveLocalAccountScope(ctx, s)
	if !ok {
		_ = s.Close()
		return nil, 0, false
	}
	return s, accID, true
}

// openLocalStoreForWrite opens the local SQLite store read-write if it already
// exists and matches the verified active (origin, user_id). It never creates a
// brand-new mail.db during routine reads or write-throughs.
func openLocalStoreForWrite(ctx context.Context) (*store.Store, bool) {
	return openVerifiedLocalStore(ctx, false)
}

// storeMatchesVerifiedIdentity verifies that mail.db is explicitly bound to
// the active server origin and authenticated HEY user_id. When the active
// credential's SHA-256 fingerprint matches the stored verified fingerprint, no
// network round-trip is needed; otherwise it verifies user_id via an uncached
// /identity.json request so a different user or token can never read or mutate
// another user's local mail store.
func storeMatchesVerifiedIdentity(ctx context.Context, meta map[string]string) bool {
	if cfg == nil {
		return false
	}
	cfgBase := normalizedBaseURL(cfg.BaseURL)
	dbBase := normalizedBaseURL(meta["base_url"])
	dbUserID := strings.TrimSpace(meta["user_id"])
	if cfgBase == "" || dbBase == "" || dbBase != cfgBase || dbUserID == "" {
		return false
	}

	credFP := credentialFingerprintFor(cfgBase, authMgr)
	if credFP != "" && meta["credential_fingerprint"] == credFP {
		return true
	}

	identity, err := fetchVerifiedIdentity(ctx, rootSDK)
	if err != nil || identity == nil || identity.Id <= 0 {
		return false
	}
	return strconv.FormatInt(identity.Id, 10) == dbUserID
}

// fetchVerifiedIdentity fetches /identity.json bypassing the SDK ETag cache so
// cached responses from a previous credential cannot spoof identity binding.
func fetchVerifiedIdentity(ctx context.Context, fallback *hey.Client) (*generated.Identity, error) {
	client := fallback
	if sdkClientCfg != nil {
		uncached := *sdkClientCfg
		uncached.CacheEnabled = false
		uncached.CacheDir = ""
		client = hey.NewClient(&uncached, nil, sdkClientOpts...)
	}
	if client == nil {
		return nil, errors.New("SDK client is not initialized")
	}
	identity, err := client.Identity().GetIdentity(ctx)
	if err != nil {
		return nil, apierr.FromSDK(err)
	}
	return identity, nil
}

// credentialFingerprintFor computes a non-reversible SHA-256 fingerprint of the
// active credential for origin so subsequent commands using the exact same
// verified credential can use mail.db offline without extra /identity.json calls.
func credentialFingerprintFor(origin string, mgr *auth.Manager) string {
	if origin == "" {
		return ""
	}
	if envToken := os.Getenv("HEY_TOKEN"); envToken != "" {
		sum := sha256.Sum256([]byte(origin + "\x00env\x00" + envToken))
		return hex.EncodeToString(sum[:])
	}
	if mgr == nil {
		return ""
	}
	creds, err := mgr.GetStore().Load(mgr.CredentialKey())
	if err != nil || creds == nil {
		return ""
	}
	secret := creds.RefreshToken
	if secret == "" {
		secret = creds.AccessToken
	}
	if secret == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(origin + "\x00" + mgr.CredentialKey() + "\x00" + secret))
	return hex.EncodeToString(sum[:])
}

func resolveLocalAccountScope(ctx context.Context, s *store.Store) (int64, bool) {
	if cfg == nil || cfg.AccountID == "" || cfg.AccountID == config.AllAccounts {
		return 0, true
	}
	accID, err := strconv.ParseInt(cfg.AccountID, 10, 64)
	if err != nil || accID <= 0 {
		return 0, false
	}
	count, err := s.CountBoxesForAccount(ctx, accID)
	if err != nil || count == 0 {
		return 0, false
	}
	return accID, true
}

func scopedCoverageAccounts(ctx context.Context, s *store.Store, accID int64) ([]int64, bool) {
	if accID > 0 {
		return []int64{accID}, true
	}
	raw, err := s.GetMeta(ctx, "synced_accounts")
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, false
	}
	parts := strings.Split(raw, ",")
	out := make([]int64, 0, len(parts))
	for _, p := range parts {
		id, parseErr := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if parseErr != nil || id <= 0 {
			return nil, false
		}
		out = append(out, id)
	}
	return out, len(out) > 0
}

func hasAccountMetaCoverage(ctx context.Context, s *store.Store, accID int64, keyPrefix string) bool {
	accounts, ok := scopedCoverageAccounts(ctx, s, accID)
	if !ok {
		return false
	}
	for _, id := range accounts {
		if v, err := s.GetMeta(ctx, keyPrefix+strconv.FormatInt(id, 10)); err != nil || v != "1" {
			return false
		}
	}
	return true
}

func hasBoxListCoverage(ctx context.Context, s *store.Store, accID int64) bool {
	return hasAccountMetaCoverage(ctx, s, accID, "boxes_discovered:")
}

func hasFullMailboxCoverage(ctx context.Context, s *store.Store, accID int64) bool {
	if !hasBoxListCoverage(ctx, s, accID) {
		return false
	}
	accounts, ok := scopedCoverageAccounts(ctx, s, accID)
	if !ok {
		return false
	}
	for _, id := range accounts {
		if count, err := s.CountBoxesForAccount(ctx, id); err != nil || count == 0 {
			return false
		}
	}
	unsynced, err := s.AnyBoxUnsynced(ctx, accID)
	return err == nil && !unsynced
}

func hasClearanceCoverage(ctx context.Context, s *store.Store, accID int64) bool {
	return hasAccountMetaCoverage(ctx, s, accID, "clearances_synced:")
}

func normalizedBaseURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if origin, err := config.Origin(raw); err == nil && origin != "" {
		return origin
	}
	return strings.TrimRight(raw, "/")
}

func openSyncLock(dbPath string) (*flock.Flock, error) {
	lockPath := filepath.Join(filepath.Dir(dbPath), "sync.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	_ = f.Close()
	_ = os.Chmod(lockPath, 0o600)
	return flock.New(lockPath), nil
}

// trySyncLock acquires a non-blocking flock on <dbDir>/sync.lock.
func trySyncLock(dbPath string) (*flock.Flock, bool) {
	if dbPath == "" {
		return nil, true
	}
	fl, err := openSyncLock(dbPath)
	if err != nil {
		return nil, false
	}
	locked, err := fl.TryLock()
	if err != nil || !locked {
		return nil, false
	}
	return fl, true
}

// lockSyncContext acquires <dbDir>/sync.lock cooperatively, respecting ctx.
func lockSyncContext(ctx context.Context, dbPath string) (*flock.Flock, error) {
	if dbPath == "" {
		return nil, nil
	}
	fl, err := openSyncLock(dbPath)
	if err != nil {
		return nil, err
	}
	locked, err := fl.TryLockContext(ctx, 25*time.Millisecond)
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, errors.New("could not acquire sync.lock")
	}
	return fl, nil
}

func syncTargetAccounts(identity *generated.Identity) []int64 {
	if cfg != nil && cfg.AccountID != "" && cfg.AccountID != config.AllAccounts {
		if id, err := strconv.ParseInt(cfg.AccountID, 10, 64); err == nil && id > 0 {
			return []int64{id}
		}
	}
	if identity != nil {
		var ids []int64
		for _, acc := range identity.Accounts {
			if linkedAccountAccessible(acc) && acc.Id > 0 {
				ids = append(ids, acc.Id)
			}
		}
		if len(ids) > 0 {
			return ids
		}
	}
	return []int64{0}
}

func boxSyncPriority(kind string) int {
	switch kind {
	case hey.BoxKindImbox:
		return 0
	case hey.BoxKindLater:
		return 1
	case hey.BoxKindSetAside:
		return 2
	case hey.BoxKindBubbleUp:
		return 3
	case hey.BoxKindFeed:
		return 4
	case hey.BoxKindTrail:
		return 5
	default:
		return 6
	}
}

func sortedBoxesForSync(boxes []generated.Box) []generated.Box {
	sorted := make([]generated.Box, len(boxes))
	copy(sorted, boxes)
	sort.SliceStable(sorted, func(i, j int) bool {
		pi, pj := boxSyncPriority(sorted[i].Kind), boxSyncPriority(sorted[j].Kind)
		if pi != pj {
			return pi < pj
		}
		return sorted[i].Id < sorted[j].Id
	})
	return sorted
}

func readBoxPageForSync(ctx context.Context, client *hey.Client, box generated.Box, page string) (*generated.BoxShowResponse, error) {
	if resp, named, err := mail.ReadNamedBox(ctx, client, box.Kind, page); named {
		if err != nil {
			return nil, apierr.FromSDK(err)
		}
		return resp, nil
	}
	var cursor *string
	if page != "" {
		cursor = &page
	}
	resp, err := client.Boxes().Get(ctx, box.Id, &generated.GetBoxParams{Page: cursor})
	if err != nil {
		return nil, apierr.FromSDK(err)
	}
	return resp, nil
}

// hydrateTopicToStore loads a topic through threadload.Load (read-only
// endpoints; NEVER calls MarkSeen) and persists it with full metadata.
func hydrateTopicToStore(ctx context.Context, s *store.Store, client *hey.Client, topicID, fallbackAccountID int64) (int, error) {
	if topicID <= 0 {
		return 0, nil
	}
	accID := fallbackAccountID
	var posting store.PostingRecord
	var hasPosting bool
	if p, ok, err := s.PostingByTopicID(ctx, topicID); err == nil && ok {
		posting = p
		hasPosting = true
		if p.AccountID > 0 {
			accID = p.AccountID
		}
	}
	msgClient := client
	if _, scoped := client.AccountID(); !scoped && accID > 0 && rootSDK != nil {
		if c, err := rootSDK.ForAccount(ctx, accID); err == nil {
			msgClient = c
		}
	}

	thread, err := threadload.Load(ctx, threadload.NewSDKSource(msgClient), threadload.Request{
		TopicID:           topicID,
		Hydrate:           true,
		RetainRecipients:  true,
		RetainReceivedVia: true,
		Limits:            syncThreadLimits,
	})
	if err != nil {
		return 0, err
	}
	if len(thread.Entries) == 0 {
		return 0, nil
	}
	if err := saveLoadedThread(ctx, s, topicID, accID, thread, true, true, true, hasPosting, posting); err != nil {
		return 0, err
	}
	return len(thread.Entries), nil
}

// persistLoadedThread best-effort persists a thread loaded via threadload.Load
// into the local store when it exists and matches the verified identity.
// Must be called BEFORE threadEntries() clears loaded.Message.
func persistLoadedThread(ctx context.Context, topicID int64, thread *threadload.Thread, hydrate, retainRecipients, retainReceivedVia bool) {
	if thread == nil || len(thread.Entries) == 0 {
		return
	}
	s, ok := openLocalStoreForWrite(ctx)
	if !ok {
		return
	}
	defer func() { _ = s.Close() }()

	var accID int64
	if sdk != nil {
		if scopedID, scoped := sdk.AccountID(); scoped && scopedID > 0 {
			accID = scopedID
		}
	}
	var posting store.PostingRecord
	var hasPosting bool
	if p, found, err := s.PostingByTopicID(ctx, topicID); err == nil && found {
		posting = p
		hasPosting = true
		if accID == 0 {
			accID = p.AccountID
		}
	}
	_ = saveLoadedThread(ctx, s, topicID, accID, thread, hydrate, retainRecipients, retainReceivedVia, hasPosting, posting)
}

func saveLoadedThread(
	ctx context.Context,
	s *store.Store,
	topicID, accID int64,
	thread *threadload.Thread,
	hydrate, retainRecipients, retainReceivedVia bool,
	hasPosting bool,
	posting store.PostingRecord,
) error {
	records := make([]store.EntryRecord, 0, len(thread.Entries))
	contacts := make([]store.ContactRecord, 0, len(thread.Entries)*2)
	for i := range thread.Entries {
		le := &thread.Entries[i]
		rec := entryToStoreRecord(topicID, accID, le.Entry, le.Message, le.State)
		if !retainRecipients || !retainReceivedVia {
			rec.HasFullMeta = false
		}
		if hasPosting && rec.SenderContactID > 0 && rec.SenderContactID == posting.SenderContactID {
			if rec.SenderAvatarURL == "" {
				rec.SenderAvatarURL = posting.SenderAvatarURL
			}
			if rec.SenderAvatarColor == "" {
				rec.SenderAvatarColor = posting.SenderAvatarColor
			}
			if rec.SenderAvatarPath == "" {
				rec.SenderAvatarPath = posting.SenderAvatarPath
			}
		}
		records = append(records, rec)
		contacts = append(contacts, contactsFromEntryAndMessage(le.Entry, le.Message, accID)...)
	}

	indexComplete := !thread.IndexTruncated
	bodiesComplete := indexComplete && hydrate && thread.Omitted == 0
	recipientsComplete := bodiesComplete && retainRecipients
	fullMetaComplete := bodiesComplete && retainRecipients && retainReceivedVia

	return s.SaveTopicEntries(ctx, topicID, accID, contacts, records, indexComplete, bodiesComplete, recipientsComplete, fullMetaComplete)
}

func contactToStoreRecord(c generated.Contact, accountID int64) store.ContactRecord {
	accID := c.AccountId
	if accID == 0 {
		accID = accountID
	}
	return store.ContactRecord{
		ID:                    c.Id,
		AccountID:             accID,
		Name:                  c.Name,
		EmailAddress:          c.EmailAddress,
		AvatarURL:             c.AvatarUrl,
		AvatarBackgroundColor: c.AvatarBackgroundColor,
		Initials:              c.Initials,
		UpdatedAt:             formatRFC3339OrEmpty(c.UpdatedAt),
	}
}

func contactsFromPosting(p generated.Posting, accountID int64) []store.ContactRecord {
	accID := p.AccountId
	if accID == 0 {
		accID = accountID
	}
	var out []store.ContactRecord
	if p.Creator.Id > 0 {
		out = append(out, contactToStoreRecord(p.Creator, accID))
	}
	for _, c := range p.Contacts {
		if c.Id > 0 {
			out = append(out, contactToStoreRecord(c, accID))
		}
	}
	for _, c := range p.AddressedContacts {
		if c.Id > 0 {
			out = append(out, contactToStoreRecord(c, accID))
		}
	}
	return out
}

func contactsFromEntryAndMessage(entry generated.Entry, msg *generated.Message, accountID int64) []store.ContactRecord {
	var out []store.ContactRecord
	if entry.Creator.Id > 0 {
		out = append(out, contactToStoreRecord(entry.Creator, accountID))
	}
	if msg == nil {
		return out
	}
	if msg.Creator.Id > 0 {
		out = append(out, contactToStoreRecord(msg.Creator, accountID))
	}
	if msg.Sender.Id > 0 {
		out = append(out, contactToStoreRecord(msg.Sender, accountID))
	}
	for _, list := range [][]generated.Contact{msg.Addressed.Directly, msg.Addressed.Copied, msg.Addressed.Blindcopied} {
		for _, c := range list {
			if c.Id > 0 {
				out = append(out, contactToStoreRecord(c, accountID))
			}
		}
	}
	for _, rv := range msg.ReceivedVia {
		if rv.Contact != nil && rv.Contact.Id > 0 {
			out = append(out, contactToStoreRecord(*rv.Contact, accountID))
		}
	}
	return out
}

func postingToStoreRecord(p generated.Posting, boxID int64, boxKind string, accountID int64) store.PostingRecord {
	accID := p.AccountId
	if accID == 0 {
		accID = accountID
	}
	bID := p.BoxId
	if bID == 0 {
		bID = boxID
	}
	kind := p.Kind
	if kind == "" {
		kind = "topic"
	}
	activeAt := p.ActiveAt
	if activeAt.IsZero() {
		activeAt = p.CreatedAt
	}
	entryCount := int(p.VisibleEntryCount)
	if entryCount <= 0 {
		entryCount = 1
	}
	rawJSON, _ := json.Marshal(p)

	return store.PostingRecord{
		ID:                    p.Id,
		AccountID:             accID,
		BoxID:                 bID,
		BoxKind:               boxKind,
		TopicID:               resolvePostingTopicID(p),
		Kind:                  kind,
		Subject:               p.Name,
		Summary:               p.Summary,
		SenderName:            p.Creator.Name,
		SenderEmail:           p.Creator.EmailAddress,
		SenderContactID:       p.Creator.Id,
		SenderAvatarURL:       p.Creator.AvatarUrl,
		SenderAvatarColor:     p.Creator.AvatarBackgroundColor,
		AlternativeSenderName: p.AlternativeSenderName,
		AppBundleURL:          p.AppBundleUrl,
		PostingJSON:           string(rawJSON),
		Seen:                  p.Seen,
		BubbledUp:             p.BubbledUp,
		Muted:                 p.Muted,
		BoxGroupID:            p.BoxGroupId,
		ActiveAt:              formatRFC3339OrEmpty(activeAt),
		CreatedAt:             formatRFC3339OrEmpty(p.CreatedAt),
		UpdatedAt:             formatRFC3339OrEmpty(p.UpdatedAt),
		EntryCount:            entryCount,
		HasAttachments:        p.IncludesAttachments,
		BlockedTrackers:       p.BlockedTrackers,
		AppURL:                p.AppUrl,
	}
}

func clampInt32(v int) int32 {
	if v < 0 {
		return 0
	}
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(v) //nolint:gosec // G115: bounds-checked against [0, math.MaxInt32] above
}

func storeRecordToPosting(r store.PostingRecord) generated.Posting {
	if r.PostingJSON != "" {
		var p generated.Posting
		if err := json.Unmarshal([]byte(r.PostingJSON), &p); err == nil {
			p.Seen = r.Seen
			p.BubbledUp = r.BubbledUp
			p.Muted = r.Muted
			p.BoxGroupId = r.BoxGroupID
			if r.BoxID > 0 {
				p.BoxId = r.BoxID
			}
			if r.Subject != "" {
				p.Name = r.Subject
			}
			if r.SenderAvatarPath != "" && p.Creator.AvatarUrl == "" {
				p.Creator.AvatarUrl = r.SenderAvatarURL
			}
			return p
		}
	}
	appURL := r.AppURL
	if appURL == "" && r.TopicID > 0 && r.Kind != "bundle" {
		appURL = fmt.Sprintf("https://app.hey.com/topics/%d", r.TopicID)
	}
	return generated.Posting{
		Id:                    r.ID,
		AccountId:             r.AccountID,
		BoxId:                 r.BoxID,
		Kind:                  r.Kind,
		Name:                  r.Subject,
		Summary:               r.Summary,
		AlternativeSenderName: r.AlternativeSenderName,
		AppBundleUrl:          r.AppBundleURL,
		AppUrl:                appURL,
		Seen:                  r.Seen,
		BubbledUp:             r.BubbledUp,
		Muted:                 r.Muted,
		BoxGroupId:            r.BoxGroupID,
		VisibleEntryCount:     clampInt32(r.EntryCount),
		IncludesAttachments:   r.HasAttachments,
		BlockedTrackers:       r.BlockedTrackers,
		ActiveAt:              parseRFC3339Time(r.ActiveAt),
		CreatedAt:             parseRFC3339Time(r.CreatedAt),
		UpdatedAt:             parseRFC3339Time(r.UpdatedAt),
		Creator: generated.Contact{
			Id:                    r.SenderContactID,
			Name:                  r.SenderName,
			EmailAddress:          r.SenderEmail,
			AvatarUrl:             r.SenderAvatarURL,
			AvatarBackgroundColor: r.SenderAvatarColor,
		},
	}
}

func clearanceToStoreRecord(c generated.Clearance, accountID int64) store.ClearanceRecord {
	accID := c.Petitioner.AccountId
	if accID == 0 {
		accID = accountID
	}
	return store.ClearanceRecord{
		ID:                c.Id,
		AccountID:         accID,
		TopicID:           c.MostRecentEntry.TopicId,
		SenderName:        c.Petitioner.Name,
		SenderEmail:       c.Petitioner.EmailAddress,
		SenderContactID:   c.Petitioner.Id,
		SenderAvatarURL:   c.Petitioner.AvatarUrl,
		SenderAvatarColor: c.Petitioner.AvatarBackgroundColor,
		Subject:           c.MostRecentEntry.Subject,
		Summary:           c.MostRecentEntry.Summary,
		CreatedAt:         formatRFC3339OrEmpty(c.CreatedAt),
	}
}

func entryToStoreRecord(topicID, accountID int64, entry generated.Entry, msg *generated.Message, state threadload.State) store.EntryRecord {
	creator := entry.Creator
	createdAt := entry.CreatedAt
	updatedAt := entry.UpdatedAt
	summary := entry.Summary
	appURL := entry.AppUrl
	subject := entry.Subject

	var bodyHTML, bodyText string
	var toList, ccList, bccList string
	var senderJSON, recipientsJSON, receivedViaJSON string
	var screenedIn *bool
	hasBody := false
	hasFullMeta := false

	if msg != nil {
		if creator.Id == 0 {
			creator = msg.Creator
		}
		if createdAt.IsZero() {
			createdAt = msg.CreatedAt
		}
		if updatedAt.IsZero() {
			updatedAt = msg.UpdatedAt
		}
		if summary == "" {
			summary = msg.Subject
		}
		if subject == "" {
			subject = msg.Subject
		}
		if appURL == "" {
			appURL = msg.Url
		}
		bodyHTML = msg.Content
		if bodyHTML != "" {
			bodyText = htmlutil.ToText(bodyHTML)
		}
		if state == threadload.StateHydrated || state == threadload.StateBodyless {
			hasBody = true
			hasFullMeta = true
		}

		recipients := newThreadRecipients(msg.Addressed)
		if b, err := json.Marshal(recipients); err == nil {
			recipientsJSON = string(b)
		}
		toList = formatAddressList(recipients.To)
		ccList = formatAddressList(recipients.CC)
		bccList = formatAddressList(recipients.BCC)

		if len(msg.ReceivedVia) > 0 {
			rv := newThreadReceivedVia(msg.ReceivedVia)
			if b, err := json.Marshal(rv); err == nil {
				receivedViaJSON = string(b)
			}
		}
		if msg.Sender.EmailAddress != "" {
			sc := newThreadContact(msg.Sender)
			if b, err := json.Marshal(&sc); err == nil {
				senderJSON = string(b)
			}
		}
		if msg.TopicId != 0 {
			screened := msg.ScreenedIn
			screenedIn = &screened
		}
	}

	var creatorJSON string
	if b, err := json.Marshal(newThreadContact(creator)); err == nil {
		creatorJSON = string(b)
	}

	return store.EntryRecord{
		ID:                    entry.Id,
		TopicID:               topicID,
		AccountID:             accountID,
		Kind:                  entry.Kind,
		SenderName:            creator.Name,
		SenderEmail:           creator.EmailAddress,
		SenderContactID:       creator.Id,
		SenderAvatarURL:       creator.AvatarUrl,
		SenderAvatarColor:     creator.AvatarBackgroundColor,
		AlternativeSenderName: entry.AlternativeSenderName,
		ToList:                toList,
		CCList:                ccList,
		BCCList:               bccList,
		Subject:               subject,
		Summary:               summary,
		AppURL:                appURL,
		ScreenedIn:            screenedIn,
		BodyState:             string(state),
		CreatorJSON:           creatorJSON,
		SenderJSON:            senderJSON,
		RecipientsJSON:        recipientsJSON,
		ReceivedViaJSON:       receivedViaJSON,
		BodyHTML:              bodyHTML,
		BodyText:              bodyText,
		CreatedAt:             formatRFC3339OrEmpty(createdAt),
		UpdatedAt:             formatRFC3339OrEmpty(updatedAt),
		HasBody:               hasBody,
		HasFullMeta:           hasFullMeta,
	}
}

func entryFromStoreRecord(r store.EntryRecord, includeHTML, includeMeta bool) threadEntry {
	creator := threadContact{
		ID:           r.SenderContactID,
		Name:         r.SenderName,
		EmailAddress: r.SenderEmail,
	}
	if r.CreatorJSON != "" {
		var parsed threadContact
		if err := json.Unmarshal([]byte(r.CreatorJSON), &parsed); err == nil {
			creator = parsed
		}
	}

	var sender *threadContact
	if r.SenderJSON != "" {
		var parsed threadContact
		if err := json.Unmarshal([]byte(r.SenderJSON), &parsed); err == nil && parsed.EmailAddress != "" {
			sender = &parsed
		}
	}

	var recipients *threadRecipients
	if includeMeta && r.RecipientsJSON != "" {
		var parsed threadRecipients
		if err := json.Unmarshal([]byte(r.RecipientsJSON), &parsed); err == nil {
			if parsed.To == nil {
				parsed.To = []threadContact{}
			}
			if parsed.CC == nil {
				parsed.CC = []threadContact{}
			}
			if parsed.BCC == nil {
				parsed.BCC = []threadContact{}
			}
			recipients = &parsed
		}
	}

	var receivedVia []threadReceivedVia
	if includeMeta && r.ReceivedViaJSON != "" {
		var parsed []threadReceivedVia
		if err := json.Unmarshal([]byte(r.ReceivedViaJSON), &parsed); err == nil {
			receivedVia = parsed
		}
	}

	var topicID int64
	var screenedIn *bool
	if r.ScreenedIn != nil {
		topicID = r.TopicID
		screened := *r.ScreenedIn
		screenedIn = &screened
	}

	var body htmlutil.Markdown
	bodyHTML := ""
	if includeHTML {
		bodyHTML = r.BodyHTML
	} else if r.BodyHTML != "" {
		body = htmlutil.ToMarkdown(r.BodyHTML)
	}

	bodyState := r.BodyState
	if bodyState == "" {
		if r.HasBody {
			if r.BodyHTML == "" {
				bodyState = string(threadload.StateBodyless)
			} else {
				bodyState = string(threadload.StateHydrated)
			}
		} else {
			bodyState = string(threadload.StateNotRequested)
		}
	}

	return threadEntry{
		ID:                    r.ID,
		TopicID:               topicID,
		ScreenedIn:            screenedIn,
		CreatedAt:             formatStoreTimestamp(r.CreatedAt),
		UpdatedAt:             formatStoreTimestamp(r.UpdatedAt),
		Creator:               creator,
		Sender:                sender,
		AlternativeSenderName: r.AlternativeSenderName,
		Summary:               r.Summary,
		Kind:                  r.Kind,
		AppURL:                r.AppURL,
		Recipients:            recipients,
		ReceivedVia:           receivedVia,
		Body:                  body,
		BodyState:             bodyState,
		BodyHTML:              bodyHTML,
	}
}

func formatAddressList(contacts []threadContact) string {
	parts := make([]string, 0, len(contacts))
	for _, c := range contacts {
		switch {
		case c.Name != "" && c.EmailAddress != "":
			parts = append(parts, c.Name+" <"+c.EmailAddress+">")
		case c.EmailAddress != "":
			parts = append(parts, c.EmailAddress)
		case c.Name != "":
			parts = append(parts, c.Name)
		}
	}
	return strings.Join(parts, ", ")
}

func formatRFC3339OrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

func parseRFC3339Time(raw string) time.Time {
	if raw == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t
	}
	return time.Time{}
}

func formatStoreTimestamp(raw string) string {
	if raw == "" {
		return ""
	}
	if t := parseRFC3339Time(raw); !t.IsZero() {
		return formatTimestamp(t)
	}
	return raw
}

func isLocalCursor(page string) bool {
	if page == "" {
		return false
	}
	return strings.HasPrefix(boxPageArgument(page), localPageCursorPrefx)
}

func parseLocalBoxOffset(page string) (int, bool) {
	if page == "" {
		return 0, true
	}
	cursor := boxPageArgument(page)
	if !strings.HasPrefix(cursor, localPageCursorPrefx) {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(cursor, localPageCursorPrefx))
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func localNextHistoryURL(offset int) string {
	return fmt.Sprintf("https://app.hey.com/local?page=%s%d", localPageCursorPrefx, offset)
}

func resolveLocalBox(ctx context.Context, s *store.Store, accountID int64, nameOrID string) (store.BoxRecord, bool, error) {
	if id, err := strconv.ParseInt(nameOrID, 10, 64); err == nil {
		b, found, bErr := s.BoxByID(ctx, id)
		if bErr != nil || !found {
			return store.BoxRecord{}, false, bErr
		}
		if accountID > 0 && b.AccountID != accountID {
			return store.BoxRecord{}, false, nil
		}
		return b, true, nil
	}

	kind := boxKindFor(nameOrID)
	if b, found, err := s.BoxByKind(ctx, accountID, kind); err == nil && found {
		return b, true, nil
	}
	boxes, err := s.Boxes(ctx, accountID)
	if err != nil {
		return store.BoxRecord{}, false, err
	}
	for _, b := range boxes {
		if boxKindFor(b.Kind) == kind || boxKindFor(b.Name) == kind {
			return b, true, nil
		}
	}
	return store.BoxRecord{}, false, nil
}

// writeThroughStore runs fn against the local store if it exists and matches
// the verified active identity. Failures are best-effort so server mutations succeed.
func writeThroughStore(ctx context.Context, fn func(*store.Store)) {
	s, ok := openLocalStoreForWrite(ctx)
	if !ok {
		return
	}
	defer func() { _ = s.Close() }()
	fn(s)
}

func invalidateTopicWriteThrough(ctx context.Context, topicIDs ...int64) {
	var valid []int64
	seen := make(map[int64]bool, len(topicIDs))
	for _, tid := range topicIDs {
		if tid > 0 && !seen[tid] {
			seen[tid] = true
			valid = append(valid, tid)
		}
	}
	if len(valid) == 0 {
		return
	}
	writeThroughStore(ctx, func(s *store.Store) {
		for _, tid := range valid {
			_ = s.InvalidateTopic(ctx, tid, "")
		}
	})
}
