package cmd

import (
	"context"
	"errors"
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
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/htmlutil"
	"github.com/basecamp/hey-cli/internal/mail"
	"github.com/basecamp/hey-cli/internal/store"
	"github.com/basecamp/hey-cli/internal/threadload"
)

const (
	syncHydrateWorkers   = 4
	writeThroughLockWait = 200 * time.Millisecond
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

var boxPriorityOrder = map[string]int{
	hey.BoxKindImbox: 0, hey.BoxKindLater: 1, hey.BoxKindSetAside: 2,
	hey.BoxKindBubbleUp: 3, hey.BoxKindFeed: 4, hey.BoxKindTrail: 5,
}

func openLocalStoreForWrite(ctx context.Context) (*store.Store, bool) {
	if appEndpoint() || cfg == nil || !store.Exists(config.DBPath()) {
		return nil, false
	}
	s, err := store.Open(ctx, store.Options{})
	if err != nil {
		return nil, false
	}
	dbBase, bErr := s.GetMeta(ctx, "base_url")
	dbUser, uErr := s.GetMeta(ctx, "user_id")
	if bErr != nil || uErr != nil || dbUser == "" || normalizedBaseURL(dbBase) != normalizedBaseURL(cfg.BaseURL) {
		_ = s.Close()
		return nil, false
	}
	return s, true
}

func normalizedBaseURL(raw string) string {
	raw = strings.TrimSpace(raw)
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

func trySyncLock(dbPath string) (*flock.Flock, bool) {
	if dbPath == "" {
		return nil, true
	}
	fl, err := openSyncLock(dbPath)
	if err != nil {
		return nil, false
	}
	locked, err := fl.TryLock()
	return fl, err == nil && locked
}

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

func withSyncLock(ctx context.Context, dbPath string, fn func() error) error {
	fl, err := lockSyncContext(ctx, dbPath)
	if err != nil {
		return err
	}
	if fl != nil {
		defer func() { _ = fl.Unlock() }()
	}
	return fn()
}

// writeThroughStore runs fn against the local store under sync.lock with a
// brief wait, skipping on contention so CLI mutations never block.
func writeThroughStore(ctx context.Context, fn func(*store.Store)) {
	s, ok := openLocalStoreForWrite(ctx)
	if !ok {
		return
	}
	defer func() { _ = s.Close() }()

	lockCtx, cancel := context.WithTimeout(ctx, writeThroughLockWait)
	defer cancel()
	_ = withSyncLock(lockCtx, s.Path(), func() error {
		fn(s)
		return nil
	})
}

func invalidateTopicWriteThrough(ctx context.Context, topicIDs ...int64) {
	seen := make(map[int64]bool, len(topicIDs))
	var valid []int64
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

func sortedBoxesForSync(boxes []generated.Box) []generated.Box {
	sorted := append([]generated.Box(nil), boxes...)
	prio := func(kind string) int {
		if p, ok := boxPriorityOrder[kind]; ok {
			return p
		}
		return 6
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		if pi, pj := prio(sorted[i].Kind), prio(sorted[j].Kind); pi != pj {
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
// endpoints; NEVER calls MarkSeen) and persists its entries to s.
func hydrateTopicToStore(ctx context.Context, s *store.Store, client *hey.Client, topicID, fallbackAccountID int64) (int, error) {
	if topicID <= 0 {
		return 0, nil
	}
	accID := fallbackAccountID
	posting, hasPosting, _ := s.PostingByTopicID(ctx, topicID)
	if hasPosting && posting.AccountID > 0 {
		accID = posting.AccountID
	}
	msgClient := client
	if _, scoped := client.AccountID(); !scoped && accID > 0 && rootSDK != nil {
		if c, err := rootSDK.ForAccount(ctx, accID); err == nil {
			msgClient = c
		}
	}

	thread, err := threadload.Load(ctx, threadload.NewSDKSource(msgClient), threadload.Request{
		TopicID: topicID, Hydrate: true, RetainRecipients: true, Limits: syncThreadLimits,
	})
	if err != nil || len(thread.Entries) == 0 {
		return 0, err
	}

	records := make([]store.EntryRecord, 0, len(thread.Entries))
	for i := range thread.Entries {
		le := &thread.Entries[i]
		rec := entryToStoreRecord(topicID, accID, le.Entry, le.Message, le.State)
		if hasPosting && le.Entry.Creator.Id > 0 && le.Entry.Creator.Id == posting.SenderContactID {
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
	}
	if err := s.SaveTopicEntries(ctx, topicID, records, thread.Complete()); err != nil {
		return 0, err
	}
	return len(records), nil
}

func postingToStoreRecord(p generated.Posting, boxID int64, boxKind string, accountID int64) store.PostingRecord {
	accID, bID, kind := p.AccountId, p.BoxId, p.Kind
	if accID == 0 {
		accID = accountID
	}
	if bID == 0 {
		bID = boxID
	}
	if kind == "" {
		kind = "topic"
	}
	activeAt := p.ActiveAt
	if activeAt.IsZero() {
		activeAt = p.CreatedAt
	}
	return store.PostingRecord{
		ID: p.Id, AccountID: accID, BoxID: bID, BoxKind: boxKind, TopicID: resolvePostingTopicID(p),
		Kind: kind, Subject: p.Name, Summary: p.Summary,
		SenderName: p.Creator.Name, SenderEmail: p.Creator.EmailAddress, SenderContactID: p.Creator.Id,
		SenderAvatarURL: p.Creator.AvatarUrl, SenderAvatarColor: p.Creator.AvatarBackgroundColor,
		Seen: p.Seen, BubbledUp: p.BubbledUp,
		ActiveAt: formatRFC3339OrEmpty(activeAt), CreatedAt: formatRFC3339OrEmpty(p.CreatedAt),
		EntryCount: max(int(p.VisibleEntryCount), 1), HasAttachments: p.IncludesAttachments,
		BlockedTrackers: p.BlockedTrackers, AppURL: p.AppUrl,
	}
}

func clearanceToStoreRecord(c generated.Clearance, accountID int64) store.ClearanceRecord {
	accID := c.Petitioner.AccountId
	if accID == 0 {
		accID = accountID
	}
	return store.ClearanceRecord{
		ID: c.Id, AccountID: accID, TopicID: c.MostRecentEntry.TopicId,
		SenderName: c.Petitioner.Name, SenderEmail: c.Petitioner.EmailAddress,
		SenderAvatarURL: c.Petitioner.AvatarUrl, SenderAvatarColor: c.Petitioner.AvatarBackgroundColor,
		Subject: c.MostRecentEntry.Subject, Summary: c.MostRecentEntry.Summary,
		CreatedAt: formatRFC3339OrEmpty(c.CreatedAt),
	}
}

func entryToStoreRecord(topicID, accountID int64, entry generated.Entry, msg *generated.Message, state threadload.State) store.EntryRecord {
	creator, createdAt, subject := entry.Creator, entry.CreatedAt, entry.Subject
	var bodyHTML, bodyText, toList, ccList string
	hasBody := false
	if msg != nil {
		if creator.Id == 0 {
			creator = msg.Creator
		}
		if createdAt.IsZero() {
			createdAt = msg.CreatedAt
		}
		if subject == "" {
			subject = msg.Subject
		}
		bodyHTML = msg.Content
		if bodyHTML != "" {
			bodyText = htmlutil.ToText(bodyHTML)
		}
		hasBody = state == threadload.StateHydrated || state == threadload.StateBodyless
		toList, ccList = formatContactList(msg.Addressed.Directly), formatContactList(msg.Addressed.Copied)
	}
	return store.EntryRecord{
		ID: entry.Id, TopicID: topicID, AccountID: accountID, Kind: entry.Kind,
		SenderName: creator.Name, SenderEmail: creator.EmailAddress,
		SenderAvatarURL: creator.AvatarUrl, SenderAvatarColor: creator.AvatarBackgroundColor,
		ToList: toList, CCList: ccList, Subject: subject,
		BodyHTML: bodyHTML, BodyText: bodyText, CreatedAt: formatRFC3339OrEmpty(createdAt), HasBody: hasBody,
	}
}

func formatContactList(contacts []generated.Contact) string {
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
