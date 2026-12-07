package synthetic

import (
	"time"

	"github.com/basecamp/hey-cli/internal/store"
)

const (
	// DefaultSeed is the default PRNG seed for deterministic 10k dataset generation.
	DefaultSeed int64 = 20261206
	// DefaultCount is the default number of postings to generate.
	DefaultCount = 10000
	// DefaultBaseURL is the synthetic server origin bound into exported SQLite databases.
	DefaultBaseURL = "https://synthetic.invalid"
	// DefaultUserID is the synthetic user identity ID.
	DefaultUserID int64 = 1
	// DefaultAccountID is the synthetic mail account ID.
	DefaultAccountID int64 = 1
)

// AllowedDomains lists the RFC 2606 reserved domains permitted in synthetic data.
var AllowedDomains = []string{
	"example.com",
	"example.org",
	"example.net",
	"synthetic.invalid",
}

// Config configures synthetic dataset generation and SQLite export.
type Config struct {
	Count               int
	Seed                int64
	AccountID           int64
	UserID              int64
	BaseURL             string
	AvatarsDir          string
	PopulateEntryBodies bool
}

func (c Config) withDefaults() Config {
	if c.Count <= 0 {
		c.Count = DefaultCount
	}
	if c.Seed == 0 {
		c.Seed = DefaultSeed
	}
	if c.AccountID <= 0 {
		c.AccountID = DefaultAccountID
	}
	if c.UserID <= 0 {
		c.UserID = DefaultUserID
	}
	if c.BaseURL == "" {
		c.BaseURL = DefaultBaseURL
	}
	return c
}

// EntryMeta holds deterministic generation metadata for an entry so Dataset
// stays compact in memory while generating exact HTML/text bodies on demand.
type EntryMeta struct {
	Record       store.EntryRecord
	TemplateKind string
	TargetHTML   int
	TargetText   int
	Seed         uint64
	Attachments  []AttachmentSpec
}

// AttachmentSpec describes a synthetic inline/file attachment embedded in an entry.
type AttachmentSpec struct {
	Filename    string
	ContentType string
	ByteSize    int64
	Key         string
}

// ClearanceMeta holds a synthetic Screener clearance plus its petitioner contact.
type ClearanceMeta struct {
	Record     store.ClearanceRecord
	Petitioner store.ContactRecord
	EntryKind  string
}

// Dataset represents a complete deterministic synthetic HEY mailbox.
type Dataset struct {
	Config          Config
	GeneratedAt     time.Time
	WindowStart     time.Time
	WindowEnd       time.Time
	User            store.ContactRecord
	AccountName     string
	Boxes           []store.BoxRecord
	Folders         []store.FolderRecord
	Contacts        []store.ContactRecord
	Clearances      []ClearanceMeta
	Postings        []store.PostingRecord
	PostingFolders  map[int64][]int64
	MutedPostingIDs map[int64]bool
	Entries         []EntryMeta
	Stats           Stats

	// Fast lookup indices built during Generate.
	BoxByID        map[int64]store.BoxRecord
	BoxByKind      map[string]store.BoxRecord
	ContactByID    map[int64]store.ContactRecord
	FolderByID     map[int64]store.FolderRecord
	PostingByID    map[int64]*store.PostingRecord
	PostingByTopic map[int64]*store.PostingRecord
	EntriesByTopic map[int64][]int // indices into Entries slice
}

// Stats summarizes aggregate counts and distributions of a generated or exported dataset.
type Stats struct {
	Seed               int64          `json:"seed"`
	PostingCount       int            `json:"posting_count"`
	TopicCount         int            `json:"topic_count"`
	BundleCount        int            `json:"bundle_count"`
	EntryCount         int            `json:"entry_count"`
	ContactCount       int            `json:"contact_count"`
	DistinctSenders    int            `json:"distinct_senders"`
	TopSenderCount     int            `json:"top_sender_count"`
	TopSenderShare     float64        `json:"top_sender_share"`
	ClearanceCount     int            `json:"clearance_count"`
	FolderCount        int            `json:"folder_count"`
	LabeledPostings    int            `json:"labeled_postings"`
	BoxCounts          map[string]int `json:"box_counts"`
	BoxSeenCounts      map[string]int `json:"box_seen_counts"`
	BoxAttachCounts    map[string]int `json:"box_attach_counts"`
	BoxBubbledCounts   map[string]int `json:"box_bubbled_counts"`
	BoxMutedCounts     map[string]int `json:"box_muted_counts"`
	ThreadSizeBuckets  map[string]int `json:"thread_size_buckets"`
	MaxThreadEntries   int            `json:"max_thread_entries"`
	AvgEntriesPerTopic float64        `json:"avg_entries_per_topic"`
	EntryKindCounts    map[string]int `json:"entry_kind_counts"`
	AvgSubjectChars    float64        `json:"avg_subject_chars"`
	MaxSubjectChars    int            `json:"max_subject_chars"`
	AvgBodyTextBytes   float64        `json:"avg_body_text_bytes"`
	AvgBodyHTMLBytes   float64        `json:"avg_body_html_bytes"`
	MaxBodyHTMLBytes   int            `json:"max_body_html_bytes"`
	RecentMonthRatio   float64        `json:"recent_month_ratio"`
	EarliestActiveAt   string         `json:"earliest_active_at"`
	LatestActiveAt     string         `json:"latest_active_at"`
	GenerateDurationMs int64          `json:"generate_duration_ms"`
	ExportDurationMs   int64          `json:"export_duration_ms,omitempty"`
}
