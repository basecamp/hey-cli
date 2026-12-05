package store

import "errors"

// CurrentSchemaVersion is the numeric SQLite schema version supported by this build.
const CurrentSchemaVersion = 3

// SchemaVersion is the string form stored in meta.schema_version.
const SchemaVersion = "3"

// ErrIdentityMismatch is returned when opening or syncing a store whose bound
// (origin, user_id) differs from the active identity, or when an existing
// populated database has no identity binding.
var ErrIdentityMismatch = errors.New("local mail store belongs to a different user or server")

// ErrSchemaVersionTooNew is returned when mail.db was created by a newer CLI
// schema version than this binary supports.
var ErrSchemaVersionTooNew = errors.New("mail database schema version is newer than supported")

// BoxRecord represents a row in the boxes table.
type BoxRecord struct {
	ID                 int64
	AccountID          int64
	Kind               string
	Name               string
	NextHistoryURL     string
	NextIncrementalURL string
	FeedSince          string
	FeedVersion        string
	SyncGen            int64
	FullySynced        bool
	SyncedAt           string
}

// ContactRecord represents a row in the contacts table.
type ContactRecord struct {
	ID                    int64
	AccountID             int64
	Name                  string
	EmailAddress          string
	AvatarURL             string
	AvatarBackgroundColor string
	Initials              string
	AvatarPath            string
	AvatarFetchedAt       string
	UpdatedAt             string
}

// PostingRecord represents a row in the postings table.
type PostingRecord struct {
	ID                    int64
	AccountID             int64
	BoxID                 int64
	BoxKind               string
	TopicID               int64
	Kind                  string
	Subject               string
	Summary               string
	SenderName            string
	SenderEmail           string
	SenderContactID       int64
	SenderAvatarURL       string
	SenderAvatarColor     string
	SenderAvatarPath      string
	AlternativeSenderName string
	AppBundleURL          string
	PostingJSON           string
	Seen                  bool
	BubbledUp             bool
	Muted                 bool
	BoxGroupID            int64
	ActiveAt              string
	CreatedAt             string
	UpdatedAt             string
	EntryCount            int
	HasAttachments        bool
	BlockedTrackers       bool
	AppURL                string
	Hydrated              bool
}

// EntryRecord represents a row in the entries table.
type EntryRecord struct {
	ID                    int64
	TopicID               int64
	AccountID             int64
	Kind                  string
	SenderName            string
	SenderEmail           string
	SenderContactID       int64
	SenderAvatarURL       string
	SenderAvatarColor     string
	SenderAvatarPath      string
	AlternativeSenderName string
	ToList                string
	CCList                string
	BCCList               string
	Subject               string
	Summary               string
	AppURL                string
	ScreenedIn            *bool
	BodyState             string
	CreatorJSON           string
	SenderJSON            string
	RecipientsJSON        string
	ReceivedViaJSON       string
	BodyHTML              string
	BodyText              string
	CreatedAt             string
	UpdatedAt             string
	HasBody               bool
	HasFullMeta           bool
}

// TopicSyncRecord records authoritative local completion state for a topic
// independently of whether individual entry rows carry cached bodies.
type TopicSyncRecord struct {
	TopicID            int64
	AccountID          int64
	IndexComplete      bool
	BodiesComplete     bool
	RecipientsComplete bool
	FullMetaComplete   bool
	UpdatedAt          string
}

// ClearanceRecord represents a row in the clearances table.
type ClearanceRecord struct {
	ID                int64
	AccountID         int64
	TopicID           int64
	SenderName        string
	SenderEmail       string
	SenderContactID   int64
	SenderAvatarURL   string
	SenderAvatarColor string
	SenderAvatarPath  string
	Subject           string
	Summary           string
	CreatedAt         string
}

// BoxPageCommit bundles a synced box page with its durable checkpoint and
// optional membership reconciliation so they commit atomically.
type BoxPageCommit struct {
	BoxID              int64
	Contacts           []ContactRecord
	Postings           []PostingRecord
	NextHistoryURL     string
	NextIncrementalURL string
	FeedSince          string
	FeedVersion        string
	SetFeedCheckpoint  bool
	FullySynced        bool
	SyncGen            int64
	Reconcile          bool
	SyncedAt           string
	FetchStartedAt     string
	IsHistory          bool
}

// FeedBatchCommit bundles a box's incremental feed delta with its durable
// cache checkpoint so they commit atomically.
type FeedBatchCommit struct {
	BoxID           int64
	Contacts        []ContactRecord
	Upserts         []PostingRecord
	Deletes         []int64
	BatchStartSince string
	NextFeedSince   string
	NextFeedVersion string
	SyncedAt        string
}

// SearchQuery describes a local FTS5 + SQL search across postings and entries.
type SearchQuery struct {
	Query       string
	Required    string
	Any         string
	None        string
	ExactPhrase string
	From        string
	To          string
	Subject     string
	Date        string // last_7_days, last_30_days, last_90_days, or 20xx
	In          string // imbox, feed, feedbox, papertrail, trailbox
	AccountID   int64  // 0 means all accounts
	Page        int    // 1-based page number (default 1)
	Limit       int    // results per page (default 25)
}

// SearchMatch represents one matching thread and its summary entries.
type SearchMatch struct {
	PostingID int64
	TopicID   int64
	Subject   string
	UpdatedAt string
	BoxKind   string
	AccountID int64
	Entries   []EntryRecord
}

// Stats summarizes local store counts.
type Stats struct {
	TotalPostings    int
	TotalTopics      int
	HydratedTopics   int
	TotalEntries     int
	UnreadImbox      int
	ScreenerCount    int
	TotalBoxes       int
	BoxesFullySynced int
	FTSRows          int
}
