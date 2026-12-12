package mail

import (
	"time"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/terminal"
)

// Posting is one row of a source: a thread, a bundle or a single entry as HEY lists it.
// The timestamps are the ones HEY served, so whatever shows one decides how it reads —
// formatting a time into a string and parsing it back is how a reader east of UTC ends
// up looking at yesterday's date.
type Posting struct {
	ID int64
	// BoxID is the box this row is in, which HEY serves on every posting. A list can
	// draw rows from several boxes at once — a search, a label, a contact's threads —
	// so the box a thread files out of is the row's own rather than the list's.
	BoxID                 int64
	TopicID               int64
	CreatedAt             time.Time
	Name                  string
	Summary               string
	AlternativeSenderName string
	Seen                  bool
	// IsBundle marks a row that is a bundle of one contact's unseen threads. It comes
	// from the posting's kind — HEY's `bundled` flag means filed *inside* a bundle.
	IsBundle          bool
	BubbledUp         bool
	BubbleScheduled   bool
	Muted             bool
	VisibleEntryCount int32
	Creator           Contact
	Extenzions        []Extenzion
	Folders           []Folder
	Collections       []Collection
}

// Contact is who a posting came from.
type Contact struct {
	ID           int64
	Name         string
	EmailAddress string
}

// Extenzion is the HEY extension — a group address — a posting arrived through.
type Extenzion struct {
	ID   int64
	Name string
}

// Folder is a label a posting is filed under.
type Folder struct {
	ID   int64
	Name string
}

// Collection is a collection a posting's topic belongs to.
type Collection struct {
	ID   int64
	Name string
}

// Postings describes a page of postings HEY answered with, to the client that read it.
func Postings(client *hey.Client, postings []generated.Posting) []Posting {
	described := make([]Posting, 0, len(postings))
	for _, posting := range postings {
		described = append(described, NewPosting(client, posting))
	}
	return described
}

// NewPosting describes one posting HEY answered with. Its text is sanitized here, once,
// so that every row, picker and notice that shows a posting shows it inert. The client is
// the one that read it, whose origin its URLs are resolved against.
func NewPosting(client *hey.Client, posting generated.Posting) Posting {
	return Posting{
		ID:                    posting.Id,
		BoxID:                 posting.BoxId,
		TopicID:               TopicIDOf(client, posting),
		CreatedAt:             posting.CreatedAt,
		Name:                  terminal.SanitizeLine(posting.Name),
		Summary:               terminal.SanitizeLine(posting.Summary),
		AlternativeSenderName: terminal.SanitizeLine(posting.AlternativeSenderName),
		Seen:                  posting.Seen,
		IsBundle:              posting.Kind == "bundle",
		BubbledUp:             posting.BubbledUp,
		BubbleScheduled:       !posting.BubbleUpSchedule.BubbleUpAt.IsZero() || posting.BubbleUpSchedule.SurpriseMe,
		Muted:                 posting.Muted,
		VisibleEntryCount:     posting.VisibleEntryCount,
		Creator:               contactOf(posting.Creator),
		Extenzions:            extenzionsOf(posting.Extenzions),
		Folders:               foldersOf(posting.Folders),
		Collections:           collectionsOf(posting.Collections),
	}
}

func contactOf(contact generated.Contact) Contact {
	return Contact{
		ID:           contact.Id,
		Name:         terminal.SanitizeLine(contact.Name),
		EmailAddress: terminal.SanitizeLine(contact.EmailAddress),
	}
}

func extenzionsOf(extenzions []generated.Extenzion) []Extenzion {
	if len(extenzions) == 0 {
		return nil
	}
	described := make([]Extenzion, len(extenzions))
	for i, extenzion := range extenzions {
		described[i] = Extenzion{ID: extenzion.Id, Name: terminal.SanitizeLine(extenzion.Name)}
	}
	return described
}

func foldersOf(folders []generated.Folder) []Folder {
	if len(folders) == 0 {
		return nil
	}
	described := make([]Folder, len(folders))
	for i, folder := range folders {
		described[i] = Folder{ID: folder.Id, Name: terminal.SanitizeLine(folder.Name)}
	}
	return described
}

func collectionsOf(collections []generated.Collection) []Collection {
	if len(collections) == 0 {
		return nil
	}
	described := make([]Collection, len(collections))
	for i, collection := range collections {
		described[i] = Collection{ID: collection.Id, Name: terminal.SanitizeLine(collection.Name)}
	}
	return described
}

// TopicIDOf resolves the thread a posting opens: its own app_url, or — for a bundle,
// whose app_url is its sender's contact page — its app_bundle_url. HEY points that at a
// topic exactly when the bundle holds one unseen thread (haystack's `bundle_posting`
// route), which is the thread the bundle row opens in the web app. A bundle with several
// unseen threads opens a bundle view of its own, and one with none opens the contact, so
// neither names a topic and both answer zero.
//
// The client resolves each URL, so a thread is read only out of a URL on the origin the
// client talks to, by the SDK's route table, as every hey-sdk resolves one.
func TopicIDOf(client *hey.Client, posting generated.Posting) int64 {
	if id := topicIDIn(client, posting.AppUrl); id != 0 {
		return id
	}
	return topicIDIn(client, posting.AppBundleUrl)
}

// topicIDIn reads the thread out of a posting's URL, which is the only place HEY's
// posting JSON says which topic a posting is: `_posting.jbuilder` serves no topic and no
// topic_id, and the web app follows the URL. A URL that addresses something else — a
// contact page, a bundle view — or that isn't on the client's origin has no topic and
// answers zero.
func topicIDIn(client *hey.Client, appURL string) int64 {
	resolved, err := client.ResolveURL(appURL)
	if err != nil || resolved.Outcome != hey.ResolvedResource || resolved.Resource.Kind != hey.ResourceKindTopic {
		return 0
	}
	id, _ := resolved.Resource.ID("topicId")
	return id
}
