package heybrain

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/store"
)

const maxSentEmptyPageHops = 5

// SentSyncResult summarizes a Sent Mail (/topics/sent.json) sync or LoadMore step.
type SentSyncResult struct {
	Synced     int
	HasMore    bool
	NextCursor string
}

// SentTopicToStoreRecord maps a HEY Sent topic (/topics/sent.json) to a synthetic
// store.PostingRecord with box_kind="sentbox" and a deterministic negative ID that
// cannot collide with real HEY posting IDs or negative outbox temporary IDs.
func SentTopicToStoreRecord(topic generated.Topic, fallbackAccountID int64) store.PostingRecord {
	recipients := sentTopicRecipients(topic)
	var primary generated.Contact
	if len(recipients) > 0 {
		primary = recipients[0]
	} else {
		primary = topic.Creator
	}

	names := make([]string, 0, len(recipients))
	seen := make(map[string]bool, len(recipients))
	for _, c := range recipients {
		label := nonEmpty(strings.TrimSpace(c.Name), strings.TrimSpace(c.EmailAddress))
		if label == "" {
			continue
		}
		key := strings.ToLower(nonEmpty(strings.TrimSpace(c.EmailAddress), label))
		if seen[key] {
			continue
		}
		seen[key] = true
		names = append(names, label)
	}
	senderName := strings.Join(names, ", ")
	if senderName == "" {
		senderName = nonEmpty(strings.TrimSpace(primary.Name), strings.TrimSpace(primary.EmailAddress))
	}

	accID := topic.AccountId
	if accID == 0 {
		accID = topic.Creator.AccountId
	}
	if accID == 0 {
		accID = fallbackAccountID
	}

	ts := topic.ActiveAt
	if ts.IsZero() {
		ts = topic.LatestEntry.ActiveAt
	}
	if ts.IsZero() {
		ts = topic.UpdatedAt
	}
	if ts.IsZero() {
		ts = topic.CreatedAt
	}
	activeAt := formatRFC3339OrEmpty(ts.UTC())

	subject := nonEmpty(topic.Name, topic.LatestEntry.Subject)
	return store.PostingRecord{
		ID:                store.SentPostingID(topic.Id),
		AccountID:         accID,
		BoxID:             store.SentBoxID,
		BoxKind:           store.BoxKindSent,
		TopicID:           topic.Id,
		Kind:              "topic",
		Subject:           subject,
		Summary:           topic.LatestEntry.Summary,
		SenderName:        senderName,
		SenderEmail:       primary.EmailAddress,
		SenderContactID:   primary.Id,
		SenderAvatarURL:   primary.AvatarUrl,
		SenderAvatarColor: primary.AvatarBackgroundColor,
		Seen:              true,
		Bundled:           false,
		BubbledUp:         false,
		ActiveAt:          activeAt,
		CreatedAt:         activeAt,
		EntryCount:        max(len(topic.Entries), 1),
		AppURL:            topic.AppUrl,
	}
}

func sentTopicRecipients(topic generated.Topic) []generated.Contact {
	recipients := make([]generated.Contact, 0, len(topic.Contacts))
	for _, c := range topic.Contacts {
		if !strings.EqualFold(strings.TrimSpace(c.ContactableType), "User") {
			recipients = append(recipients, c)
		}
	}
	if len(recipients) > 0 {
		return recipients
	}
	for _, c := range topic.LatestEntry.Addressed.Directly {
		if !strings.EqualFold(strings.TrimSpace(c.ContactableType), "User") {
			recipients = append(recipients, c)
		}
	}
	for _, c := range topic.LatestEntry.Addressed.Copied {
		if !strings.EqualFold(strings.TrimSpace(c.ContactableType), "User") {
			recipients = append(recipients, c)
		}
	}
	if len(recipients) > 0 {
		return recipients
	}
	if len(topic.Contacts) > 0 {
		return topic.Contacts[:1]
	}
	if topic.Creator.Id > 0 || topic.Creator.Name != "" || topic.Creator.EmailAddress != "" {
		return []generated.Contact{topic.Creator}
	}
	return nil
}

func sentTopicContacts(topics []generated.Topic, fallbackAccountID int64) []store.ContactRecord {
	contactsMap := make(map[int64]store.ContactRecord)
	for _, topic := range topics {
		accID := topic.AccountId
		if accID == 0 {
			accID = fallbackAccountID
		}
		for _, c := range sentTopicRecipients(topic) {
			if c.Id <= 0 || strings.TrimSpace(c.EmailAddress) == "" {
				continue
			}
			if _, exists := contactsMap[c.Id]; exists {
				continue
			}
			cAcc := c.AccountId
			if cAcc == 0 {
				cAcc = accID
			}
			contactsMap[c.Id] = store.ContactRecord{
				ID:                    c.Id,
				AccountID:             cAcc,
				Name:                  c.Name,
				EmailAddress:          c.EmailAddress,
				AvatarURL:             c.AvatarUrl,
				AvatarBackgroundColor: c.AvatarBackgroundColor,
				Initials:              c.Initials,
			}
		}
	}
	if len(contactsMap) == 0 {
		return nil
	}
	out := make([]store.ContactRecord, 0, len(contactsMap))
	for _, c := range contactsMap {
		out = append(out, c)
	}
	return out
}

func (s *Syncer) sentClient() *hey.Client {
	if root := s.rootClient(); root != nil {
		return root
	}
	return s.scopedClient()
}

func (s *Syncer) defaultSentAccountID(ctx context.Context) int64 {
	if s.Store == nil {
		return 0
	}
	boxes, err := s.Store.Boxes(ctx, 0)
	if err != nil {
		return 0
	}
	var found int64
	for _, b := range boxes {
		if b.ID <= 0 || b.AccountID <= 0 {
			continue
		}
		if found == 0 {
			found = b.AccountID
		} else if found != b.AccountID {
			return 0
		}
	}
	return found
}

// SyncSent fetches the head page of /topics/sent.json and commits it to mail.db
// under box_kind="sentbox". When full is true, it advances sync_gen so a full walk
// can reconcile stale sentbox entries.
func (s *Syncer) SyncSent(ctx context.Context, full bool) (SentSyncResult, error) {
	return s.syncSent(ctx, false, full)
}

// LoadMoreSent fetches the next history page of /topics/sent.json using the
// persisted sentbox cursor (or starts from page 1 if Sent has not been synced yet).
func (s *Syncer) LoadMoreSent(ctx context.Context) (SentSyncResult, error) {
	return s.syncSent(ctx, true, false)
}

// SyncSentBestEffort refreshes the head page of /topics/sent.json during background
// syncs without failing callers when no SDK client is configured or the server does
// not implement /topics/sent.json.
func (s *Syncer) SyncSentBestEffort(ctx context.Context, full bool) {
	if s == nil || s.Store == nil || s.sentClient() == nil || ctx.Err() != nil {
		return
	}
	_, _ = s.SyncSent(ctx, full)
}

func (s *Syncer) syncSent(ctx context.Context, loadMore, full bool) (SentSyncResult, error) {
	if s == nil || s.Store == nil {
		return SentSyncResult{}, errors.New("local store is not initialized")
	}
	client := s.sentClient()
	if client == nil {
		return SentSyncResult{}, errors.New("SDK client is not initialized")
	}

	boxMu := s.boxLock(store.SentBoxID)
	boxMu.Lock()

	dbBox, found, err := s.Store.BoxByID(ctx, store.SentBoxID)
	if err != nil {
		boxMu.Unlock()
		return SentSyncResult{}, err
	}

	cursor := ""
	if loadMore {
		if found && dbBox.FullySynced {
			boxMu.Unlock()
			return SentSyncResult{Synced: 0, HasMore: false}, nil
		}
		if found {
			cursor = dbBox.NextHistoryURL
		}
	}

	topics, nextPage, fetchErr := fetchNonEmptySentPage(ctx, client, cursor, maxSentEmptyPageHops)
	if fetchErr != nil {
		boxMu.Unlock()
		return SentSyncResult{}, apierr.FromSDK(fetchErr)
	}

	fallbackAccID := s.defaultSentAccountID(ctx)
	records := make([]store.PostingRecord, 0, len(topics))
	for _, topic := range topics {
		if topic.Id <= 0 {
			continue
		}
		records = append(records, SentTopicToStoreRecord(topic, fallbackAccID))
	}
	contacts := sentTopicContacts(topics, fallbackAccID)

	var nextHistoryURL string
	var fullySynced, reconcile bool
	syncGen := dbBox.SyncGen

	commitErr := WithSyncLock(ctx, s.Store.Path(), func() error {
		if full && !loadMore {
			if found {
				newGen, resetErr := s.Store.ResetBoxSync(ctx, store.SentBoxID)
				if resetErr != nil {
					return resetErr
				}
				syncGen = newGen
			} else if syncGen == 0 {
				syncGen = 1
			}
		}

		if loadMore {
			finished := nextPage == "" || nextPage == cursor
			if !finished {
				nextHistoryURL = nextPage
			}
			fullySynced = finished
			reconcile = finished && syncGen > 0
		} else if full || !found || !dbBox.FullySynced {
			if !full && found && dbBox.NextHistoryURL != "" {
				nextHistoryURL = dbBox.NextHistoryURL
			} else {
				nextHistoryURL = nextPage
			}
			if nextHistoryURL == "" {
				fullySynced = true
				reconcile = syncGen > 0
			}
		} else {
			fullySynced = true
		}

		if len(contacts) > 0 {
			_ = s.Store.UpsertContacts(ctx, contacts)
		}
		s.notifyTopicsMutated(records)
		return s.Store.CommitSentPage(ctx, store.SentPageCommit{
			Postings:       records,
			NextHistoryURL: nextHistoryURL,
			FullySynced:    fullySynced,
			SyncGen:        syncGen,
			Reconcile:      reconcile,
			SyncedAt:       time.Now().UTC().Format(time.RFC3339),
		})
	})
	boxMu.Unlock()
	if commitErr != nil {
		return SentSyncResult{}, commitErr
	}

	s.notifyCommitted(ChangeEvent{Kind: "sync", BoxKind: store.BoxKindSent})
	return SentSyncResult{
		Synced:     len(records),
		HasMore:    !fullySynced && nextHistoryURL != "",
		NextCursor: nextHistoryURL,
	}, nil
}

// fetchNonEmptySentPage reads a page of /topics/sent.json and follows empty
// pages up to maxEmptyHops because HEY filters inactive Sent topics after paging.
func fetchNonEmptySentPage(ctx context.Context, client *hey.Client, startCursor string, maxEmptyHops int) ([]generated.Topic, string, error) {
	if maxEmptyHops < 1 {
		maxEmptyHops = 1
	}
	cursor := startCursor
	seen := map[string]bool{}
	if cursor != "" {
		seen[cursor] = true
	}
	for hop := 0; hop < maxEmptyHops; hop++ {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		page, err := client.Topics().GetSentPage(ctx, cursor)
		if err != nil {
			return nil, "", err
		}
		if page == nil {
			return nil, "", nil
		}
		next := strings.TrimSpace(page.NextPage)
		if next != "" && (next == cursor || seen[next]) {
			next = ""
		}
		if len(page.Topics) > 0 || next == "" {
			return page.Topics, next, nil
		}
		seen[next] = true
		cursor = next
	}
	return nil, cursor, nil
}

// SyncSent triggers an on-demand Sent Mail head refresh.
func (e *Engine) SyncSent(ctx context.Context, full bool) (BoxSyncResultDTO, error) {
	return e.SyncBox(ctx, store.BoxKindSent, false, full)
}

// LoadMoreBox loads the next history page for boxKind (including "sentbox").
func (e *Engine) LoadMoreBox(ctx context.Context, boxKind string) (BoxSyncResultDTO, error) {
	return e.SyncBox(ctx, boxKind, true, false)
}

// SyncBox triggers an on-demand sync (head refresh or history loadMore) for a
// specific box kind, including Sent Mail ("sent" / "sentbox").
func (e *Engine) SyncBox(ctx context.Context, boxKind string, loadMore, full bool) (BoxSyncResultDTO, error) {
	if !e.identityVerified.Load() {
		return BoxSyncResultDTO{}, apierr.ErrAuth("verifying account identity")
	}
	canonical := canonicalBoxKind(boxKind)
	if canonical == "" {
		return BoxSyncResultDTO{}, apierr.ErrUsage("unknown box kind: " + boxKind)
	}
	if e.syncer == nil {
		return BoxSyncResultDTO{}, errors.New("syncer is not initialized")
	}

	if canonical == store.BoxKindSent {
		if uid, uErr := e.store.GetMeta(ctx, "user_id"); uErr == nil && uid == "" {
			if _, bErr := e.syncer.VerifyAndBind(ctx); bErr != nil {
				return BoxSyncResultDTO{}, bErr
			}
		}
		var res SentSyncResult
		var err error
		if loadMore {
			res, err = e.syncer.LoadMoreSent(ctx)
		} else {
			res, err = e.syncer.SyncSent(ctx, full)
		}
		if err != nil {
			return BoxSyncResultDTO{}, err
		}
		e.startBackgroundAvatars() //nolint:contextcheck // background avatar sync uses engine lifecycle context
		return BoxSyncResultDTO{
			BoxKind:    store.BoxKindSent,
			Synced:     res.Synced,
			HasMore:    res.HasMore,
			NextCursor: res.NextCursor,
		}, nil
	}

	boxes, err := e.store.Boxes(ctx, 0)
	if err != nil {
		return BoxSyncResultDTO{}, err
	}
	var targets []store.BoxRecord
	for _, b := range boxes {
		if b.ID > 0 && b.Kind == canonical {
			targets = append(targets, b)
		}
	}
	alreadyRefreshed := false
	if len(targets) == 0 && !loadMore {
		accounts, bindErr := e.syncer.VerifyAndBind(ctx)
		if bindErr != nil {
			return BoxSyncResultDTO{}, bindErr
		}
		if _, discErr := e.syncer.DiscoverAndRefreshBoxes(ctx, accounts, full); discErr != nil {
			return BoxSyncResultDTO{}, discErr
		}
		alreadyRefreshed = true
		if boxes, err = e.store.Boxes(ctx, 0); err == nil {
			for _, b := range boxes {
				if b.ID > 0 && b.Kind == canonical {
					targets = append(targets, b)
				}
			}
		}
	}

	hasMore := false
	nextCursor := ""
	syncedCount := 0
	for _, b := range targets {
		if !alreadyRefreshed {
			client, cErr := e.syncer.boxClient(ctx, b.AccountID)
			if cErr != nil {
				return BoxSyncResultDTO{}, cErr
			}
			if loadMore {
				if !b.FullySynced && b.NextHistoryURL != "" {
					if _, stepErr := e.syncer.StepBoxHistory(ctx, client, b.ID); stepErr != nil {
						return BoxSyncResultDTO{}, stepErr
					}
					syncedCount++
				}
			} else {
				if rErr := e.syncer.RefreshBoxHeadOrFeed(ctx, client, b.AccountID, generated.Box{Id: b.ID, Kind: b.Kind, Name: b.Name}, full); rErr != nil {
					return BoxSyncResultDTO{}, rErr
				}
				syncedCount++
			}
		} else {
			syncedCount++
		}
		if updated, ok, bErr := e.store.BoxByID(ctx, b.ID); bErr == nil && ok {
			if !updated.FullySynced && updated.NextHistoryURL != "" {
				hasMore = true
				if nextCursor == "" {
					nextCursor = updated.NextHistoryURL
				}
			}
		}
	}

	e.startBackgroundAvatars() //nolint:contextcheck // background avatar sync uses engine lifecycle context
	return BoxSyncResultDTO{
		BoxKind:    canonical,
		Synced:     syncedCount,
		HasMore:    hasMore,
		NextCursor: nextCursor,
	}, nil
}
