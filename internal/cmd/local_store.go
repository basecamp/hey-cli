package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"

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
	localBoxPageSize     = 50
	syncHydrateWorkers   = 4
	localPageCursorPrefx = "local:"
)

// canUseLocalStore reports whether the current invocation may read from the local
// SQLite store, returning an opened read-only Store and the effective account ID
// (0 means all accounts). Callers are responsible for closing the returned Store.
func canUseLocalStore(cmd *cobra.Command) (*store.Store, int64, bool) {
	if liveFlag || appEndpoint() || cfg == nil {
		return nil, 0, false
	}
	dbPath := config.DBPath()
	if !store.Exists(dbPath) {
		return nil, 0, false
	}
	ctx := context.Background()
	if cmd != nil && cmd.Context() != nil {
		ctx = cmd.Context()
	}
	s, err := store.Open(ctx, store.Options{
		DBPath:      dbPath,
		ReadOnly:    true,
		SkipMigrate: true,
	})
	if err != nil {
		return nil, 0, false
	}

	meta, err := s.AllMeta(ctx)
	if err != nil || !storeMatchesConfig(meta) {
		_ = s.Close()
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
// exists and matches the current server origin and profile. It never triggers
// legacy migration or creates a brand-new mail.db during routine reads/writes.
func openLocalStoreForWrite(ctx context.Context) (*store.Store, bool) {
	if appEndpoint() || cfg == nil {
		return nil, false
	}
	dbPath := config.DBPath()
	if !store.Exists(dbPath) {
		return nil, false
	}
	s, err := store.Open(ctx, store.Options{
		DBPath:      dbPath,
		SkipMigrate: true,
	})
	if err != nil {
		return nil, false
	}
	meta, err := s.AllMeta(ctx)
	if err != nil || !storeMatchesConfig(meta) {
		_ = s.Close()
		return nil, false
	}
	return s, true
}

func storeMatchesConfig(meta map[string]string) bool {
	if cfg == nil {
		return false
	}
	cfgBase := normalizedBaseURL(cfg.BaseURL)
	dbBase := normalizedBaseURL(meta["base_url"])
	if dbBase == "" {
		if meta["migrated_from_hey_qt"] != "" {
			dbBase = normalizedBaseURL(config.Defaults().BaseURL)
		} else if os.Getenv("HEY_DB_PATH") == "" && os.Getenv("XDG_DATA_HOME") == "" {
			defaultBase := normalizedBaseURL(config.Defaults().BaseURL)
			if cfgBase != defaultBase {
				return false
			}
		}
	}
	if dbBase != "" && cfgBase != dbBase {
		return false
	}
	return meta["profile"] == cfg.ActiveProfile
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

// trySyncLock acquires a non-blocking flock on <dbDir>/sync.lock so concurrent
// hey sync and hey watch --sync backfill loops don't duplicate history pagination.
func trySyncLock(dbPath string) (*flock.Flock, bool) {
	if dbPath == "" {
		return nil, true
	}
	dir := filepath.Dir(dbPath)
	lockPath := filepath.Join(dir, "sync.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	_ = f.Close()
	_ = os.Chmod(lockPath, 0o600)

	fl := flock.New(lockPath)
	locked, err := fl.TryLock()
	if err != nil || !locked {
		return nil, false
	}
	return fl, true
}

func syncIdentityToStore(ctx context.Context, s *store.Store, identity *generated.Identity) error {
	meta := map[string]string{
		"base_url": normalizedBaseURL(cfg.BaseURL),
		"profile":  cfg.ActiveProfile,
	}
	if identity != nil {
		if identity.Id > 0 {
			meta["user_id"] = strconv.FormatInt(identity.Id, 10)
		}
		name := identity.PrimaryContact.Name
		if name == "" {
			name = identity.Name
		}
		avatarURL := identity.PrimaryContact.AvatarUrl
		if avatarURL == "" {
			avatarURL = identity.AvatarUrl
		}
		meta["user_name"] = name
		meta["user_email"] = identity.PrimaryContact.EmailAddress
		meta["user_avatar_url"] = avatarURL
		meta["user_avatar_color"] = identity.PrimaryContact.AvatarBackgroundColor
		meta["user_initials"] = identity.PrimaryContact.Initials

		if identity.PrimaryContact.Id > 0 {
			if err := s.UpsertContacts(ctx, []store.ContactRecord{
				contactToStoreRecord(identity.PrimaryContact, identity.PrimaryContact.AccountId),
			}); err != nil {
				return err
			}
		}
	}
	return s.SetMetaMap(ctx, meta)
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

func syncClientForAccount(ctx context.Context, accountID int64) (*hey.Client, error) {
	if accountID <= 0 {
		return rootSDK, nil
	}
	client, err := rootSDK.ForAccount(ctx, accountID)
	if err != nil {
		return nil, apierr.FromSDK(err)
	}
	return client, nil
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

func upsertBoxPageToStore(ctx context.Context, s *store.Store, accountID int64, box generated.Box, resp *generated.BoxShowResponse) error {
	if resp == nil {
		return nil
	}
	records := make([]store.PostingRecord, 0, len(resp.Postings))
	contacts := make([]store.ContactRecord, 0, len(resp.Postings)*2)
	for _, p := range resp.Postings {
		records = append(records, postingToStoreRecord(p, box.Id, box.Kind, accountID))
		contacts = append(contacts, contactsFromPosting(p, accountID)...)
	}
	if len(contacts) > 0 {
		if err := s.UpsertContacts(ctx, contacts); err != nil {
			return err
		}
	}
	return s.UpsertPostings(ctx, records)
}

func syncClearancesForAccount(ctx context.Context, s *store.Store, client *hey.Client, accountID int64) (int, error) {
	var clearances []store.ClearanceRecord
	var contacts []store.ContactRecord
	seenCursors := map[string]bool{"": true}
	cursor := ""

	for range maxScreenerPages {
		page, err := client.Clearances().PendingPage(ctx, cursor)
		if err != nil {
			return 0, apierr.FromSDK(err)
		}
		if page == nil {
			break
		}
		for _, c := range page.Clearances {
			clearances = append(clearances, clearanceToStoreRecord(c, accountID))
			if c.Petitioner.Id > 0 {
				contacts = append(contacts, contactToStoreRecord(c.Petitioner, accountID))
			}
		}
		if page.NextPage == "" || seenCursors[page.NextPage] {
			break
		}
		seenCursors[page.NextPage] = true
		cursor = page.NextPage
	}
	if len(contacts) > 0 {
		if err := s.UpsertContacts(ctx, contacts); err != nil {
			return 0, err
		}
	}
	if err := s.ReplaceClearances(ctx, accountID, clearances); err != nil {
		return 0, err
	}
	return len(clearances), nil
}

// hydrateTopicToStore fetches a topic's entries and each entry's message via read-only
// endpoints (Topics().Get / GetEntriesPage + Messages().Get) and persists them to s.
// It NEVER calls MarkSeen.
func hydrateTopicToStore(ctx context.Context, s *store.Store, client *hey.Client, topicID, fallbackAccountID int64) (int, error) {
	if topicID <= 0 {
		return 0, nil
	}
	accID := fallbackAccountID
	var postingEntryCount int
	var posting store.PostingRecord
	var hasPosting bool
	if p, ok, err := s.PostingByTopicID(ctx, topicID); err == nil && ok {
		posting = p
		hasPosting = true
		if p.AccountID > 0 {
			accID = p.AccountID
		}
		postingEntryCount = p.EntryCount
	}

	var entries []generated.Entry
	topic, err := client.Topics().Get(ctx, topicID)
	if err != nil {
		var hErr *hey.Error
		if errors.As(err, &hErr) && hErr.Code == hey.CodeNotFound {
			entries, err = fetchAllTopicEntriesViaIndex(ctx, client, topicID)
			if err != nil {
				return 0, err
			}
		} else {
			return 0, apierr.FromSDK(err)
		}
	} else if topic != nil {
		if topic.AccountId > 0 {
			accID = topic.AccountId
		}
		entries = topic.Entries
		if (postingEntryCount > len(entries) || len(entries) >= 20) && len(entries) > 0 {
			if full, pageErr := fetchAllTopicEntriesViaIndex(ctx, client, topicID); pageErr == nil && len(full) > len(entries) {
				entries = full
			}
		}
	}

	if len(entries) == 0 {
		return 0, nil
	}

	// If accountID was unknown and topic gave us one, scope message fetches to it if needed.
	msgClient := client
	if _, scoped := client.AccountID(); !scoped && accID > 0 {
		if c, err := rootSDK.ForAccount(ctx, accID); err == nil {
			msgClient = c
		}
	}

	msgs := make([]*generated.Message, len(entries))
	msgErrs := make([]error, len(entries))
	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(syncHydrateWorkers)
	for i := range entries {
		idx := i
		entryID := entries[idx].Id
		g.Go(func() error {
			msg, mErr := msgClient.Messages().Get(gCtx, entryID)
			if mErr != nil {
				if isSystemicSyncError(mErr) {
					return apierr.FromSDK(mErr)
				}
				msgErrs[idx] = mErr
				return nil
			}
			msgs[idx] = msg
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return 0, err
	}

	records := make([]store.EntryRecord, 0, len(entries))
	contacts := make([]store.ContactRecord, 0, len(entries)*2)
	for i, entry := range entries {
		msg := msgs[i]
		state := threadload.StateFailed
		if msg != nil {
			if msg.Content == "" {
				state = threadload.StateBodyless
			} else {
				state = threadload.StateHydrated
			}
		} else if msgErrs[i] == nil {
			state = threadload.StateBodyless
		}
		rec := entryToStoreRecord(topicID, accID, entry, msg, state)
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
		contacts = append(contacts, contactsFromEntryAndMessage(entry, msg, accID)...)
	}

	if len(contacts) > 0 {
		if err := s.UpsertContacts(ctx, contacts); err != nil {
			return 0, err
		}
	}
	if err := s.UpsertEntries(ctx, records); err != nil {
		return 0, err
	}
	return len(records), nil
}

func fetchAllTopicEntriesViaIndex(ctx context.Context, client *hey.Client, topicID int64) ([]generated.Entry, error) {
	var all []generated.Entry
	seen := map[string]bool{"": true}
	cursor := ""
	for range threadLimits.MaxPages {
		page, err := client.Topics().GetEntriesPage(ctx, topicID, cursor)
		if err != nil {
			return nil, apierr.FromSDK(err)
		}
		if page == nil {
			break
		}
		all = append(all, page.Entries...)
		if page.NextPage == "" || len(page.Entries) == 0 || seen[page.NextPage] {
			break
		}
		seen[page.NextPage] = true
		cursor = page.NextPage
	}
	return all, nil
}

func isSystemicSyncError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *apierr.Error
	if errors.As(err, &apiErr) {
		return apiErr.Code == apierr.CodeRateLimit || apiErr.Code == apierr.CodeAuth ||
			apiErr.Code == apierr.CodeForbidden || apiErr.Code == apierr.CodeNetwork ||
			apiErr.HTTPStatus >= 500
	}
	he := hey.AsError(err)
	return he.Code == hey.CodeRateLimit || he.Code == hey.CodeAuth ||
		he.Code == hey.CodeForbidden || he.Code == hey.CodeNetwork ||
		he.HTTPStatus >= 500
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
		VisibleEntryCount:     int32(r.EntryCount),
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

// persistLoadedThread best-effort persists entries loaded via threadload.Load
// into the local store when it exists and matches the current server/profile.
// Must be called BEFORE threadEntries() clears loaded.Message.
func persistLoadedThread(ctx context.Context, topicID int64, thread *threadload.Thread, retainRecipients, retainReceivedVia bool) {
	if thread == nil || len(thread.Entries) == 0 {
		return
	}
	s, ok := openLocalStoreForWrite(ctx)
	if !ok {
		return
	}
	defer func() { _ = s.Close() }()

	var accID int64
	if p, found, err := s.PostingByTopicID(ctx, topicID); err == nil && found {
		accID = p.AccountID
	}

	records := make([]store.EntryRecord, 0, len(thread.Entries))
	contacts := make([]store.ContactRecord, 0, len(thread.Entries)*2)
	for i := range thread.Entries {
		le := &thread.Entries[i]
		rec := entryToStoreRecord(topicID, accID, le.Entry, le.Message, le.State)
		if !retainRecipients || !retainReceivedVia {
			rec.HasFullMeta = false
		}
		records = append(records, rec)
		contacts = append(contacts, contactsFromEntryAndMessage(le.Entry, le.Message, accID)...)
	}
	if len(contacts) > 0 {
		_ = s.UpsertContacts(ctx, contacts)
	}
	_ = s.UpsertEntries(ctx, records)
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

// writeThroughStore runs fn against the local store if it exists and matches the
// current server/profile. Failures are best-effort so server mutations still succeed.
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
