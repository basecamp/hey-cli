package heybrain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/htmlutil"
	"github.com/basecamp/hey-cli/internal/store"
	"github.com/basecamp/hey-cli/internal/terminal"
	"github.com/basecamp/hey-cli/internal/version"
)

const (
	syncFastAPITimeout       = 60 * time.Second
	syncFastDownloadTimeout  = 30 * time.Minute
	syncFastEntriesBatchSize = 100
	syncFastEntriesWorkers   = 8
	syncFastMaxEntryPages    = 50
	syncFastMaxChangesPages  = 100
	syncFastMaxBoxPages      = 2000
	syncFastPhase1Target     = 1000
	syncFastPhase1ImboxLimit = 500
	syncFastPhase1OtherLimit = 150
	syncFastPhase1SmallLimit = 100
	syncFastFolderLimit      = 100
	syncFastDefaultPollBase  = time.Second
	syncFastDefaultPollMax   = 3 * time.Second
	syncFastDefaultPollLimit = 5 * time.Minute
	syncFastPhase1AvatarMax  = 50
)

var (
	errSyncEndpointUnsupported = errors.New("fast sync endpoint not supported by server")
	errSyncFullRequired        = errors.New("server requested full sync")
	errSyncExportForbidden     = errors.New("sync export forbidden")
	syncFastHTTPClient         = &http.Client{Timeout: syncFastAPITimeout}
)

// FastSyncOptions configures two-phase fast sync execution.
type FastSyncOptions struct {
	Full               bool
	Phase1Only         bool
	SkipIdentityVerify bool
}

// FastSyncResult summarizes a fast sync pass.
type FastSyncResult struct {
	UsedFastSync      bool
	BoxesSynced       int
	ClearancesSynced  int
	TopicsHydrated    int
	AvatarsDownloaded int
	ArchiveImported   bool
}

type syncContactJSON struct {
	ID                    int64  `json:"id"`
	AccountID             int64  `json:"account_id"`
	Name                  string `json:"name"`
	EmailAddress          string `json:"email_address"`
	Initials              string `json:"initials"`
	AvatarBackgroundColor string `json:"avatar_background_color"`
	AvatarURL             string `json:"avatar_url"`
}

type syncAccountJSON struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Purpose   string `json:"purpose"`
	Status    string `json:"status"`
	UserID    int64  `json:"user_id"`
	ContactID int64  `json:"contact_id"`
	Owned     bool   `json:"owned"`
	Readonly  bool   `json:"readonly"`
}

type syncBoxJSON struct {
	ID              int64  `json:"id"`
	AccountID       int64  `json:"account_id"`
	Kind            string `json:"kind"`
	Name            string `json:"name"`
	SyncPostingsURL string `json:"sync_postings_url"`
}

type syncFolderJSON struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

type syncClearanceEntryJSON struct {
	ID                    int64  `json:"id"`
	TopicID               int64  `json:"topic_id"`
	Subject               string `json:"subject"`
	Summary               string `json:"summary"`
	AlternativeSenderName string `json:"alternative_sender_name"`
}

type syncClearanceJSON struct {
	ID              int64                   `json:"id"`
	AccountID       int64                   `json:"account_id"`
	Status          string                  `json:"status"`
	CreatedAt       string                  `json:"created_at"`
	UpdatedAt       string                  `json:"updated_at"`
	Petitioner      *syncContactJSON        `json:"petitioner"`
	MostRecentEntry *syncClearanceEntryJSON `json:"most_recent_entry"`
}

type syncBubbleUpScheduleJSON struct {
	BubbleUpAt string `json:"bubble_up_at"`
	SurpriseMe bool   `json:"surprise_me"`
}

type syncPostingJSON struct {
	ID                    int64                     `json:"id"`
	AccountID             int64                     `json:"account_id"`
	BoxID                 int64                     `json:"box_id"`
	BoxKind               string                    `json:"box_kind"`
	TopicID               *int64                    `json:"topic_id"`
	Kind                  string                    `json:"kind"`
	Name                  string                    `json:"name"`
	Summary               string                    `json:"summary"`
	Seen                  bool                      `json:"seen"`
	Bundled               bool                      `json:"bundled"`
	BubbledUp             bool                      `json:"bubbled_up"`
	BubbleUpAt            string                    `json:"bubble_up_at"`
	BubbleUpSurprise      bool                      `json:"bubble_up_surprise"`
	BubbleUpSchedule      *syncBubbleUpScheduleJSON `json:"bubble_up_schedule"`
	ActiveAt              string                    `json:"active_at"`
	CreatedAt             string                    `json:"created_at"`
	VisibleEntryCount     int                       `json:"visible_entry_count"`
	IncludesAttachments   bool                      `json:"includes_attachments"`
	BlockedTrackers       bool                      `json:"blocked_trackers"`
	AppURL                string                    `json:"app_url"`
	FolderIDs             []int64                   `json:"folder_ids"`
	Creator               *syncContactJSON          `json:"creator"`
	AlternativeSenderName string                    `json:"alternative_sender_name"`
}

type syncSnapshotResponse struct {
	ServerTime     string `json:"server_time"`
	ChangesSince   string `json:"changes_since"`
	ChangesVersion int    `json:"changes_version"`
	ChangesURL     string `json:"changes_url"`
	Identity       struct {
		ID             int64            `json:"id"`
		Name           string           `json:"name"`
		FirstWeekDay   *int32           `json:"first_week_day"`
		PrimaryContact *syncContactJSON `json:"primary_contact"`
	} `json:"identity"`
	Accounts   []syncAccountJSON `json:"accounts"`
	Boxes      []syncBoxJSON     `json:"boxes"`
	Folders    []syncFolderJSON  `json:"folders"`
	Clearances struct {
		Items     []syncClearanceJSON `json:"items"`
		Truncated bool                `json:"truncated"`
	} `json:"clearances"`
}

type syncBoxPostingsResponse struct {
	BoxID      int64             `json:"box_id"`
	BoxKind    string            `json:"box_kind"`
	HasMore    bool              `json:"has_more"`
	NextCursor string            `json:"next_cursor"`
	NextURL    string            `json:"next_url"`
	Postings   []syncPostingJSON `json:"postings"`
}

type syncFoldersPostingsResponse struct {
	FolderIDs []int64           `json:"folder_ids"`
	Postings  []syncPostingJSON `json:"postings"`
}

type syncEntryAddressedJSON struct {
	Directly []syncContactJSON `json:"directly"`
	Copied   []syncContactJSON `json:"copied"`
}

type syncEntryJSON struct {
	ID                    int64                   `json:"id"`
	TopicID               int64                   `json:"topic_id"`
	AccountID             int64                   `json:"account_id"`
	Kind                  string                  `json:"kind"`
	Subject               string                  `json:"subject"`
	Content               string                  `json:"content"`
	CreatedAt             string                  `json:"created_at"`
	Creator               *syncContactJSON        `json:"creator"`
	Sender                *syncContactJSON        `json:"sender"`
	AlternativeSenderName string                  `json:"alternative_sender_name"`
	Addressed             *syncEntryAddressedJSON `json:"addressed"`
}

type syncEntriesTopicJSON struct {
	TopicID     int64           `json:"topic_id"`
	AccountID   int64           `json:"account_id"`
	ScreenedIn  bool            `json:"screened_in"`
	Complete    bool            `json:"complete"`
	NextAfterID *int64          `json:"next_after_id"`
	Entries     []syncEntryJSON `json:"entries"`
}

type syncEntriesResponse struct {
	Topics            []syncEntriesTopicJSON `json:"topics"`
	OmittedTopicIDs   []int64                `json:"omitted_topic_ids"`
	RemainingTopicIDs []int64                `json:"remaining_topic_ids"`
}

type syncDeletedPostingJSON struct {
	ID int64 `json:"id"`
}

type syncChangesResponse struct {
	NextSince      string `json:"next_since"`
	NextChangesURL string `json:"next_changes_url"`
	HasMore        bool   `json:"has_more"`
	NextURL        string `json:"next_url"`
	Postings       struct {
		Upserted []syncPostingJSON        `json:"upserted"`
		Deleted  []syncDeletedPostingJSON `json:"deleted"`
	} `json:"postings"`
	Folders struct {
		Upserted []syncFolderJSON `json:"upserted"`
		AllIDs   []int64          `json:"all_ids"`
	} `json:"folders"`
	Clearances struct {
		Upserted   []syncClearanceJSON `json:"upserted"`
		PendingIDs []int64             `json:"pending_ids"`
		Truncated  bool                `json:"truncated"`
	} `json:"clearances"`
}

type syncExportResponse struct {
	ID             int64  `json:"id"`
	Status         string `json:"status"`
	ChangesSince   string `json:"changes_since"`
	ChangesVersion int    `json:"changes_version"`
	PostingCount   int    `json:"posting_count"`
	EntryCount     int    `json:"entry_count"`
	ByteSize       int64  `json:"byte_size"`
	ExpiresAt      string `json:"expires_at"`
	DownloadURL    string `json:"download_url"`
	Error          string `json:"error"`
}

type boxCursorState struct {
	box        syncBoxJSON
	hasMore    bool
	nextCursor string
	nextURL    string
}

// RunFastSync attempts the two-phase /sync/* protocol (or steady-state
// /sync/changes.json when already synced). If the server does not implement
// /sync/* (404/405/501), it returns UsedFastSync=false, nil so callers fall
// back seamlessly to the legacy sync engine.
func (s *Syncer) RunFastSync(ctx context.Context, opts FastSyncOptions) (FastSyncResult, error) {
	if strings.TrimSpace(s.BaseURL) == "" || s.AuthMgr == nil {
		return FastSyncResult{}, nil
	}

	// Resume an interrupted archive replay before deciding between incremental and full.
	replaySince, _ := s.Store.GetMeta(ctx, "archive_replay_since")
	syncSince, _ := s.Store.GetMeta(ctx, "sync_changes_since")
	archiveImported, _ := s.Store.GetMeta(ctx, "archive_imported")
	changesVer, _ := s.Store.GetMeta(ctx, "sync_changes_version")
	if changesVer == "" {
		changesVer, _ = s.Store.GetMeta(ctx, "archive_changes_version")
	}
	if changesVer == "" {
		changesVer = "1"
	}

	// Steady-state incremental path: already synced + archive imported + no pending replay.
	if !opts.Full && syncSince != "" && archiveImported == "1" && replaySince == "" {
		if !opts.SkipIdentityVerify {
			if _, err := s.VerifyAndBind(ctx); err != nil {
				return FastSyncResult{}, err
			}
		}
		res, err := s.runFastChangesOnly(ctx, syncSince, changesVer, nil, false)
		if errors.Is(err, errSyncEndpointUnsupported) {
			return FastSyncResult{}, nil
		}
		if errors.Is(err, errSyncFullRequired) {
			_ = s.Store.SetMeta(ctx, "sync_changes_since", "")
			return s.runTwoPhaseSync(ctx, FastSyncOptions{
				Full:               true,
				Phase1Only:         opts.Phase1Only,
				SkipIdentityVerify: true,
			})
		}
		return res, err
	}

	// Interrupted archive replay path: archive was imported but catch-up failed/interrupted.
	if !opts.Full && archiveImported == "1" && replaySince != "" {
		if !opts.SkipIdentityVerify {
			if _, err := s.VerifyAndBind(ctx); err != nil {
				return FastSyncResult{}, err
			}
		}
		boxes, _ := s.Store.Boxes(ctx, 0)
		boxIDs := make([]int64, 0, len(boxes))
		for _, b := range boxes {
			if b.ID > 0 {
				boxIDs = append(boxIDs, b.ID)
			}
		}
		res, err := s.runFastChangesOnly(ctx, replaySince, changesVer, boxIDs, true)
		if errors.Is(err, errSyncEndpointUnsupported) {
			return FastSyncResult{}, nil
		}
		if errors.Is(err, errSyncFullRequired) {
			return s.runTwoPhaseSync(ctx, FastSyncOptions{
				Full:               true,
				Phase1Only:         opts.Phase1Only,
				SkipIdentityVerify: true,
			})
		}
		return res, err
	}

	return s.runTwoPhaseSync(ctx, opts)
}

// RunFastIncremental runs a single steady-state /sync/changes.json catch-up
// (used by watch --sync). Returns UsedFastSync=false if unsupported.
func (s *Syncer) RunFastIncremental(ctx context.Context) (FastSyncResult, error) {
	return s.RunFastSync(ctx, FastSyncOptions{SkipIdentityVerify: true})
}

func (s *Syncer) runTwoPhaseSync(ctx context.Context, opts FastSyncOptions) (FastSyncResult, error) {
	// 1. GET /sync/snapshot.json
	var snap syncSnapshotResponse
	if err := s.syncGetJSON(ctx, s.syncURL("/sync/snapshot.json", nil), &snap); err != nil {
		if errors.Is(err, errSyncEndpointUnsupported) {
			return FastSyncResult{}, nil
		}
		return FastSyncResult{}, err
	}

	// Bind identity BEFORE mutating any local store tables.
	if snap.Identity.ID <= 0 {
		return FastSyncResult{}, apierr.ErrAPI(0, "could not verify authenticated HEY user identity from sync snapshot")
	}
	if err := s.bindSnapshotIdentity(ctx, &snap); err != nil {
		return FastSyncResult{}, err
	}

	// Yield cleanly if another sync process currently holds sync.lock.
	fl, gotLock := TrySyncLock(s.Store.Path())
	if !gotLock {
		return FastSyncResult{UsedFastSync: true}, nil
	}

	defaultAccountID := int64(0)
	if len(snap.Accounts) == 1 {
		defaultAccountID = snap.Accounts[0].ID
	}
	sortedBoxes := sortSyncBoxes(snap.Boxes)
	boxRecords := make([]store.BoxRecord, 0, len(sortedBoxes))
	boxIDs := make([]int64, 0, len(sortedBoxes))
	for _, b := range sortedBoxes {
		accID := b.AccountID
		if accID == 0 {
			accID = defaultAccountID
		}
		boxRecords = append(boxRecords, store.BoxRecord{
			ID: b.ID, AccountID: accID, Kind: b.Kind, Name: b.Name,
		})
		boxIDs = append(boxIDs, b.ID)
	}

	folderRecords := make([]store.FolderRecord, 0, len(snap.Folders))
	for _, f := range snap.Folders {
		folderRecords = append(folderRecords, syncFolderToRecord(f))
	}

	clearanceRecords := make([]store.ClearanceRecord, 0, len(snap.Clearances.Items))
	for _, c := range snap.Clearances.Items {
		clearanceRecords = append(clearanceRecords, syncClearanceToRecord(c, defaultAccountID))
	}

	if err := s.Store.UpsertBoxes(ctx, boxRecords); err != nil {
		unlockSyncFile(fl)
		return FastSyncResult{}, fmt.Errorf("save snapshot boxes: %w", err)
	}
	if err := s.Store.ReplaceFolders(ctx, folderRecords); err != nil {
		unlockSyncFile(fl)
		return FastSyncResult{}, fmt.Errorf("save snapshot folders: %w", err)
	}
	if err := s.Store.ReplaceClearances(ctx, 0, clearanceRecords); err != nil {
		unlockSyncFile(fl)
		return FastSyncResult{}, fmt.Errorf("save snapshot clearances: %w", err)
	}
	if opts.Full {
		_ = s.Store.SetMeta(ctx, "archive_imported", "")
		_ = s.Store.SetMeta(ctx, "archive_replay_since", "")
		_ = s.Store.SetMeta(ctx, "pending_export_id", "")
	}
	unlockSyncFile(fl)

	result := FastSyncResult{
		UsedFastSync:     true,
		BoxesSynced:      len(sortedBoxes),
		ClearancesSynced: len(clearanceRecords),
	}

	// Determine whether we should kick off Phase 2 archive export in parallel with Phase 1.
	archiveImported, _ := s.Store.GetMeta(ctx, "archive_imported")
	needArchive := !opts.Phase1Only && (opts.Full || archiveImported != "1")
	var pendingExportID int64
	if !opts.Full {
		if rawID, _ := s.Store.GetMeta(ctx, "pending_export_id"); rawID != "" {
			if id, parseErr := strconv.ParseInt(rawID, 10, 64); parseErr == nil && id > 0 {
				pendingExportID = id
			}
		}
	}

	// 2. Phase 1 parallel fetch:
	//    - POST /sync/exports.json (if needArchive && pendingExportID == 0)
	//    - GET /sync/boxes/:id/postings.json (hot working set ~1,000 postings, including >= 100 Feed items)
	//    - GET /sync/folders/postings.json?limit=100 (if folders exist)
	type boxFetchOutcome struct {
		state    boxCursorState
		postings []syncPostingJSON
		err      error
	}

	var (
		exportWG      sync.WaitGroup
		startedExport *syncExportResponse
		exportErr     error
	)
	if needArchive && pendingExportID == 0 {
		exportWG.Add(1)
		go func() {
			defer exportWG.Done()
			startedExport, exportErr = s.createSyncExport(ctx)
		}()
	}

	boxOutcomes := make([]boxFetchOutcome, len(sortedBoxes))
	var folderPostings []syncPostingJSON
	var p1WG sync.WaitGroup
	sem := make(chan struct{}, 6)

	for i, b := range sortedBoxes {
		p1WG.Add(1)
		sem <- struct{}{}
		go func(idx int, box syncBoxJSON) {
			defer p1WG.Done()
			defer func() { <-sem }()
			limit := phase1BoxLimit(box.Kind)
			resp, err := s.fetchSyncBoxPostings(ctx, box.ID, limit, "", "")
			if err != nil {
				boxOutcomes[idx].err = err
				return
			}
			boxOutcomes[idx] = boxFetchOutcome{
				state: boxCursorState{
					box:        box,
					hasMore:    resp.HasMore,
					nextCursor: resp.NextCursor,
					nextURL:    resp.NextURL,
				},
				postings: resp.Postings,
			}
		}(i, b)
	}

	if len(snap.Folders) > 0 {
		p1WG.Add(1)
		sem <- struct{}{}
		go func() {
			defer p1WG.Done()
			defer func() { <-sem }()
			var resp syncFoldersPostingsResponse
			q := url.Values{"limit": {strconv.Itoa(syncFastFolderLimit)}}
			if err := s.syncGetJSON(ctx, s.syncURL("/sync/folders/postings.json", q), &resp); err == nil {
				folderPostings = resp.Postings
			}
		}()
	}

	p1WG.Wait()

	var (
		phase1Postings []store.PostingRecord
		phase1Folders  = make(map[int64][]int64)
		seenPostingID  = make(map[int64]bool)
		boxStates      = make([]boxCursorState, 0, len(sortedBoxes))
		totalBoxCount  int
		contactsMap    = make(map[int64]store.ContactRecord)
	)
	recordContact := func(c *syncContactJSON, accID int64) {
		if c == nil || c.ID <= 0 || c.EmailAddress == "" {
			return
		}
		if _, exists := contactsMap[c.ID]; exists {
			return
		}
		aID := c.AccountID
		if aID == 0 {
			aID = accID
		}
		contactsMap[c.ID] = store.ContactRecord{
			ID:                    c.ID,
			AccountID:             aID,
			Name:                  c.Name,
			EmailAddress:          c.EmailAddress,
			AvatarURL:             c.AvatarURL,
			AvatarBackgroundColor: c.AvatarBackgroundColor,
			Initials:              c.Initials,
		}
	}

	for i := range boxOutcomes {
		if boxOutcomes[i].err != nil {
			exportWG.Wait()
			return FastSyncResult{}, boxOutcomes[i].err
		}
		boxStates = append(boxStates, boxOutcomes[i].state)
		totalBoxCount += len(boxOutcomes[i].postings)
		for _, p := range boxOutcomes[i].postings {
			recordContact(p.Creator, defaultAccountID)
			if seenPostingID[p.ID] {
				continue
			}
			seenPostingID[p.ID] = true
			phase1Postings = append(phase1Postings, syncPostingToRecord(p, boxOutcomes[i].state.box.ID, boxOutcomes[i].state.box.Kind, defaultAccountID))
			phase1Folders[p.ID] = p.FolderIDs
		}
	}

	// If Imbox still has more and we haven't reached the ~1,000 hot target, fetch one more Imbox page.
	if totalBoxCount < syncFastPhase1Target {
		for i := range boxStates {
			if boxStates[i].box.Kind == hey.BoxKindImbox && boxStates[i].hasMore && (boxStates[i].nextCursor != "" || boxStates[i].nextURL != "") {
				rem := min(syncFastPhase1ImboxLimit, syncFastPhase1Target-totalBoxCount)
				resp, err := s.fetchSyncBoxPostings(ctx, boxStates[i].box.ID, rem, boxStates[i].nextCursor, boxStates[i].nextURL)
				if err != nil {
					exportWG.Wait()
					return FastSyncResult{}, err
				}
				boxStates[i].hasMore = resp.HasMore
				boxStates[i].nextCursor = resp.NextCursor
				boxStates[i].nextURL = resp.NextURL
				for _, p := range resp.Postings {
					recordContact(p.Creator, defaultAccountID)
					if seenPostingID[p.ID] {
						continue
					}
					seenPostingID[p.ID] = true
					phase1Postings = append(phase1Postings, syncPostingToRecord(p, boxStates[i].box.ID, boxStates[i].box.Kind, defaultAccountID))
					phase1Folders[p.ID] = p.FolderIDs
				}
				break
			}
		}
	}

	for _, p := range folderPostings {
		recordContact(p.Creator, defaultAccountID)
		if seenPostingID[p.ID] {
			continue
		}
		seenPostingID[p.ID] = true
		phase1Postings = append(phase1Postings, syncPostingToRecord(p, p.BoxID, p.BoxKind, defaultAccountID))
		phase1Folders[p.ID] = p.FolderIDs
	}

	if len(contactsMap) > 0 {
		contactsSlice := make([]store.ContactRecord, 0, len(contactsMap))
		for _, c := range contactsMap {
			contactsSlice = append(contactsSlice, c)
		}
		_ = s.Store.UpsertContacts(ctx, contactsSlice)
	}

	s.notifyTopicsMutated(phase1Postings)
	if err := WithSyncLock(ctx, s.Store.Path(), func() error {
		return s.Store.CommitPostingsWithFolders(ctx, phase1Postings, phase1Folders)
	}); err != nil {
		exportWG.Wait()
		return FastSyncResult{}, fmt.Errorf("commit phase 1 postings: %w", err)
	}

	// 3. Batch-hydrate all Phase 1 unique topics (Imbox, Feedbox up to 150, Later, Aside, Screener clearances).
	phase1Topics := collectPhase1TopicIDs(phase1Postings, clearanceRecords)
	if !opts.Full {
		if filtered, fErr := s.Store.UnhydratedFromList(ctx, phase1Topics); fErr == nil {
			phase1Topics = filtered
		}
	}
	hydrated, err := s.hydrateTopicsBatch(ctx, phase1Topics)
	if err != nil {
		exportWG.Wait()
		return FastSyncResult{}, err
	}
	result.TopicsHydrated += hydrated

	// Refresh head page of Sent Mail (/topics/sent.json) best-effort.
	s.SyncSentBestEffort(ctx, opts.Full)

	// Fetch top 50 hot Imbox + user avatars in Phase 1 before signaling Phase 1 readiness.
	if avatarStats, aErr := s.SyncPriorityAvatars(ctx, syncFastPhase1AvatarMax); aErr == nil {
		result.AvatarsDownloaded = avatarStats.Downloaded
	}
	s.notifyCommitted(ChangeEvent{Kind: "sync", Reason: "phase1"})

	// Collect export launch result (if launched in parallel with Phase 1).
	exportWG.Wait()
	if startedExport != nil && startedExport.ID > 0 {
		pendingExportID = startedExport.ID
		_ = s.Store.SetMeta(ctx, "pending_export_id", strconv.FormatInt(pendingExportID, 10))
	}

	if opts.Phase1Only {
		return result, nil
	}

	// 4. Phase 2: Archive export download & streaming import (or fallback to box pagination).
	catchUpSince := snap.ChangesSince
	catchUpVersion := snap.ChangesVersion
	if catchUpVersion <= 0 {
		catchUpVersion = 1
	}

	archiveSucceeded := false
	if needArchive && pendingExportID > 0 && exportErr == nil {
		impRes, impErr := s.completeArchiveExport(ctx, pendingExportID, startedExport)
		if impErr == nil {
			archiveSucceeded = true
			result.ArchiveImported = true
			if impRes.ChangesSince != "" {
				catchUpSince = impRes.ChangesSince
			}
			if impRes.ChangesVersion > 0 {
				catchUpVersion = impRes.ChangesVersion
			}
		} else if ctx.Err() != nil {
			return result, ctx.Err()
		}
	}

	if needArchive && !archiveSucceeded {
		// Graceful fallback: finish paginating boxes via /sync/boxes/:id/postings.json
		// and batch-hydrate remaining unhydrated topics via /sync/entries.json.
		if err := s.paginateRemainingBoxes(ctx, boxStates, defaultAccountID); err != nil {
			return result, err
		}
		remainingTopics, qErr := s.Store.NextUnhydratedTopics(ctx, 0, 0)
		if qErr != nil {
			return result, qErr
		}
		extraHydrated, hErr := s.hydrateTopicsBatch(ctx, remainingTopics)
		if hErr != nil {
			return result, hErr
		}
		result.TopicsHydrated += extraHydrated
		_ = s.Store.SetMeta(ctx, "archive_imported", "1")
		_ = s.Store.SetMeta(ctx, "pending_export_id", "")
	}

	// 5. Mandatory authoritative catch-up from T_export (or snapshot changes_since).
	if catchUpSince != "" {
		deltaRes, deltaErr := s.runFastChangesOnly(ctx, catchUpSince, strconv.Itoa(catchUpVersion), boxIDs, true)
		if deltaErr != nil {
			return result, deltaErr
		}
		result.TopicsHydrated += deltaRes.TopicsHydrated
	} else {
		_ = WithSyncLock(ctx, s.Store.Path(), func() error {
			return s.Store.MarkBoxesFullySynced(ctx, boxIDs, time.Now().UTC().Format(time.RFC3339))
		})
	}

	s.notifyCommitted(ChangeEvent{Kind: "sync", Reason: "complete"})
	return result, nil
}

func (s *Syncer) completeArchiveExport(ctx context.Context, exportID int64, initial *syncExportResponse) (store.ArchiveImportResult, error) {
	exp := initial
	pollBase := s.ExportPollBase
	if pollBase <= 0 {
		pollBase = syncFastDefaultPollBase
	}
	pollMax := max(pollBase*3, syncFastDefaultPollMax)
	if s.ExportPollBase > 0 {
		pollMax = pollBase * 3
	}
	pollDeadline := time.Now().Add(syncFastDefaultPollLimit)

	delay := pollBase
	for {
		if exp == nil || (exp.Status != "processed" && exp.Status != "failed" && exp.Status != "expired") {
			if exp != nil {
				if !sleepContext(ctx, delay) {
					return store.ArchiveImportResult{}, ctx.Err()
				}
				delay = min(delay+pollBase, pollMax)
			}
			if time.Now().After(pollDeadline) {
				_ = s.Store.SetMeta(ctx, "pending_export_id", "")
				return store.ArchiveImportResult{}, errors.New("sync export timed out")
			}
			var polled syncExportResponse
			pollPath := fmt.Sprintf("/sync/exports/%d.json", exportID)
			if err := s.syncGetJSON(ctx, s.syncURL(pollPath, nil), &polled); err != nil {
				if errors.Is(err, errSyncEndpointUnsupported) {
					_ = s.Store.SetMeta(ctx, "pending_export_id", "")
				}
				return store.ArchiveImportResult{}, err
			}
			exp = &polled
		}

		switch exp.Status {
		case "processed":
			if strings.TrimSpace(exp.DownloadURL) == "" {
				_ = s.Store.SetMeta(ctx, "pending_export_id", "")
				return store.ArchiveImportResult{}, errors.New("sync export processed without download_url")
			}
			res, err := s.downloadAndImportArchive(ctx, exp.DownloadURL)
			if err != nil {
				return store.ArchiveImportResult{}, err
			}
			_ = s.Store.SetMeta(ctx, "pending_export_id", "")
			if res.ChangesSince == "" {
				res.ChangesSince = exp.ChangesSince
			}
			if res.ChangesVersion <= 0 {
				res.ChangesVersion = exp.ChangesVersion
			}
			return res, nil
		case "failed", "expired":
			_ = s.Store.SetMeta(ctx, "pending_export_id", "")
			return store.ArchiveImportResult{}, fmt.Errorf("sync export %s: %s", terminal.SanitizeLine(exp.Status), terminal.SanitizeLine(exp.Error))
		}
	}
}

func (s *Syncer) downloadAndImportArchive(ctx context.Context, downloadURL string) (store.ArchiveImportResult, error) {
	parsed, err := url.Parse(strings.TrimSpace(downloadURL))
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return store.ArchiveImportResult{}, fmt.Errorf("invalid archive download URL")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return store.ArchiveImportResult{}, err
	}
	req.Header.Set("User-Agent", version.UserAgent())

	// Plain HTTP client: NEVER send HEY Authorization or Cookie headers to S3.
	plainClient := &http.Client{
		Timeout: syncFastDownloadTimeout,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects downloading archive")
			}
			r.Header.Del("Authorization")
			r.Header.Del("Cookie")
			return nil
		},
	}

	resp, err := plainClient.Do(req)
	if err != nil {
		return store.ArchiveImportResult{}, fmt.Errorf("download archive: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return store.ArchiveImportResult{}, fmt.Errorf("download archive HTTP %d", resp.StatusCode)
	}

	var result store.ArchiveImportResult
	if err := WithSyncLock(ctx, s.Store.Path(), func() error {
		var impErr error
		result, impErr = s.Store.ImportArchive(ctx, resp.Body)
		return impErr
	}); err != nil {
		return store.ArchiveImportResult{}, err
	}
	s.notifyCommitted(ChangeEvent{Kind: "sync", Reason: "archive_import"})
	return result, nil
}

func (s *Syncer) paginateRemainingBoxes(ctx context.Context, states []boxCursorState, defaultAccountID int64) error {
	for _, st := range states {
		cur, nextURL, hasMore := st.nextCursor, st.nextURL, st.hasMore
		seenCursors := make(map[string]bool)
		for range syncFastMaxBoxPages {
			if !hasMore || (cur == "" && nextURL == "") {
				break
			}
			key := cur + "|" + nextURL
			if seenCursors[key] {
				break
			}
			seenCursors[key] = true

			resp, err := s.fetchSyncBoxPostings(ctx, st.box.ID, syncFastPhase1ImboxLimit, cur, nextURL)
			if err != nil {
				return err
			}
			postings := make([]store.PostingRecord, 0, len(resp.Postings))
			folderMap := make(map[int64][]int64, len(resp.Postings))
			for _, p := range resp.Postings {
				postings = append(postings, syncPostingToRecord(p, st.box.ID, st.box.Kind, defaultAccountID))
				folderMap[p.ID] = p.FolderIDs
			}
			if len(postings) > 0 {
				s.notifyTopicsMutated(postings)
				if err := WithSyncLock(ctx, s.Store.Path(), func() error {
					return s.Store.CommitPostingsWithFolders(ctx, postings, folderMap)
				}); err != nil {
					return err
				}
			}
			hasMore = resp.HasMore
			cur = resp.NextCursor
			nextURL = resp.NextURL
		}
	}
	return nil
}

func (s *Syncer) runFastChangesOnly(ctx context.Context, since, ver string, markBoxesSynced []int64, clearArchiveReplay bool) (FastSyncResult, error) {
	if ver == "" {
		ver = "1"
	}
	nextURL := s.syncURL("/sync/changes.json", url.Values{
		"since": {since},
		"v":     {ver},
	})

	result := FastSyncResult{UsedFastSync: true}
	var allNeedsHydration []int64
	seenURLs := make(map[string]bool)

	for range syncFastMaxChangesPages {
		if nextURL == "" || seenURLs[nextURL] {
			break
		}
		seenURLs[nextURL] = true

		var resp syncChangesResponse
		if err := s.syncGetJSON(ctx, nextURL, &resp); err != nil {
			return FastSyncResult{}, err
		}

		postings := make([]store.PostingRecord, 0, len(resp.Postings.Upserted))
		folderMap := make(map[int64][]int64, len(resp.Postings.Upserted))
		for _, p := range resp.Postings.Upserted {
			postings = append(postings, syncPostingToRecord(p, p.BoxID, p.BoxKind, 0))
			folderMap[p.ID] = p.FolderIDs
		}
		deletedIDs := make([]int64, 0, len(resp.Postings.Deleted))
		for _, d := range resp.Postings.Deleted {
			if d.ID > 0 {
				deletedIDs = append(deletedIDs, d.ID)
			}
		}
		folders := make([]store.FolderRecord, 0, len(resp.Folders.Upserted))
		for _, f := range resp.Folders.Upserted {
			folders = append(folders, syncFolderToRecord(f))
		}
		clearances := make([]store.ClearanceRecord, 0, len(resp.Clearances.Upserted))
		for _, c := range resp.Clearances.Upserted {
			clearances = append(clearances, syncClearanceToRecord(c, 0))
		}

		finalPage := !resp.HasMore
		commit := store.SyncChangesCommit{
			UpsertedPostings:   postings,
			PostingFolders:     folderMap,
			DeletedPostingIDs:  deletedIDs,
			UpsertedFolders:    folders,
			AllFolderIDs:       resp.Folders.AllIDs,
			HasAllFolderIDs:    resp.Folders.AllIDs != nil,
			UpsertedClearances: clearances,
			PendingClearanceID: resp.Clearances.PendingIDs,
			ClearancesTrunc:    resp.Clearances.Truncated,
			HasClearanceSync:   resp.Clearances.PendingIDs != nil || resp.Clearances.Truncated,
			SyncedAt:           time.Now().UTC().Format(time.RFC3339),
		}
		if finalPage {
			commit.MarkBoxesSynced = markBoxesSynced
			commit.NextSince = resp.NextSince
			commit.ChangesVersion = ver
			commit.ClearArchiveReplay = clearArchiveReplay
		}

		s.notifyTopicsMutated(postings)
		var pageHydrate []int64
		if err := WithSyncLock(ctx, s.Store.Path(), func() error {
			var applyErr error
			pageHydrate, applyErr = s.Store.ApplySyncChanges(ctx, commit)
			return applyErr
		}); err != nil {
			return FastSyncResult{}, fmt.Errorf("apply sync changes: %w", err)
		}
		if len(postings) > 0 || len(deletedIDs) > 0 || len(folders) > 0 || len(clearances) > 0 {
			s.notifyCommitted(ChangeEvent{Kind: "sync", Reason: "changes"})
		}
		allNeedsHydration = append(allNeedsHydration, pageHydrate...)
		result.ClearancesSynced += len(clearances)

		if !resp.HasMore {
			break
		}
		follow := resp.NextURL
		if follow == "" {
			follow = resp.NextChangesURL
		}
		nextURL = s.resolveSameOriginSyncURL(follow)
	}

	if len(allNeedsHydration) > 0 {
		hydrated, err := s.hydrateTopicsBatch(ctx, allNeedsHydration)
		if err != nil {
			return result, err
		}
		result.TopicsHydrated += hydrated
	}

	if boxes, err := s.Store.Boxes(ctx, 0); err == nil {
		for _, b := range boxes {
			if b.ID > 0 {
				result.BoxesSynced++
			}
		}
	}
	s.SyncSentBestEffort(ctx, false)
	return result, nil
}

// HydrateUnhydratedFast drains locally unhydrated topics using /sync/entries.json.
func (s *Syncer) HydrateUnhydratedFast(ctx context.Context) (int, error) {
	topics, err := s.Store.NextUnhydratedTopics(ctx, 0, syncFastEntriesBatchSize*syncFastEntriesWorkers)
	if err != nil || len(topics) == 0 {
		return 0, err
	}
	return s.hydrateTopicsBatch(ctx, topics)
}

func (s *Syncer) hydrateTopicsBatch(ctx context.Context, topicIDs []int64) (int, error) {
	pending := dedupePositiveIDs(topicIDs)
	if len(pending) == 0 {
		return 0, nil
	}

	attempts := make(map[int64]int, len(pending))
	totalHydrated := 0

	for len(pending) > 0 {
		if ctx.Err() != nil {
			return totalHydrated, ctx.Err()
		}
		var chunks [][]int64
		for i := 0; i < len(pending); i += syncFastEntriesBatchSize {
			end := min(i+syncFastEntriesBatchSize, len(pending))
			chunks = append(chunks, pending[i:end])
		}

		type chunkOutcome struct {
			batches   []store.TopicEntriesBatch
			remaining []int64
			err       error
		}
		outcomes := make([]chunkOutcome, len(chunks))

		sem := make(chan struct{}, syncFastEntriesWorkers)
		var wg sync.WaitGroup
		for i, chunk := range chunks {
			wg.Add(1)
			sem <- struct{}{}
			go func(idx int, ids []int64) {
				defer wg.Done()
				defer func() { <-sem }()
				batches, remaining, err := s.fetchEntriesChunk(ctx, ids)
				outcomes[idx] = chunkOutcome{batches: batches, remaining: remaining, err: err}
			}(i, chunk)
		}
		wg.Wait()

		var combinedBatches []store.TopicEntriesBatch
		var nextPending []int64
		for _, out := range outcomes {
			if out.err != nil {
				return totalHydrated, out.err
			}
			if len(out.batches) > 0 {
				combinedBatches = append(combinedBatches, out.batches...)
			}
			for _, remID := range out.remaining {
				if remID > 0 && attempts[remID] < 3 {
					attempts[remID]++
					nextPending = append(nextPending, remID)
				}
			}
		}
		if len(combinedBatches) > 0 {
			if err := WithSyncLock(ctx, s.Store.Path(), func() error {
				return s.Store.SaveTopicsEntriesBatch(ctx, combinedBatches)
			}); err != nil {
				return totalHydrated, fmt.Errorf("save hydrated entries batch: %w", err)
			}
			totalHydrated += len(combinedBatches)
			s.notifyCommitted(ChangeEvent{Kind: "hydrate"})
		}
		pending = dedupePositiveIDs(nextPending)
	}
	return totalHydrated, nil
}

func (s *Syncer) fetchEntriesChunk(ctx context.Context, topicIDs []int64) ([]store.TopicEntriesBatch, []int64, error) {
	idStrs := make([]string, len(topicIDs))
	for i, id := range topicIDs {
		idStrs[i] = strconv.FormatInt(id, 10)
	}
	q := url.Values{"topic_ids": {strings.Join(idStrs, ",")}}
	var resp syncEntriesResponse
	if err := s.syncGetJSON(ctx, s.syncURL("/sync/entries.json", q), &resp); err != nil {
		return nil, nil, err
	}

	batches := make([]store.TopicEntriesBatch, 0, len(resp.Topics))
	for _, t := range resp.Topics {
		entries := convertSyncEntries(t.TopicID, t.AccountID, t.Entries)
		complete := t.Complete
		nextAfter := t.NextAfterID

		// Paginate large multi-page topics via single-topic after_id cursor.
		for page := 0; !complete && nextAfter != nil && *nextAfter > 0 && page < syncFastMaxEntryPages; page++ {
			pq := url.Values{
				"topic_ids": {strconv.FormatInt(t.TopicID, 10)},
				"after_id":  {strconv.FormatInt(*nextAfter, 10)},
			}
			var pageResp syncEntriesResponse
			if err := s.syncGetJSON(ctx, s.syncURL("/sync/entries.json", pq), &pageResp); err != nil {
				return nil, nil, err
			}
			if len(pageResp.Topics) == 0 {
				break
			}
			pt := pageResp.Topics[0]
			entries = append(entries, convertSyncEntries(pt.TopicID, pt.AccountID, pt.Entries)...)
			complete = pt.Complete
			if pt.NextAfterID == nil || *pt.NextAfterID == *nextAfter {
				break
			}
			nextAfter = pt.NextAfterID
		}

		batches = append(batches, store.TopicEntriesBatch{
			TopicID:  t.TopicID,
			Entries:  entries,
			Complete: complete,
		})
	}
	return batches, resp.RemainingTopicIDs, nil
}

func (s *Syncer) createSyncExport(ctx context.Context) (*syncExportResponse, error) {
	var resp syncExportResponse
	err := s.syncRequestJSON(ctx, http.MethodPost, s.syncURL("/sync/exports.json", nil), &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

func (s *Syncer) fetchSyncBoxPostings(ctx context.Context, boxID int64, limit int, cursor, nextURL string) (*syncBoxPostingsResponse, error) {
	reqURL := s.resolveSameOriginSyncURL(nextURL)
	if reqURL == "" {
		q := url.Values{"limit": {strconv.Itoa(limit)}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		reqURL = s.syncURL(fmt.Sprintf("/sync/boxes/%d/postings.json", boxID), q)
	}
	var resp syncBoxPostingsResponse
	if err := s.syncGetJSON(ctx, reqURL, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (s *Syncer) bindSnapshotIdentity(ctx context.Context, snap *syncSnapshotResponse) error {
	name := snap.Identity.Name
	var email, avatarURL, avatarColor, initials string
	if snap.Identity.PrimaryContact != nil {
		if snap.Identity.PrimaryContact.Name != "" {
			name = snap.Identity.PrimaryContact.Name
		}
		email = snap.Identity.PrimaryContact.EmailAddress
		avatarURL = snap.Identity.PrimaryContact.AvatarURL
		avatarColor = snap.Identity.PrimaryContact.AvatarBackgroundColor
		initials = snap.Identity.PrimaryContact.Initials
	}
	meta := map[string]string{
		"user_name":         name,
		"user_email":        email,
		"user_avatar_url":   avatarURL,
		"user_avatar_color": avatarColor,
		"user_initials":     initials,
	}
	if snap.Identity.FirstWeekDay != nil {
		meta["user_first_week_day"] = strconv.Itoa(int(*snap.Identity.FirstWeekDay))
	}
	return s.Store.BindIdentity(ctx, NormalizedBaseURL(s.BaseURL), snap.Identity.ID, meta)
}

func (s *Syncer) syncGetJSON(ctx context.Context, rawURL string, dst any) error {
	return s.syncRequestJSON(ctx, http.MethodGet, rawURL, dst)
}

func (s *Syncer) syncRequestJSON(ctx context.Context, method, rawURL string, dst any) error {
	refreshed := false

	for attempt := range 3 {
		req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", version.UserAgent())
		if s.AuthMgr != nil {
			if authErr := s.AuthMgr.AuthenticateRequest(ctx, req); authErr != nil {
				return apierr.FromSDK(authErr)
			}
		}

		resp, err := syncFastHTTPClient.Do(req)
		if err != nil {
			return err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return readErr
		}

		switch resp.StatusCode {
		case http.StatusOK, http.StatusCreated, http.StatusAccepted:
			if dst == nil || len(body) == 0 {
				return nil
			}
			if err := json.Unmarshal(body, dst); err != nil {
				return fmt.Errorf("decode %s %s: %w", method, rawURL, err)
			}
			return nil
		case http.StatusUnauthorized:
			if !refreshed && s.AuthMgr != nil {
				refreshed = true
				if err := s.AuthMgr.Refresh(ctx); err == nil {
					continue
				}
			}
			return apierr.ErrAPI(resp.StatusCode, "authentication required")
		case http.StatusForbidden:
			if method == http.MethodPost && strings.Contains(rawURL, "/sync/exports") {
				return errSyncExportForbidden
			}
			return apierr.ErrAPI(resp.StatusCode, "forbidden")
		case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
			return errSyncEndpointUnsupported
		case http.StatusConflict:
			var conflict struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(body, &conflict) == nil && conflict.Error == "full_sync_required" {
				return errSyncFullRequired
			}
			return apierr.ErrAPI(resp.StatusCode, string(body))
		case http.StatusTooManyRequests, http.StatusServiceUnavailable:
			if attempt < 2 {
				wait := retryAfterDelay(resp.Header.Get("Retry-After"), time.Duration(attempt+1)*time.Second)
				if !sleepContext(ctx, wait) {
					return ctx.Err()
				}
				continue
			}
			return apierr.ErrAPI(resp.StatusCode, "rate limited")
		default:
			return apierr.ErrAPI(resp.StatusCode, fmt.Sprintf("sync API returned HTTP %d", resp.StatusCode))
		}
	}
	return errors.New("sync request exhausted retries")
}

func (s *Syncer) syncURL(path string, query url.Values) string {
	base := strings.TrimRight(s.BaseURL, "/")
	q := url.Values{}
	for k, vals := range query {
		for _, v := range vals {
			q.Add(k, v)
		}
	}
	if len(q) == 0 {
		return base + path
	}
	return base + path + "?" + q.Encode()
}

func (s *Syncer) resolveSameOriginSyncURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "/") {
		return strings.TrimRight(s.BaseURL, "/") + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Path == "" {
		return ""
	}
	baseOrigin, bErr := config.Origin(s.BaseURL)
	reqOrigin, rErr := config.Origin(raw)
	if bErr != nil || rErr != nil || baseOrigin != reqOrigin {
		return ""
	}
	return raw
}

func sortSyncBoxes(boxes []syncBoxJSON) []syncBoxJSON {
	sorted := append([]syncBoxJSON(nil), boxes...)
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
		return sorted[i].ID < sorted[j].ID
	})
	return sorted
}

func phase1BoxLimit(kind string) int {
	switch kind {
	case hey.BoxKindImbox:
		return syncFastPhase1ImboxLimit
	case hey.BoxKindFeed, hey.BoxKindTrail:
		return syncFastPhase1OtherLimit
	default:
		return syncFastPhase1SmallLimit
	}
}

func syncFolderToRecord(f syncFolderJSON) store.FolderRecord {
	return store.FolderRecord{
		ID:        f.ID,
		Name:      f.Name,
		CreatedAt: normalizeSyncTimestamp(f.CreatedAt),
		UpdatedAt: normalizeSyncTimestamp(f.UpdatedAt),
	}
}

func syncClearanceToRecord(c syncClearanceJSON, fallbackAccID int64) store.ClearanceRecord {
	rec := store.ClearanceRecord{
		ID:        c.ID,
		AccountID: c.AccountID,
		CreatedAt: normalizeSyncTimestamp(c.CreatedAt),
	}
	if c.Petitioner != nil {
		if rec.AccountID == 0 {
			rec.AccountID = c.Petitioner.AccountID
		}
		rec.SenderName = c.Petitioner.Name
		rec.SenderEmail = c.Petitioner.EmailAddress
		rec.SenderAvatarURL = c.Petitioner.AvatarURL
		rec.SenderAvatarColor = c.Petitioner.AvatarBackgroundColor
		rec.SenderContactID = c.Petitioner.ID
	}
	if rec.AccountID == 0 {
		rec.AccountID = fallbackAccID
	}
	if c.MostRecentEntry != nil {
		rec.TopicID = c.MostRecentEntry.TopicID
		rec.Subject = c.MostRecentEntry.Subject
		rec.Summary = c.MostRecentEntry.Summary
		if rec.SenderName == "" {
			rec.SenderName = c.MostRecentEntry.AlternativeSenderName
		}
	}
	return rec
}

func syncPostingToRecord(p syncPostingJSON, fallbackBoxID int64, fallbackBoxKind string, fallbackAccID int64) store.PostingRecord {
	accID, boxID, boxKind, kind := p.AccountID, p.BoxID, p.BoxKind, p.Kind
	if accID == 0 {
		accID = fallbackAccID
	}
	if boxID == 0 {
		boxID = fallbackBoxID
	}
	if boxKind == "" {
		boxKind = fallbackBoxKind
	}
	if kind == "" {
		kind = "topic"
	}
	var topicID int64
	if p.TopicID != nil {
		topicID = *p.TopicID
	}
	activeAt := normalizeSyncTimestamp(p.ActiveAt)
	createdAt := normalizeSyncTimestamp(p.CreatedAt)
	if activeAt == "" {
		activeAt = createdAt
	}
	rawBubbleUpAt := p.BubbleUpAt
	bubbleSurprise := p.BubbleUpSurprise
	if p.BubbleUpSchedule != nil {
		if rawBubbleUpAt == "" {
			rawBubbleUpAt = p.BubbleUpSchedule.BubbleUpAt
		}
		bubbleSurprise = bubbleSurprise || p.BubbleUpSchedule.SurpriseMe
	}
	rec := store.PostingRecord{
		ID:               p.ID,
		AccountID:        accID,
		BoxID:            boxID,
		BoxKind:          boxKind,
		TopicID:          topicID,
		Kind:             kind,
		Subject:          p.Name,
		Summary:          p.Summary,
		Seen:             p.Seen,
		Bundled:          p.Bundled,
		BubbledUp:        p.BubbledUp,
		BubbleUpAt:       normalizeSyncTimestamp(rawBubbleUpAt),
		BubbleUpSurprise: bubbleSurprise,
		ActiveAt:         activeAt,
		CreatedAt:        createdAt,
		EntryCount:       max(p.VisibleEntryCount, 1),
		HasAttachments:   p.IncludesAttachments,
		BlockedTrackers:  p.BlockedTrackers,
		AppURL:           p.AppURL,
	}
	rec.AlternativeSenderName = strings.TrimSpace(p.AlternativeSenderName)
	if p.Creator != nil {
		rec.SenderName = p.Creator.Name
		rec.SenderEmail = p.Creator.EmailAddress
		rec.SenderContactID = p.Creator.ID
		rec.SenderAvatarURL = p.Creator.AvatarURL
		rec.SenderAvatarColor = p.Creator.AvatarBackgroundColor
	}
	if rec.SenderName == "" {
		rec.SenderName = rec.AlternativeSenderName
	}
	return rec
}

func convertSyncEntries(topicID, accountID int64, entries []syncEntryJSON) []store.EntryRecord {
	out := make([]store.EntryRecord, 0, len(entries))
	for _, e := range entries {
		tid := e.TopicID
		if tid == 0 {
			tid = topicID
		}
		accID := e.AccountID
		if accID == 0 {
			accID = accountID
		}
		kind := e.Kind
		if kind == "" {
			kind = "message"
		}
		contact := e.Creator
		if contact == nil {
			contact = e.Sender
		}
		rec := store.EntryRecord{
			ID:        e.ID,
			TopicID:   tid,
			AccountID: accID,
			Kind:      kind,
			Subject:   e.Subject,
			BodyHTML:  e.Content,
			CreatedAt: normalizeSyncTimestamp(e.CreatedAt),
			HasBody:   true,
		}
		if e.Content != "" {
			rec.BodyText = htmlutil.ToText(e.Content)
		}
		rec.AlternativeSenderName = strings.TrimSpace(e.AlternativeSenderName)
		if contact != nil {
			if rec.AccountID == 0 {
				rec.AccountID = contact.AccountID
			}
			rec.SenderName = contact.Name
			rec.SenderEmail = contact.EmailAddress
			rec.SenderAvatarURL = contact.AvatarURL
			rec.SenderAvatarColor = contact.AvatarBackgroundColor
		}
		if rec.SenderName == "" {
			rec.SenderName = rec.AlternativeSenderName
		}
		if e.Addressed != nil {
			rec.ToList = formatSyncContacts(e.Addressed.Directly)
			rec.CCList = formatSyncContacts(e.Addressed.Copied)
		}
		out = append(out, rec)
	}
	return out
}

func formatSyncContacts(contacts []syncContactJSON) string {
	if len(contacts) == 0 {
		return ""
	}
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

func collectPhase1TopicIDs(postings []store.PostingRecord, clearances []store.ClearanceRecord) []int64 {
	seen := make(map[int64]bool, min(len(postings)+len(clearances), syncFastPhase1Target))
	out := make([]int64, 0, min(len(postings)+len(clearances), syncFastPhase1Target))
	appendTopic := func(tid int64) bool {
		if tid <= 0 || seen[tid] || len(out) >= syncFastPhase1Target {
			return false
		}
		seen[tid] = true
		out = append(out, tid)
		return true
	}

	// Prioritize hot working-set boxes up to syncFastPhase1Target (~1,000):
	// 1) Initial Imbox hot slice (<= 500)
	// 2) Guaranteed Feedbox (<= 150) + all Screener clearances (never starved by 1,000+ Imbox postings)
	// 3) Remaining Imbox + Later/Aside/Bubblebox working set
	// 4) Overflow (additional Feedbox, Trailbox, folders)
	imboxAdded := 0
	for _, p := range postings {
		if p.Kind != "bundle" && p.BoxKind == "imbox" {
			if appendTopic(p.TopicID) {
				imboxAdded++
				if imboxAdded >= syncFastPhase1ImboxLimit {
					break
				}
			}
		}
	}
	feedAdded := 0
	for _, p := range postings {
		if p.Kind != "bundle" && p.BoxKind == "feedbox" {
			if appendTopic(p.TopicID) {
				feedAdded++
				if feedAdded >= syncFastPhase1OtherLimit {
					break
				}
			}
		}
	}
	for _, c := range clearances {
		appendTopic(c.TopicID)
	}
	for _, p := range postings {
		if p.Kind != "bundle" && (p.BoxKind == "imbox" || p.BoxKind == "laterbox" || p.BoxKind == "asidebox" || p.BoxKind == "bubblebox") {
			appendTopic(p.TopicID)
		}
	}
	for _, p := range postings {
		if p.Kind != "bundle" {
			appendTopic(p.TopicID)
		}
	}
	return out
}

func dedupePositiveIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	out := make([]int64, 0, len(ids))
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func normalizeSyncTimestamp(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return raw
}

func retryAfterDelay(header string, fallback time.Duration) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(header)); err == nil && secs > 0 {
		return min(time.Duration(secs)*time.Second, 15*time.Second)
	}
	return fallback
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func unlockSyncFile(fl interface{ Unlock() error }) {
	if fl != nil {
		_ = fl.Unlock()
	}
}
