package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	attachmentfiles "github.com/basecamp/hey-cli/internal/attachments"
	internalfolders "github.com/basecamp/hey-cli/internal/folders"
	"github.com/basecamp/hey-cli/internal/htmlutil"
	"github.com/basecamp/hey-cli/internal/mail"
	"github.com/basecamp/hey-cli/internal/markdown"
	"github.com/basecamp/hey-cli/internal/terminal"
	"github.com/basecamp/hey-cli/internal/threadload"
)

// --- Mail messages ---

const maxConcurrentMessageFetches = 6

type mailRequestKind int

const (
	mailRequestNone mailRequestKind = iota
	mailRequestPostings
	mailRequestTopic
	mailRequestReply
	mailRequestForward
	mailRequestSearch
	mailRequestBundle
	mailRequestSeen
	mailRequestBulkReply
)

type boxesLoadedMsg []mail.Source

type mailSourcesLoadedMsg struct {
	requestID uint64
	sources   []mail.Source
	// screenerCount is what The Screener holds, and screenerStream is the signed stream
	// name to follow to be told when that changes. HEY serves both from the one read.
	screenerCount  int
	screenerStream string
	folderErr      error
	collectionErr  error
}

type postingsLoadedMsg struct {
	requestID  uint64
	boxID      int64
	sourceKind mail.Kind
	nextPage   string
	postings   []mail.Posting
	err        error
}

// postingsAppendedMsg is the page below the one on screen, read because the reader
// scrolled towards the bottom of the list. It has its own lane so it can never be mistaken
// for the read the user is waiting on, and so it lands under the cursor rather than
// carrying it back to the top.
type postingsAppendedMsg struct {
	requestID  uint64
	boxID      int64
	sourceKind mail.Kind
	nextPage   string
	postings   []mail.Posting
	err        error
}

// postingsRefreshedMsg is a box re-read after it changed underneath the reader. It has
// its own lane so it can never be mistaken for a read the user asked for, and so a list
// that is on screen is updated in place rather than replaced.
type postingsRefreshedMsg struct {
	requestID  uint64
	boxID      int64
	sourceKind mail.Kind
	nextPage   string
	postings   []mail.Posting
	err        error
}

type topicLoadedMsg struct {
	requestID   uint64
	boxID       int64
	topicID     int64
	postingID   int64
	title       string
	entries     []mail.Entry
	attachments []messageAttachment
	imageURLs   []string
	// notice says what the read did not get, or is empty; complete is whether it got
	// everything — every entry in the index, every body within the limits.
	notice   string
	complete bool
	err      error
}

type searchResultsLoadedMsg struct {
	requestID uint64
	query     string
	nextPage  int
	postings  []mail.Posting
	err       error
}

// searchResultsAppendedMsg is the page of matches below the ones on screen, read because
// the reader scrolled towards the bottom of the results. Its own lane, like a box's.
type searchResultsAppendedMsg struct {
	requestID uint64
	query     string
	nextPage  int
	postings  []mail.Posting
	err       error
}

// bundleLoadedMsg is the first page of what a bundle row opens: the unseen threads
// inside an unread bundle, or — for a bundle that has been read through — every thread
// with its contact, which is where the web app sends a read bundle. contactID says
// which; zero is the unseen list for postingID's bundle.
type bundleLoadedMsg struct {
	requestID uint64
	boxID     int64
	postingID int64
	contactID int64
	title     string
	nextPage  string
	postings  []mail.Posting
	err       error
}

// bundleAppendedMsg is the page of a bundle's threads below the ones on screen, read
// because the reader scrolled towards the bottom. Its own lane, like a box's.
type bundleAppendedMsg struct {
	requestID uint64
	postingID int64
	contactID int64
	nextPage  string
	postings  []mail.Posting
	err       error
}

// seenLoadedMsg is the first page of the Imbox's Previously Seen threads, read on
// their own route when the reader jumps to the seen screen. The screen is never
// re-read live — the box underneath still refreshes through its own lane, and
// reopening reads the list fresh.
type seenLoadedMsg struct {
	requestID uint64
	nextPage  string
	postings  []mail.Posting
	err       error
}

// seenAppendedMsg is the page of seen threads below the ones on screen, read because
// the reader scrolled towards the bottom. Its own lane, like a box's.
type seenAppendedMsg struct {
	requestID uint64
	nextPage  string
	postings  []mail.Posting
	err       error
}

type attachmentSavedMsg struct {
	topicID      int64
	attachmentID string
	path         string
	err          error
}

type linkOpenedMsg struct {
	topicID int64
	err     error
}

type attachmentOpenedMsg struct {
	topicID      int64
	attachmentID string
	filename     string
	err          error
}

type postingActionEffect int

const (
	postingActionNone postingActionEffect = iota
	postingActionRemove
	postingActionSeen
	postingActionUnseen
	postingActionIgnore
	postingActionStopIgnoring
)

type postingActionDoneMsg struct {
	action          string
	boxID           int64
	sourceKind      mail.Kind
	postingID       int64
	postingIDs      []int64 // every posting a bulk action took, empty for a single-row action
	fromSelection   bool    // the action took the Space selection, which goes once HEY has answered
	effect          postingActionEffect
	destinationKind string // the box kind a move filed into, empty for every other action
	filingSeq       uint64 // which open-thread filing dispatched the move, zero for a list row's
	seen            bool   // the action was taken on the Previously Seen screen
	err             error
}

// postings is every posting the action took: the bulk selection when there was one,
// otherwise the single row.
func (msg postingActionDoneMsg) postings() []int64 {
	if len(msg.postingIDs) > 0 {
		return msg.postingIDs
	}
	return []int64{msg.postingID}
}

// postingSeenMsg reports the mark-seen that opening a thread triggers on its
// own, as the web app does out of band once it has rendered the topic.
type postingSeenMsg struct {
	boxID      int64
	sourceKind mail.Kind
	postingID  int64
	err        error
}

// screenerCountLoadedMsg is the Screener's count read again, and with it the signed
// stream name HEY serves alongside it. Carrying the name is what lets a closed stream be
// opened again: this read is reachable from ctrl+r and from the doorbell, and the read
// that discovers the mail sources is not.
type screenerCountLoadedMsg struct {
	count          int
	screenerStream string
	err            error
}

type folderActionDoneMsg struct {
	action     string
	sourceID   int64
	sourceKind mail.Kind
	created    bool
	err        error
}

type collectionActionDoneMsg struct {
	action     string
	sourceID   int64
	sourceKind mail.Kind
	postingID  int64
	collection mail.Collection
	added      bool
	seen       bool // the action was taken on the Previously Seen screen
	err        error
}

// --- Mail section view ---

type mailLink struct {
	destination string
	startLine   int
	endLine     int
	body        int
	occurrence  int
	key         string
	textRuns    []markdown.LinkTextRun
}

type mailLinkBody struct {
	entry    int
	start    int
	lines    []string
	linkRuns []markdown.LinkTextRun
}

type mailView struct {
	threadFromTrash bool
	trashRestoreID  int64
	vc              *viewContext

	boxes    []mail.Source
	boxIndex int

	postingPaging    listPaging
	postingList      contentList
	topicViewport    viewport.Model
	topicContent     string
	topicLines       []string
	topicID          int64
	threadPosting    mail.Posting // snapshot of the posting the open thread was opened from, zero when it has none
	threadBoxKind    string       // the box kind the open thread files out of, following it as filings move it
	threadFilingSeq  uint64       // dispatch order of open-thread filings, so only the latest records where the thread landed
	topicName        string
	entries          []mail.Entry
	attachments      []messageAttachment
	attachmentCursor int
	imageContent     string
	inlineImages     detailImages
	entryOffsets     []int // line where each message starts in the thread content
	links            []mailLink
	linkBodies       []mailLinkBody
	selectedLink     int
	bodyFind         bodyFind
	followFind       bool // the most recent navigation selected a find result
	selectedLinkKey  string
	inThread         bool
	threadNotice     string // what the open thread's read did not get; stays until the thread is left
	contentHeight    int    // the rows the section has, which the thread's notices and viewport share

	modal                  modal                 // the form or picker over the list, and the only one there can be
	recipients             []recipientSuggestion // HEY's list of who can be written to, read when a composer opens
	recipientsLoading      bool                  // a read of that list is on its way
	cover                  coverPreset           // the session's cover; HEY does not serve one to read
	searchList             contentList
	searchActive           bool
	searchQuery            string
	searchNextPage         int  // the page of matches after the ones on screen, zero at the last
	searchLoadingMore      bool // a page of matches is already on its way
	bundleList             contentList
	bundleActive           bool
	bundlePostingID        int64  // the bundle row the open list belongs to
	bundleContactID        int64  // set when the list is the contact's threads instead of the bundle's unseen
	bundleTitle            string // what the list is, sanitized: "New from X" or "All threads with X"
	bundleNextPage         string // the cursor for the page below, empty at the last
	bundleLoadingMore      bool   // a page of the bundle is already on its way
	seenList               contentList
	seenActive             bool
	seenNextPage           string // the cursor for the page below, empty at the last
	seenLoadingMore        bool   // a page of seen threads is already on its way
	screenerCount          int    // senders waiting in The Screener
	lastBulkReplyID        int64  // delayed delivery currently available for undo
	pendingMutations       int    // writes that must finish before changing the account context
	notice                 string // one-shot confirmation shown above the posting list
	selectionNotice        string // the refusal notice describing the selection, while it is up
	selectionNoticeKey     string // what selectionNotice refused: "e" or "u", or "" for any other key
	requests               requestLane[mailRequestKind]
	sourceRequestID        uint64
	folderDiscoveryErr     string
	collectionDiscoveryErr string

	liveRequestID  uint64 // identifies the only live re-read allowed to update the list
	liveRefreshDue bool   // a re-read is already on its way
	moreRequestID  uint64 // identifies the only page-below read allowed to grow the list
	searchMoreID   uint64 // the same, for the search results
	bundleMoreID   uint64 // the same, for an open bundle's threads
	seenMoreID     uint64 // the same, for the Previously Seen screen
}

func newMailView(vc *viewContext) *mailView {
	view := &mailView{
		vc:            vc,
		topicViewport: viewport.New(viewport.WithWidth(0), viewport.WithHeight(0)),
		searchList:    contentList{hideSeenState: true},
		bundleList:    contentList{hideSeenState: true},
		seenList:      contentList{hideSeenState: true},
		selectedLink:  -1,
	}
	if vc.loadCover != nil {
		view.cover = parseCoverPreset(vc.loadCover())
	}
	return view
}

func (v *mailView) Init() tea.Cmd {
	if len(v.boxes) == 0 {
		return v.requestSources()
	}
	if v.boxIndex < len(v.boxes) {
		return v.requestPostings(v.boxes[v.boxIndex])
	}
	return nil
}

func (v *mailView) Update(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case mailSourcesLoadedMsg:
		if msg.requestID != v.sourceRequestID {
			return nil, true
		}
		v.screenerCount = msg.screenerCount
		sources := msg.sources
		if msg.folderErr != nil {
			v.folderDiscoveryErr = msg.folderErr.Error()
			for _, source := range v.boxes {
				if source.Kind == mail.KindFolder {
					sources = append(sources, source)
				}
			}
		} else {
			v.folderDiscoveryErr = ""
		}
		if msg.collectionErr != nil {
			v.collectionDiscoveryErr = msg.collectionErr.Error()
			for _, source := range v.boxes {
				if source.Kind == mail.KindCollection {
					sources = append(sources, source)
				}
			}
		} else {
			v.collectionDiscoveryErr = ""
		}
		v.updateSourceDiscoveryNotice()
		return v.applySources(sources), true

	case boxesLoadedMsg:
		return v.applySources([]mail.Source(msg)), true

	case screenerCountLoadedMsg:
		if msg.err == nil {
			v.screenerCount = msg.count
		}
		return nil, true

	case postingsLoadedMsg:
		if !v.acceptsPostingsLoaded(msg) {
			return nil, true
		}
		v.requests.finish(msg.requestID)
		if msg.err != nil {
			return func() tea.Msg { return errMsg{msg.err} }, true
		}
		// Only the Imbox separates New for You from Previously Seen and marks
		// unread threads with the dot; every other source is one flat list. The
		// Imbox is also the only box HEY lets you cover.
		isImbox := v.showsImbox()
		v.postingList.hideSeenState = !isImbox
		if isImbox {
			v.postingList.setCover(v.cover)
		} else {
			v.postingList.setCover(coverNone)
		}
		v.postingList.setPostings(msg.postings)
		v.postingPaging.read(postingIDs(msg.postings), msg.nextPage)
		return v.loadMorePostings(), true

	case postingsAppendedMsg:
		if msg.requestID != v.moreRequestID || msg.boxID != v.currentBoxID() || msg.sourceKind != v.currentSourceKind() {
			return nil, true
		}
		v.postingPaging.loading = false
		if msg.err != nil {
			v.noteFailure("Could not load more mail", msg.err)
			return nil, true
		}
		v.postingList.growPostings(msg.postings)
		v.postingPaging.grew(len(msg.postings), msg.nextPage)
		return v.loadMorePostings(), true

	case mailRefreshDueMsg:
		return v.refreshBox(msg.boxID), true

	case postingsRefreshedMsg:
		if msg.requestID != v.liveRequestID || msg.boxID != v.currentBoxID() || msg.sourceKind != v.currentSourceKind() {
			return nil, true
		}
		if msg.err != nil {
			v.noteFailure("Could not refresh mail", msg.err)
			return nil, true
		}
		v.postingList.refreshHead(msg.postings, v.postingPaging.headIDs)
		v.postingPaging.refreshed(postingIDs(msg.postings), msg.nextPage)
		v.settleSelectionNotice()
		return nil, true

	case searchResultsLoadedMsg:
		if cmd, ok := v.requests.settle(newRequestResult(msg.requestID, msg.err)); !ok {
			return cmd, true
		}
		v.searchActive = true
		v.searchQuery = msg.query
		v.searchNextPage = msg.nextPage
		v.searchLoadingMore = false
		v.searchList.setPostings(msg.postings)
		return v.loadMoreSearchResults(), true

	case searchResultsAppendedMsg:
		if msg.requestID != v.searchMoreID || !v.searchActive || msg.query != v.searchQuery {
			return nil, true
		}
		v.searchLoadingMore = false
		if msg.err != nil {
			v.noteFailure("Could not load more results", msg.err)
			return nil, true
		}
		v.searchList.growPostings(msg.postings)
		if len(msg.postings) == 0 {
			v.searchNextPage = 0
		} else {
			v.searchNextPage = msg.nextPage
		}
		return v.loadMoreSearchResults(), true

	case bundleLoadedMsg:
		if msg.boxID != v.currentBoxID() {
			return nil, true
		}
		if cmd, ok := v.requests.settle(newRequestResult(msg.requestID, msg.err)); !ok {
			return cmd, true
		}
		v.bundleActive = true
		v.bundlePostingID = msg.postingID
		v.bundleContactID = msg.contactID
		v.bundleTitle = msg.title
		v.bundleNextPage = msg.nextPage
		v.bundleLoadingMore = false
		v.bundleList.setPostings(msg.postings)
		return v.loadMoreBundlePostings(), true

	case bundleAppendedMsg:
		if msg.requestID != v.bundleMoreID || !v.bundleActive || msg.postingID != v.bundlePostingID || msg.contactID != v.bundleContactID {
			return nil, true
		}
		v.bundleLoadingMore = false
		if msg.err != nil {
			v.noteFailure("Could not load more mail", msg.err)
			return nil, true
		}
		v.bundleList.growPostings(msg.postings)
		if len(msg.postings) == 0 {
			v.bundleNextPage = ""
		} else {
			v.bundleNextPage = msg.nextPage
		}
		return v.loadMoreBundlePostings(), true

	case seenLoadedMsg:
		if cmd, ok := v.requests.settle(newRequestResult(msg.requestID, msg.err)); !ok {
			return cmd, true
		}
		if !v.seenActive {
			return nil, true
		}
		v.seenNextPage = msg.nextPage
		v.seenLoadingMore = false
		v.seenList.setPostings(msg.postings)
		return v.loadMoreSeenPostings(), true

	case seenAppendedMsg:
		if msg.requestID != v.seenMoreID || !v.seenActive {
			return nil, true
		}
		v.seenLoadingMore = false
		if msg.err != nil {
			v.noteFailure("Could not load more mail", msg.err)
			return nil, true
		}
		v.seenList.growPostings(msg.postings)
		if len(msg.postings) == 0 {
			v.seenNextPage = ""
		} else {
			v.seenNextPage = msg.nextPage
		}
		return v.loadMoreSeenPostings(), true

	case topicLoadedMsg:
		// A zero box identifies a topic opened directly rather than selected from
		// the current list. It remains valid while sources load or another section
		// is on screen.
		if msg.boxID != 0 && msg.boxID != v.currentBoxID() {
			return nil, true
		}
		if cmd, ok := v.requests.settle(newRequestResult(msg.requestID, msg.err)); !ok {
			return cmd, true
		}
		v.bodyFind = bodyFind{}
		v.followFind = false
		v.inThread = true
		v.topicID = msg.topicID
		// The posting the thread was opened from, snapshotted rather than looked up
		// again later: the automatic mark-seen and the live refresh can resort the
		// row, slide it under the cover, or drop it off the head page while the
		// thread stays on screen.
		v.threadPosting = mail.Posting{ID: msg.postingID, TopicID: msg.topicID}
		if opened := v.openedPosting(msg.postingID); opened != nil {
			v.threadPosting = *opened
		}
		v.threadFromTrash = msg.postingID != 0 && v.currentSourceKind() == mail.KindTrash && !v.searchActive && !v.bundleActive && !v.seenActive
		v.threadBoxKind = v.postingBoxKind(v.threadPosting)
		v.topicName = msg.title
		v.entries = msg.entries
		v.attachments = msg.attachments
		v.attachmentCursor = 0
		v.threadNotice = msg.notice
		v.selectedLink = -1
		v.selectedLinkKey = ""
		v.fitThreadViewport()
		v.imageContent = ""
		v.rebuildTopicContent()
		v.showLatestEntry()
		// A thread read only in part is not marked seen by being opened: the reader has
		// not had all of it, and seen would slide it under the Imbox's cover. The seen
		// key is there for a thread they are done with anyway.
		images := v.inlineImages.start(v.vc, msg.imageURLs)
		if msg.complete {
			return tea.Batch(images, v.markPostingSeen(msg.boxID, msg.postingID)), true
		}
		return images, true

	case detailImagesLoadedMsg:
		if !v.inlineImages.accept(msg) || !v.inThread {
			return nil, true
		}
		content, uploads := renderDetailImages(v.vc, msg.images)
		if content != "" {
			v.imageContent = content
			v.topicContent += content
			// The image block starts with a newline. Only append its lines so a
			// selected text link keeps its highlight and the viewport stays put.
			v.topicLines = append(v.topicLines, strings.Split(content, "\n")[1:]...)
			v.topicViewport.SetContentLines(v.bodyFind.highlight(v.topicLines))
		}
		return uploads, true

	case replyContextLoadedMsg:
		if msg.boxID != v.currentBoxID() {
			return nil, true
		}
		if cmd, ok := v.requests.settle(newRequestResult(msg.requestID, msg.err)); !ok {
			return cmd, true
		}
		return v.openComposeForm(newReplyForm(msg, v.vc.styles)), true

	case forwardContextLoadedMsg:
		if msg.boxID != v.currentBoxID() {
			return nil, true
		}
		if cmd, ok := v.requests.settle(newRequestResult(msg.requestID, msg.err)); !ok {
			return cmd, true
		}
		return v.openComposeForm(newForwardForm(msg, v.vc.styles)), true

	case bulkReplyDraftLoadedMsg:
		if !v.requests.accepts(newRequestResult(msg.requestID, msg.err)) || msg.boxID != v.currentBoxID() || msg.seen != v.seenActive {
			return nil, true
		}
		v.requests.finish(msg.requestID)
		if msg.err != nil {
			v.noteFailure("Could not preview bulk reply", msg.err)
			return nil, true
		}
		if msg.draft == nil || len(msg.draft.Entries) == 0 {
			return notify("No replyable threads found; nothing was sent"), true
		}
		form := newBulkReplyForm(msg.postingIDs, msg.draft, msg.seen, v.vc.styles)
		v.openModal(form)
		return form.init(), true

	case bulkReplySentMsg:
		form := modalOf[*bulkReplyForm](v)
		if form == nil {
			return nil, true
		}
		if msg.err != nil {
			form.sending = false
			form.status = errorNotice("Send failed", msg.err)
			form.isError = true
			return nil, true
		}
		if msg.delivery == nil {
			form.sending = false
			form.status = "Send failed: HEY returned no delivery"
			form.isError = true
			return nil, true
		}
		v.modal = nil
		if msg.seen {
			v.seenList.clearSelected()
		} else {
			v.postingList.clearSelected()
		}
		count := int(msg.delivery.EntriesCount)
		sent := fmt.Sprintf("%d bulk %s sent", count, replyNoun(count))
		v.lastBulkReplyID = 0
		if msg.delivery.Delayed {
			sent = fmt.Sprintf("%d bulk %s queued with undo available", count, replyNoun(count))
			// The undo stands in the help bar for as long as it is available, so the
			// toast can say so and go.
			if msg.delivery.Id > 0 {
				v.lastBulkReplyID = msg.delivery.Id
				sent += " — press ctrl+u to undo"
			}
		}
		if msg.skipped > 0 {
			sent += fmt.Sprintf("; %d skipped", msg.skipped)
		}
		return notify(sent), true

	case bulkReplyUndoneMsg:
		v.finishMutation()
		if msg.id != v.lastBulkReplyID {
			return nil, true
		}
		if msg.err != nil {
			v.noteFailure("Could not undo bulk reply", msg.err)
			return nil, true
		}
		v.lastBulkReplyID = 0
		return notify("Bulk reply recalled"), true

	case snippetsLoadedMsg:
		form := modalOf[*composeForm](v)
		if form == nil || form != msg.form || form.snippetRequestID != msg.requestID {
			return nil, true
		}
		if msg.err == nil {
			form.availableSnippets = msg.snippets
			form.snippetsLoaded = true
		}
		if form.snippetPicker != nil {
			form.snippetPicker.loaded(msg.snippets, msg.err)
		}
		return nil, true

	case recipientsLoadedMsg:
		v.settleRecipients(msg)
		return nil, true

	case draftSavedMsg:
		form := modalOf[*composeForm](v)
		if form == nil || form != msg.form {
			return nil, true
		}
		if msg.err != nil {
			form.sending = false
			form.setStatus(errorNotice("Could not save the draft", msg.err), true)
			return nil, true
		}
		v.modal = nil
		return notify("Draft saved"), true

	case composeSentMsg:
		form := modalOf[*composeForm](v)
		if form == nil {
			return nil, true
		}
		// HEY kept the message as a draft instead of sending it: the composer closes, as
		// it would have — sending it again from here would only make another draft. The
		// toast, half the screen wide, says it was not sent and which draft holds it —
		// the notice row can be crowded off a short thread's screen — and the notice row
		// adds why.
		var refused *mail.NotDeliveredError
		if errors.As(msg.err, &refused) {
			v.modal = nil
			v.noteFailure("Not sent", refused)
			toast := fmt.Sprintf("Not sent — saved as draft %d", refused.DraftID)
			return func() tea.Msg { return notifyMsg{text: toast, kind: toastError} }, true
		}
		if msg.err != nil {
			form.sending = false
			form.setStatus(errorNotice("Send failed", msg.err), true)
			return nil, true
		}
		v.modal = nil
		// A reply or a forward finishes with the thread it was written from, the way
		// the web app sends you back to the box: the reader lands on the list they
		// opened the thread from — the Imbox, a search, a bundle — ready for the next.
		if v.inThread && form.topicID != 0 && form.topicID == v.topicID {
			v.ExitThread()
		}
		return notify(msg.label), true

	case attachmentSavedMsg:
		if !v.currentAttachmentAction(msg.topicID, msg.attachmentID) {
			return nil, true
		}
		if msg.err != nil {
			saveErr := apierr.AsError(msg.err)
			if saveErr.Code == "usage" && strings.HasPrefix(saveErr.Message, "destination already exists:") {
				return notify("Attachment already exists: " + msg.path), true
			}
			v.noteFailure("Could not save attachment", msg.err)
			return nil, true
		}
		return notify("Saved attachment to " + msg.path), true

	case linkOpenedMsg:
		if msg.topicID != v.topicID || !v.inThread {
			return nil, true
		}
		if msg.err != nil {
			v.notice = terminal.SanitizeLine("Could not open link: " + msg.err.Error())
			v.fitThreadViewport()
			v.revealLink()
		}
		return nil, true

	case attachmentOpenedMsg:
		if !v.currentAttachmentAction(msg.topicID, msg.attachmentID) {
			return nil, true
		}
		if msg.err != nil {
			v.noteFailure("Could not open attachment", msg.err)
			return nil, true
		}
		return notify("Opened attachment " + msg.filename), true

	case trashRestoredMsg:
		return v.trashRestored(msg), true

	case postingActionDoneMsg:
		v.finishMutation()
		// A move of the open thread leaves it on screen in its new box, so later
		// filing keys measure against where it landed, not where it was opened —
		// and only the latest dispatched filing gets to say where that is.
		if msg.err == nil && v.inThread && msg.postingID == v.threadPosting.ID &&
			msg.destinationKind != "" && msg.filingSeq == v.threadFilingSeq {
			v.threadBoxKind = msg.destinationKind
		}
		if msg.seen {
			return v.applySeenPostingAction(msg), true
		}
		if msg.boxID != v.currentBoxID() || (msg.sourceKind != "" && msg.sourceKind != v.currentSourceKind()) {
			return nil, true
		}
		if msg.err != nil {
			return func() tea.Msg { return errMsg{msg.err} }, true
		}
		done := notify(msg.action)
		for _, postingID := range msg.postings() {
			idx := v.postingIndex(postingID)
			if idx >= 0 {
				switch msg.effect {
				case postingActionNone:
				case postingActionRemove:
					v.removePostingAt(idx)
				case postingActionSeen:
					v.postingList.markSeen(idx)
				case postingActionUnseen:
					v.postingList.markUnseen(idx)
				case postingActionIgnore:
					v.postingList.postings[idx].Muted = true
				case postingActionStopIgnoring:
					v.postingList.postings[idx].Muted = false
				}
			}
			if msg.effect == postingActionRemove {
				v.removeFromOverlaidLists(postingID)
			}
		}
		if msg.fromSelection {
			v.postingList.deselect(msg.postings())
			v.settleSelectionNotice()
		}
		// The open thread can file back into the box on screen — out and back while
		// it stays open — and its row was removed when it first filed away, so the
		// list re-reads its head to hold what the server now does.
		if msg.destinationKind != "" && msg.destinationKind == v.actionBoxKind() && v.postingIndex(msg.postingID) < 0 {
			return tea.Batch(done, v.refreshBox(msg.boxID)), true
		}
		if v.requests.kind == mailRequestPostings {
			if source := v.currentSource(); source != nil {
				return tea.Batch(done, v.requestPostings(*source)), true
			}
		}
		// A thread leaving the list can uncover the bottom of it, so what is below comes up
		// to fill the gap rather than leaving a short list with more waiting behind it.
		return tea.Batch(done, v.loadMorePostings()), true

	case postingSeenMsg:
		v.finishMutation()
		if msg.err != nil {
			v.noteFailure("Could not mark thread as seen", msg.err)
			return nil, true
		}
		// The snapshot the open thread files on was taken before this landed, so it
		// still reports the thread unseen — which is what u measures against.
		if msg.postingID == v.threadPosting.ID {
			v.threadPosting.Seen = true
		}
		if msg.boxID == v.currentBoxID() && msg.sourceKind == v.currentSourceKind() {
			if idx := v.postingIndex(msg.postingID); idx >= 0 {
				v.postingList.markSeen(idx)
			}
		}
		return nil, true

	case folderActionDoneMsg:
		v.finishMutation()
		if msg.err != nil {
			if msg.sourceID == v.currentBoxID() && msg.sourceKind == v.currentSourceKind() {
				v.noteFailure("Could not update labels", msg.err)
			}
			return nil, true
		}
		var done tea.Cmd
		if msg.sourceID == v.currentBoxID() && msg.sourceKind == v.currentSourceKind() {
			done = notify(msg.action)
		}
		if msg.created {
			return tea.Batch(done, v.requestSources()), true
		}
		if source := v.currentSource(); source != nil && msg.sourceID == source.ID && msg.sourceKind == source.Kind {
			return tea.Batch(done, v.requestPostings(*source)), true
		}
		return done, true

	case collectionActionDoneMsg:
		v.finishMutation()
		if msg.seen {
			if !v.seenActive {
				return nil, true
			}
			if msg.err != nil {
				v.notice = terminal.SanitizeLine(errorNotice("Could not update collections", msg.err))
				return nil, true
			}
			if index := postingIndexIn(v.seenList.postings, msg.postingID); index >= 0 {
				updatePostingCollection(&v.seenList, index, msg.collection, msg.added)
			}
			return notify(msg.action), true
		}
		if msg.sourceID != v.currentBoxID() || msg.sourceKind != v.currentSourceKind() {
			return nil, true
		}
		if msg.err != nil {
			v.notice = terminal.SanitizeLine(errorNotice("Could not update collections", msg.err))
			return nil, true
		}
		done := notify(msg.action)
		if index := v.postingIndex(msg.postingID); index >= 0 {
			updatePostingCollection(&v.postingList, index, msg.collection, msg.added)
			if !msg.added && msg.sourceKind == mail.KindCollection && msg.collection.ID == msg.sourceID {
				v.removePostingAt(index)
			}
		}
		if msg.sourceKind == mail.KindCollection && msg.collection.ID == msg.sourceID {
			if source := v.currentSource(); source != nil {
				return tea.Batch(done, v.requestPostings(*source)), true
			}
		}
		return done, true
	}

	// Cursor blinks and other component messages go to the open modal. A form owns
	// the message while it is open, whether or not it yields a cmd; a picker has no
	// use for one and leaves it to whatever is on screen behind it.
	if v.modal != nil {
		if cmd, taken := v.modal.handleMsg(msg); taken {
			return cmd, true
		}
	}

	// Pass through to the find prompt or viewport if in thread.
	if v.inThread && v.bodyFind.editing {
		return v.bodyFind.update(msg), true
	}
	if v.inThread {
		var cmd tea.Cmd
		v.topicViewport, cmd = v.topicViewport.Update(msg)
		return cmd, cmd != nil
	}

	return nil, false
}

func (v *mailView) View() string {
	if v.modal != nil {
		return v.modal.draw(v)
	}
	if v.inThread {
		v.fitThreadViewport()
		var lines []string
		for _, notice := range v.threadNotices() {
			lines = append(lines, v.vc.styles.title.Render(notice))
		}
		return strings.Join(append(lines, v.topicViewport.View()), "\n")
	}
	if v.searchActive {
		if v.notice != "" {
			return v.vc.styles.title.Render(v.notice) + "\n" + v.searchList.view()
		}
		return v.searchList.view()
	}
	if v.bundleActive {
		view := v.bundleList.view()
		if len(v.bundleList.postings) == 0 {
			// A contact with no threads is HEY's own empty case; an unseen list
			// answering none means the bundle was read since its row was drawn.
			if v.bundleContactID != 0 {
				view = styleMuted.Render("  No emails with this contact.")
			} else {
				view = styleMuted.Render("  Nothing unseen here any more — reload the box to catch it up.")
			}
		}
		if v.notice != "" {
			return v.vc.styles.title.Render(v.notice) + "\n" + view
		}
		return view
	}
	if v.seenActive {
		view := v.seenList.view()
		if len(v.seenList.postings) == 0 && !v.requests.loading {
			view = styleMuted.Render("  Nothing has been seen yet.")
		}
		if v.notice != "" {
			return v.vc.styles.title.Render(v.notice) + "\n" + view
		}
		return view
	}
	return v.listView()
}

// listView is the posting list and whatever stands above it, which is what an overlay
// modal draws itself over.
func (v *mailView) listView() string {
	return v.listHeader() + v.postingList.view()
}

// openModal puts a form or a picker over the list, sized to the screen it opens on.
func (v *mailView) openModal(open modal) {
	v.modal = open
	open.resize(v.vc.width, v.vc.height)
}

// listHeader carries the one-shot notice and The Screener's standing invitation above
// the posting list. Connection status belongs to the app header, where every section
// can see it.
func (v *mailView) listHeader() string {
	var lines []string
	if v.notice != "" {
		lines = append(lines, v.vc.styles.title.Render(v.notice))
	}
	if hint := v.screenerHint(); hint != "" {
		lines = append(lines, centerText(v.vc.styles.pill.Render(hint), v.vc.width), "")
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

func (v *mailView) screenerHint() string {
	if v.screenerCount <= 0 {
		return ""
	}
	return fmt.Sprintf("Screen %d %s · ctrl+s", v.screenerCount, firstTimeSenderNoun(v.screenerCount))
}

func firstTimeSenderNoun(count int) string {
	if count == 1 {
		return "first-time sender"
	}
	return "first-time senders"
}

func (v *mailView) updateSourceDiscoveryNotice() {
	switch {
	case v.folderDiscoveryErr != "" && v.collectionDiscoveryErr != "":
		v.notice = "Could not load labels or collections — press b or n to retry"
	case v.folderDiscoveryErr != "":
		v.notice = "Could not load labels — press b to retry"
	case v.collectionDiscoveryErr != "":
		v.notice = "Could not load collections — press n to retry"
	case v.notice == "Retrying labels…" || v.notice == "Retrying collections…":
		v.notice = ""
	}
}

// CapturingInput reports whether a form or picker is open and wants every key.
func (v *mailView) CapturingInput() bool {
	return v.modal != nil || (v.inThread && v.bodyFind.editing)
}

func (v *mailView) AccountSwitchBlocked() bool {
	return v.pendingMutations > 0
}

func (v *mailView) HelpBindings() []helpBinding {
	if v.inThread && v.bodyFind.editing {
		return v.bodyFind.helpBindings()
	}
	if v.modal != nil {
		return v.modal.helpBindings()
	}
	if v.inThread {
		bindings := append(v.bodyFind.helpBindings(), helpBinding{"r", "reply"}, helpBinding{"f", "forward"})
		if v.fileablePosting() != nil {
			folderBinding := helpBinding{"b", "labels"}
			if v.folderDiscoveryErr != "" {
				folderBinding = helpBinding{"b", "retry labels"}
			}
			bindings = append(bindings,
				helpBinding{"v", "move"},
				folderBinding,
				helpBinding{"u", "unseen"},
				helpBinding{"i", "imbox"},
				helpBinding{"l", "reply later"},
				helpBinding{"a", "set aside"},
				helpBinding{"d", "feed"},
				helpBinding{"p", "paper trail"},
				helpBinding{"t", "trash"},
			)
		}
		if v.ClaimsLinkNavigation() {
			bindings = append(bindings, helpBinding{"tab/shift+tab", "next/previous link"})
		}
		if len(v.entries) > 1 {
			bindings = append(bindings, helpBinding{"j/k", "next/previous message"})
		}
		if len(v.attachments) > 0 {
			bindings = append(bindings,
				helpBinding{"[", "previous attachment"},
				helpBinding{"]", "next attachment"},
				helpBinding{"s", "save attachment"},
			)
			// A selected link has Enter, and the footer above says so.
			if !v.LinkSelectionActive() {
				bindings = append(bindings, helpBinding{"enter", "open attachment"})
			}
		}
		return v.trashHelp(bindings)
	}
	if v.searchActive {
		return []helpBinding{{"enter", "open"}, {"/", "new search"}}
	}
	if v.bundleActive {
		return []helpBinding{{"enter", "open"}, {"esc", "back"}}
	}
	if selected := len(v.actionList().selectedIDs()); selected > 0 {
		return v.selectionHelpBindings(selected)
	}
	if v.seenActive {
		ignoreBinding := helpBinding{"-", "ignore"}
		if selected := v.seenList.selectedPosting(); selected != nil && selected.Muted {
			ignoreBinding = helpBinding{"+", "stop ignoring"}
		}
		bindings := []helpBinding{
			{"enter", "open"},
			{"space/x", "select"},
			{"ctrl+b", "bulk reply"},
			{"r", "reply"},
			{"f", "forward"},
			{"v", "move"},
			{"b", "labels"},
			{"n", "collections"},
			{"u", "unseen"},
			{"l", "reply later"},
			{"a", "set aside"},
			{"d", "feed"},
			{"p", "paper trail"},
		}
		if v.trashOffered() {
			bindings = append(bindings, helpBinding{"t", "trash"})
		}
		bindings = append(bindings, helpBinding{"!", "spam"}, ignoreBinding)
		if v.lastBulkReplyID != 0 {
			bindings = append(bindings, helpBinding{"ctrl+u", "undo bulk reply"})
		}
		return modifiersLast(v.trashHelp(bindings))
	}
	ignoreBinding := helpBinding{"-", "ignore"}
	if selected := v.postingList.selectedPosting(); selected != nil && selected.Muted {
		ignoreBinding = helpBinding{"+", "stop ignoring"}
	}
	folderBinding := helpBinding{"b", "labels"}
	if v.folderDiscoveryErr != "" {
		folderBinding = helpBinding{"b", "retry labels"}
	}
	collectionBinding := helpBinding{"n", "collections"}
	if v.collectionDiscoveryErr != "" {
		collectionBinding = helpBinding{"n", "retry collections"}
	}
	bindings := []helpBinding{
		{"/", "search"},
		{"ctrl+s", "screener"},
		{"c", "compose"},
		{"space/x", "select"},
		{"ctrl+b", "bulk reply"},
		{"r", "reply"},
		{"f", "forward"},
		{"v", "move"},
		folderBinding,
		collectionBinding,
		{"e", "seen"},
		{"u", "unseen"},
		{"i", "imbox"},
		{"l", "reply later"},
		{"a", "set aside"},
		{"d", "feed"},
	}
	bindings = append(bindings, helpBinding{"p", "paper trail"})
	if v.trashOffered() {
		bindings = append(bindings, helpBinding{"t", "trash"})
	}
	bindings = append(bindings,
		helpBinding{"!", "spam"},
		ignoreBinding,
		helpBinding{"ctrl+r", "reload"},
	)
	if v.postingList.cover != coverNone {
		peek := helpBinding{"z", "peek under cover"}
		if v.postingList.coverPeeked {
			peek = helpBinding{"z", "cover"}
		}
		bindings = append(bindings, peek)
	}
	if v.showsImbox() {
		bindings = append(bindings, helpBinding{"ctrl+v", "cover art"})
	}
	if v.lastBulkReplyID != 0 {
		bindings = append(bindings, helpBinding{"ctrl+u", "undo bulk reply"})
	}
	return modifiersLast(v.trashHelp(bindings))
}

func (v *mailView) SubnavItems() ([]navItem, int, string, bool) {
	if v.searchActive || v.searchOpen() {
		label := "Search"
		if v.searchQuery != "" {
			label = "Search: " + v.searchQuery
		}
		if v.searchLoadingMore {
			label += " · loading more…"
		}
		return nil, 0, label, true
	}
	if v.bundleActive {
		label := v.bundleTitle
		if v.bundleLoadingMore {
			label += " · loading more…"
		}
		return nil, 0, label, true
	}
	// The seen screen keeps the box row — its threads are the Imbox's, the number keys
	// still work, and esc lands on the tab that stays highlighted — under its own label.
	label := "Mail"
	if v.seenActive {
		label = "Previously Seen"
		if v.seenLoadingMore {
			label += " · loading more…"
		}
	} else if v.boxIndex >= 0 && v.boxIndex < len(v.boxes) {
		label = terminal.SanitizeLine(v.boxes[v.boxIndex].Name)
		if v.postingPaging.loading {
			label += " · loading more…"
		}
	}

	// Labels and Collections each use one tab whose modal chooses the source.
	tabIndexes := v.tabBoxIndexes()
	boxes := make([]mail.Source, len(tabIndexes))
	selected := 0
	for i, boxIndex := range tabIndexes {
		boxes[i] = v.boxes[boxIndex]
		if boxIndex == v.boxIndex {
			selected = i
		}
	}
	items := boxNavItems(boxes)
	// The screen is the Imbox's, so its tab arrives with the boxes rather than
	// standing alone while they load.
	if v.imboxSource() != nil {
		items = append(items, navItem{shortcut: "9", label: "Previously Seen"})
		if v.seenActive {
			selected = len(items) - 1
		}
	}
	if v.hasLabels() {
		items = append(items, navItem{shortcut: "L", label: "Labels"})
		if v.currentSourceKind() == mail.KindFolder {
			selected = len(items) - 1
		}
	}
	if v.hasCollections() {
		items = append(items, navItem{shortcut: "K", label: "Collections"})
		if v.currentSourceKind() == mail.KindCollection {
			selected = len(items) - 1
		}
	}
	if v.trashIndex() >= 0 {
		items = append(items, navItem{shortcut: "0", label: "Trash"})
		if v.currentSourceKind() == mail.KindTrash && !v.seenActive {
			selected = len(items) - 1
		}
	}
	return items, selected, label, true
}

// tabBoxIndexes returns the sources shown as their own tabs.
func (v *mailView) tabBoxIndexes() []int {
	indexes := make([]int, 0, len(v.boxes))
	for i, source := range v.boxes {
		if source.Kind == mail.KindBox {
			indexes = append(indexes, i)
		}
	}
	return indexes
}

func (v *mailView) hasLabels() bool {
	return v.hasSourceKind(mail.KindFolder)
}

func (v *mailView) hasCollections() bool {
	return v.hasSourceKind(mail.KindCollection)
}

func (v *mailView) hasSourceKind(kind mail.Kind) bool {
	for _, source := range v.boxes {
		if source.Kind == kind {
			return true
		}
	}
	return false
}

// searchOpen reports whether the search form is up, which is what puts the subnav on
// the search rather than on a box.
func (v *mailView) searchOpen() bool {
	return modalOf[*mailSearchForm](v) != nil
}

func (v *mailView) openLabels() {
	v.openModal(newLabelPicker(v.boxes, v.boxIndex))
}

func (v *mailView) openCollections() {
	v.openModal(newCollectionNavPicker(v.boxes, v.boxIndex))
}

func (v *mailView) SubnavLeft() tea.Cmd {
	if v.searchActive || v.searchOpen() || v.bundleActive {
		return nil
	}
	tabIndexes := v.tabBoxIndexes()
	if v.seenActive {
		if len(tabIndexes) > 0 {
			return v.switchBox(tabIndexes[len(tabIndexes)-1])
		}
		return nil
	}
	switch v.currentSourceKind() {
	case mail.KindTrash:
		if v.hasCollections() {
			v.openCollections()
			return nil
		}
		if v.hasLabels() {
			v.openLabels()
			return nil
		}
		return v.openPreviouslySeen()
	case mail.KindCollection:
		if v.hasLabels() {
			v.openLabels()
			return nil
		}
		return v.openPreviouslySeen()
	case mail.KindFolder:
		return v.openPreviouslySeen()
	case mail.KindBox:
		for i, boxIndex := range tabIndexes {
			if boxIndex == v.boxIndex && i > 0 {
				return v.switchBox(tabIndexes[i-1])
			}
		}
	case mail.KindBundle, mail.KindContact:
		// Never the current source here: a bundle opens in its own lane over the box,
		// which the bundleActive guard above already handled.
	}
	return nil
}

func (v *mailView) SubnavRight() tea.Cmd {
	if v.searchActive || v.searchOpen() || v.bundleActive {
		return nil
	}
	if v.seenActive {
		if v.hasLabels() {
			v.openLabels()
		} else if v.hasCollections() {
			v.openCollections()
		} else {
			return v.switchBox(v.trashIndex())
		}
		return nil
	}
	switch v.currentSourceKind() {
	case mail.KindTrash:
		return nil
	case mail.KindFolder:
		if v.hasCollections() {
			v.openCollections()
		} else {
			return v.switchBox(v.trashIndex())
		}
		return nil
	case mail.KindCollection:
		return v.switchBox(v.trashIndex())
	case mail.KindBox:
		tabIndexes := v.tabBoxIndexes()
		for i, boxIndex := range tabIndexes {
			if boxIndex != v.boxIndex {
				continue
			}
			if i+1 < len(tabIndexes) {
				return v.switchBox(tabIndexes[i+1])
			}
			return v.openPreviouslySeen()
		}
	case mail.KindBundle, mail.KindContact:
		// Never the current source here: a bundle opens in its own lane over the box,
		// which the bundleActive guard above already handled.
	}
	return nil
}

func (v *mailView) HandleContentKey(msg tea.KeyPressMsg) tea.Cmd {
	v.notice = ""

	// The open modal has every key. Escaping out of one and committing a choice in one
	// both end here, which is why a modal says it is finished rather than closing itself.
	if v.modal != nil {
		cmd, open := v.modal.handleKey(v, msg)
		if !open {
			v.modal = nil
		}
		return cmd
	}

	if v.inThread {
		if cmd, handled := v.handleFindKey(msg); handled {
			return cmd
		}
		if cmd, handled := v.handleLinkKey(msg); handled {
			return cmd
		}
		if cmd, handled := v.handleTrashKey(msg.String()); handled {
			return cmd
		}
		// Enter opens what is selected: a link once Tab has picked one, which
		// handleLinkKey has already answered, and otherwise the attachment.
		if msg.Key().Code == tea.KeyEnter && len(v.attachments) > 0 {
			return v.openSelectedAttachment()
		}

		switch msg.String() {
		case "r", "R":
			if v.topicID != 0 {
				return v.loadReplyContext(v.topicID, v.topicName)
			}
		case "f", "F":
			if v.topicID != 0 {
				return v.loadForwardContext(v.topicID, v.topicName)
			}
		case "a", "A", "l", "t", "T", "u", "U", "i", "I", "d", "D", "p", "P":
			return v.fileOpenThread(msg.String())
		case "b", "B", "v", "V":
			return v.openThreadPicker(msg.String())
		case "[":
			v.moveAttachmentCursor(-1)
			return nil
		case "]":
			v.moveAttachmentCursor(1)
			return nil
		case "s":
			return v.saveSelectedAttachment()
		case "j":
			if len(v.entryOffsets) > 1 {
				v.jumpEntry(1)
				return nil
			}
		case "k":
			if len(v.entryOffsets) > 1 {
				v.jumpEntry(-1)
				return nil
			}
		}
		var cmd tea.Cmd
		v.topicViewport, cmd = v.topicViewport.Update(msg)
		return cmd
	}

	if cmd, handled := v.handleTrashKey(msg.String()); handled {
		return cmd
	}

	if v.searchActive {
		switch msg.Key().Code {
		case tea.KeyUp:
			v.searchList.moveUp()
		case tea.KeyDown:
			v.searchList.moveDown()
			return v.loadMoreSearchResults()
		case tea.KeyPgUp:
			v.searchList.pageUp()
		case tea.KeyPgDown:
			v.searchList.pageDown()
			return v.loadMoreSearchResults()
		case tea.KeyEnter:
			return v.openSelected()
		default:
			switch msg.String() {
			case "k":
				v.searchList.moveUp()
			case "j":
				v.searchList.moveDown()
				return v.loadMoreSearchResults()
			case "/", "s", "S":
				return v.startSearch()
			}
		}
		return nil
	}

	if v.bundleActive {
		switch msg.Key().Code {
		case tea.KeyUp:
			v.bundleList.moveUp()
		case tea.KeyDown:
			v.bundleList.moveDown()
			return v.loadMoreBundlePostings()
		case tea.KeyPgUp:
			v.bundleList.pageUp()
		case tea.KeyPgDown:
			v.bundleList.pageDown()
			return v.loadMoreBundlePostings()
		case tea.KeyEnter:
			return v.openSelected()
		default:
			switch msg.String() {
			case "k":
				v.bundleList.moveUp()
			case "j":
				v.bundleList.moveDown()
				return v.loadMoreBundlePostings()
			}
		}
		return nil
	}

	if v.seenActive {
		switch msg.Key().Code {
		case tea.KeyUp:
			v.seenList.moveUp()
		case tea.KeyDown:
			v.seenList.moveDown()
			return v.loadMoreSeenPostings()
		case tea.KeyPgUp:
			v.seenList.pageUp()
		case tea.KeyPgDown:
			v.seenList.pageDown()
			return v.loadMoreSeenPostings()
		case tea.KeyEnter:
			return v.openSelected()
		default:
			switch msg.String() {
			case "k":
				v.seenList.moveUp()
			case "j":
				v.seenList.moveDown()
				return v.loadMoreSeenPostings()
			case " ", "space", "x":
				v.seenList.toggleSelected()
				return nil
			case "ctrl+b":
				return v.startBulkReply()
			case "ctrl+u":
				return v.undoBulkReply()
			case "v", "V":
				if !v.refuseForSelection() {
					v.startMove()
				}
				return nil
			case "b", "B":
				if v.refuseForSelection() {
					return nil
				}
				return v.startFolderPicker()
			case "n", "N":
				if v.refuseForSelection() {
					return nil
				}
				return v.startCollectionPicker()
			default:
				return v.handlePostingAction(msg.String())
			}
		}
		return nil
	}

	switch msg.Key().Code {
	case tea.KeyUp:
		v.postingList.moveUp()
	case tea.KeyDown:
		v.postingList.moveDown()
		return v.loadMorePostings()
	case tea.KeyPgUp:
		v.postingList.pageUp()
		return nil
	case tea.KeyPgDown:
		v.postingList.pageDown()
		return v.loadMorePostings()
	case tea.KeyEnter:
		return v.openSelected()
	default:
		switch msg.String() {
		case "k":
			v.postingList.moveUp()
		case "j":
			v.postingList.moveDown()
			return v.loadMorePostings()
		case "/", "s", "S":
			return v.startSearch()
		case "c":
			return v.startCompose()
		case " ", "space", "x":
			v.postingList.toggleSelected()
			return nil
		case "ctrl+b":
			return v.startBulkReply()
		case "ctrl+u":
			return v.undoBulkReply()
		case "v", "V":
			if !v.refuseForSelection() {
				v.startMove()
			}
			return nil
		case "b", "B":
			if v.refuseForSelection() {
				return nil
			}
			return v.startFolderPicker()
		case "n", "N":
			if v.refuseForSelection() {
				return nil
			}
			return v.startCollectionPicker()
		case "z":
			v.postingList.toggleCoverPeek()
			return nil
		case "ctrl+v":
			return v.startCoverPicker()
		case "ctrl+r":
			return v.reloadPostings()
		default:
			return v.handlePostingAction(msg.String())
		}
	}
	return nil
}

func (v *mailView) InThread() bool {
	return v.inThread || v.searchActive || v.bundleActive || v.seenActive
}

func (v *mailView) ClaimsLinkNavigation() bool {
	return v.inThread && v.modal == nil && len(v.links) > 0
}

func (v *mailView) LinkSelectionActive() bool {
	return v.ClaimsLinkNavigation() && v.selectedLink >= 0 && v.selectedLink < len(v.links)
}

func (v *mailView) ExitDetail(key string) {
	if v.inThread && key != "q" && v.bodyFind.active() {
		v.clearBodyFind()
		return
	}
	if v.inThread && key != "q" && v.selectedLink >= 0 {
		v.clearLinkSelection()
		return
	}
	// Previously Seen is a list the model treats as a detail screen, so Escape reaches its
	// selection here rather than through ClearSelection's own call: the selection goes
	// first, and the next Escape leaves the screen.
	if key != "q" && v.ClearSelection() {
		return
	}
	if key == "q" && (v.searchActive || v.bundleActive || v.seenActive) && !v.inThread && (v.requests.kind == mailRequestTopic || v.requests.kind == mailRequestSearch) {
		v.requests.cancel()
		v.clearSearch()
		v.clearBundle()
		v.clearSeen()
		return
	}
	v.ExitThread()
}

func (v *mailView) ExitThread() {
	v.inlineImages.cancel()
	if (v.searchActive || v.bundleActive || v.seenActive) && !v.inThread && (v.requests.kind == mailRequestTopic || v.requests.kind == mailRequestSearch) {
		v.requests.cancel()
		return
	}
	if v.inThread {
		v.bodyFind = bodyFind{}
		v.followFind = false
		v.inThread = false
		v.threadNotice = ""
		v.threadPosting = mail.Posting{}
		v.threadBoxKind = ""
		v.clearLinkSelection()
		v.links = nil
		v.modal = nil
		v.requests.cancel()
		return
	}
	if v.bundleActive {
		v.clearBundle()
		v.requests.cancel()
		return
	}
	if v.seenActive {
		v.clearSeen()
		v.requests.cancel()
		return
	}
	v.clearSearch()
	v.requests.cancel()
}

func (v *mailView) clearSearch() {
	v.searchActive = false
	v.searchQuery = ""
	v.notice = ""
	v.searchNextPage = 0
	v.searchLoadingMore = false
	v.searchMoreID++
	v.searchList.setPostings(nil)
	v.modal = nil
}

func (v *mailView) clearBundle() {
	v.bundleActive = false
	v.bundlePostingID = 0
	v.bundleContactID = 0
	v.bundleTitle = ""
	v.bundleNextPage = ""
	v.bundleLoadingMore = false
	v.bundleMoreID++
	v.bundleList.setPostings(nil)
	v.notice = ""
	v.modal = nil
}

func (v *mailView) clearSeen() {
	v.seenActive = false
	v.seenNextPage = ""
	v.seenLoadingMore = false
	v.seenMoreID++
	v.seenList.setPostings(nil)
	v.notice = ""
	v.modal = nil
}

// applySeenPostingAction lands a thread action taken on the Previously Seen screen. A
// thread moved out of the Imbox, trashed, marked spam or marked unseen is not previously
// seen any more, so it leaves the screen, and what is below comes up to fill the gap.
func (v *mailView) applySeenPostingAction(msg postingActionDoneMsg) tea.Cmd {
	if !v.seenActive {
		return nil
	}
	if msg.err != nil {
		return func() tea.Msg { return errMsg{msg.err} }
	}
	for _, postingID := range msg.postings() {
		idx := postingIndexIn(v.seenList.postings, postingID)
		if idx < 0 {
			continue
		}
		switch msg.effect {
		case postingActionNone:
		case postingActionRemove, postingActionUnseen:
			v.seenList.removeAt(idx)
		case postingActionSeen:
			v.seenList.markSeen(idx)
		case postingActionIgnore:
			v.seenList.postings[idx].Muted = true
		case postingActionStopIgnoring:
			v.seenList.postings[idx].Muted = false
		}
	}
	if msg.fromSelection {
		v.seenList.deselect(msg.postings())
		v.settleSelectionNotice()
	}
	return tea.Batch(notify(msg.action), v.loadMoreSeenPostings())
}

func (v *mailView) CancelPendingDetail() bool {
	if v.requests.kind != mailRequestTopic && v.requests.kind != mailRequestReply && v.requests.kind != mailRequestForward && v.requests.kind != mailRequestSearch && v.requests.kind != mailRequestBundle && v.requests.kind != mailRequestSeen && v.requests.kind != mailRequestBulkReply {
		return false
	}
	v.requests.cancel()
	return true
}

func (v *mailView) Loading() bool { return v.requests.loading }

// Restyle rebuilds the cached thread content and hands the new styles to any open
// form. The Kitty image placeholders in imageContent encode image IDs as colors, so
// they are reused as-is rather than recolored.
func (v *mailView) Restyle() {
	if v.inThread {
		offset := v.topicViewport.YOffset()
		v.rebuildTopicContent()
		v.topicViewport.SetYOffset(offset)
		v.fitThreadViewport()
		v.revealThreadSelection()
	}
	if v.modal != nil {
		v.modal.restyle(v.vc.styles)
	}
}

func (v *mailView) Resize(width, height int) {
	if v.modal != nil {
		v.modal.resize(width, height)
	}
	v.postingList.setSize(width, height)
	v.searchList.setSize(width, height)
	v.bundleList.setSize(width, height)
	v.seenList.setSize(width, height)
	oldWidth := v.topicViewport.Width()
	v.topicViewport.SetWidth(width)
	v.contentHeight = height
	if v.inThread && oldWidth != width {
		v.rebuildTopicContent()
	}
	v.fitThreadViewport()
	v.revealThreadSelection()
}

// threadNotices is what is shown above an open thread's viewport: the partial-read
// notice for as long as the thread is open, and the one-shot notice while it is up.
// Each stays on one truncated row, and the thread itself keeps at least one row.
func (v *mailView) threadNotices() []string {
	var notices []string
	for _, notice := range []string{v.threadNotice, v.notice} {
		if notice != "" {
			notices = append(notices, truncateToWidth(notice, max(v.vc.width, 4)))
		}
	}
	if room := max(v.contentHeight-1, 0); len(notices) > room {
		notices = notices[:room]
	}
	return notices
}

// LinkFooter reserves one footer row for a thread with selectable links. Its text
// stays blank until a link is selected, and a destination that fits keeps to that
// row, so moving between such links never changes the viewport's height. A longer
// one wraps onto the rows it needs to be shown in full.
func (v *mailView) LinkFooter() (text string, visible bool) {
	if v.inThread && v.modal == nil && v.bodyFind.active() {
		text = v.bodyFind.footer(v.vc.width)
		if !v.bodyFind.editing && v.LinkSelectionActive() {
			link, _ := v.linkDestinationFooter()
			text += "\n" + link
		}
		return text, true
	}
	if !v.inThread || v.modal != nil || len(v.links) == 0 {
		return "", false
	}
	text, _ = v.linkDestinationFooter()
	return text, true
}

func (v *mailView) linkDestinationFooter() (string, bool) {
	if !v.LinkSelectionActive() {
		return "", false
	}
	width := v.vc.width
	if width <= 0 {
		return "", false
	}
	destination := terminal.SanitizeLine(v.links[v.selectedLink].destination)
	const suffix = " (press Enter to visit)"
	footer := "Open: " + destination + suffix
	if lipgloss.Width(footer) <= width {
		return footer, true
	}
	// A destination too long for one row wraps onto as many as it needs, so the
	// reader sees all of it before it opens. The model decides whether they fit.
	lines := strings.Split(ansi.Hardwrap("Open: "+destination, width, true), "\n")
	if last := len(lines) - 1; lipgloss.Width(lines[last]+suffix) <= width {
		lines[last] += suffix
	} else {
		lines = append(lines, truncateToWidth(strings.TrimSpace(suffix), width))
	}
	return strings.Join(lines, "\n"), true
}

func (v *mailView) linkDestinationReviewable() bool {
	_, reviewable := v.linkDestinationFooter()
	return reviewable
}

// fitThreadViewport gives the thread's viewport the rows its notices leave, so the
// section never draws more rows than it has. The one-shot notice comes and goes from
// dozens of sites, so the fit is also checked where the thread is drawn.
func (v *mailView) fitThreadViewport() {
	height := max(v.contentHeight-len(v.threadNotices()), 1)
	if v.topicViewport.Height() != height {
		v.topicViewport.SetHeight(height)
	}
}

// handleBoxShortcut handles number-key shortcuts for switching boxes.
func (v *mailView) handleBoxShortcut(key string) tea.Cmd {
	if v.CapturingInput() {
		return nil
	}
	switch key {
	case "L":
		if v.hasLabels() {
			v.openLabels()
			return func() tea.Msg { return nil }
		}
	case "K":
		if v.hasCollections() {
			v.openCollections()
			return func() tea.Msg { return nil }
		}
	case "0":
		return v.switchBox(v.trashIndex())
	case "9":
		return v.openPreviouslySeen()
	}
	return v.switchBox(boxForShortcut(key, v.boxes))
}

func (v *mailView) switchBox(index int) tea.Cmd {
	if index < 0 || index >= len(v.boxes) {
		return nil
	}
	if index == v.boxIndex {
		// The box already under a thread, a search, a bundle or the seen screen: its
		// number closes whatever is open over it and lands on the list that is already
		// there. Answering with nothing would let the key fall through to the thread,
		// which swallows it, so 1 from a thread opened in the Imbox did nothing at all.
		if !v.inThread && !v.searchActive && !v.bundleActive && !v.seenActive {
			return nil
		}
		v.closeOverlays()
		if v.requests.kind != mailRequestPostings {
			v.requests.cancel()
		}
		v.notice = ""
		return func() tea.Msg { return nil }
	}
	v.closeOverlays()
	v.requests.cancel()
	v.notice = ""
	v.postingList.setPostings(nil)
	v.boxIndex = index
	return v.requestPostings(v.boxes[index])
}

// closeOverlays puts away everything a box's list can have open over it — a thread, a
// search, a bundle, the Previously Seen screen — leaving the list itself.
func (v *mailView) closeOverlays() {
	v.inlineImages.cancel()
	v.bodyFind = bodyFind{}
	v.followFind = false
	v.inThread = false
	v.threadNotice = ""
	v.threadPosting = mail.Posting{}
	v.threadBoxKind = ""
	v.clearLinkSelection()
	v.links = nil
	v.clearSearch()
	v.clearBundle()
	v.clearSeen()
}

// openPreviouslySeen jumps to the Imbox's Previously Seen threads on their own screen,
// the web app's 9 shortcut. It opens over whichever source is on screen — the route is
// account-scoped, so nothing is asked of the current box — and esc returns there. The
// screen shows every seen thread flat, which is also the way to see what a covered
// Imbox hides.
func (v *mailView) openPreviouslySeen() tea.Cmd {
	if v.seenActive {
		if !v.inThread {
			return nil
		}
		v.ExitThread()
		return func() tea.Msg { return nil }
	}
	v.inlineImages.cancel()
	v.bodyFind = bodyFind{}
	v.followFind = false
	v.inThread = false
	v.threadNotice = ""
	v.threadPosting = mail.Posting{}
	v.threadBoxKind = ""
	v.clearLinkSelection()
	v.links = nil
	v.clearSearch()
	v.clearBundle()
	v.notice = ""
	// The screen opens before its first page answers, the way a box switch does: the
	// tab is selected there and then, so the ribbon reads on past it to Labels rather
	// than asking for the screen again.
	v.seenActive = true
	v.seenList.setPostings(nil)
	v.seenNextPage = ""
	v.seenLoadingMore = false
	v.seenMoreID++
	requestID, ctx := v.requests.begin(v.vc.ctx, mailRequestSeen)
	return v.fetchSeenPostings(ctx, requestID)
}

func (v *mailView) currentSource() *mail.Source {
	if v.boxIndex < 0 || v.boxIndex >= len(v.boxes) {
		return nil
	}
	return &v.boxes[v.boxIndex]
}

func (v *mailView) currentBoxID() int64 {
	if source := v.currentSource(); source != nil {
		return source.ID
	}
	return 0
}

// showsImbox reports whether the source on screen is the Imbox: the only box HEY splits
// New for You from Previously Seen in, and the only one it lets you cover. A source is
// asked what it is rather than what it is called — a label named "Imbox" is a label.
func (v *mailView) showsImbox() bool {
	source := v.currentSource()
	return source != nil && source.Coverable()
}

func (v *mailView) currentSourceKind() mail.Kind {
	if source := v.currentSource(); source != nil {
		return source.Kind
	}
	return ""
}

func (v *mailView) currentSourceIdentity() (int64, mail.Kind) {
	if source := v.currentSource(); source != nil {
		return source.ID, source.Kind
	}
	return 0, ""
}

func sourceIndex(sources []mail.Source, id int64, kind mail.Kind) int {
	for i, source := range sources {
		if source.ID == id && source.Kind == kind {
			return i
		}
	}
	return 0
}

func (v *mailView) applySources(sources []mail.Source) tea.Cmd {
	currentID, currentKind := v.currentSourceIdentity()
	v.boxes = orderBoxes(sources)
	if len(sources) > 0 && v.trashIndex() < 0 {
		v.boxes = append(v.boxes, mail.Source{Kind: mail.KindTrash, Name: "Trash"})
	}
	v.requests.loading = false
	if len(v.boxes) == 0 {
		return nil
	}
	v.boxIndex = sourceIndex(v.boxes, currentID, currentKind)
	return v.requestPostings(v.boxes[v.boxIndex])
}

// requestSources reads the boxes, labels and collections. It is not the lane's read —
// there is nothing to cancel and nothing else it could be confused with — but it is the
// same spinner, so it turns the lane's light on and applySources turns it off again.
func (v *mailView) requestSources() tea.Cmd {
	v.sourceRequestID++
	v.requests.loading = true
	return v.fetchSources(v.sourceRequestID)
}

func (v *mailView) acceptsPostingsLoaded(msg postingsLoadedMsg) bool {
	return v.requests.accepts(newRequestResult(msg.requestID, msg.err)) &&
		msg.boxID == v.currentBoxID() &&
		(msg.sourceKind == "" || msg.sourceKind == v.currentSourceKind())
}

// requestPostings reads a source from its top page. Every list starts there and grows
// downwards from it, so a read the user asked for is also what puts the list back to the
// depth it opens at.
func (v *mailView) requestPostings(source mail.Source) tea.Cmd {
	v.postingPaging.reset()
	v.moreRequestID++
	requestID, ctx := v.requests.begin(v.vc.ctx, mailRequestPostings)
	return v.fetchPostings(ctx, requestID, source, "")
}

// loadMorePostings reads the page below the one the reader has scrolled to, or the one
// below a list they can already see the end of. One page is asked for at a time, in its own
// lane and on the view's own context: the reader is still looking at what is there, so this
// must not cancel or be cancelled by the read they are waiting on.
func (v *mailView) loadMorePostings() tea.Cmd {
	source := v.currentSource()
	if source == nil || v.postingPaging.loading || !v.postingPaging.hasMore() {
		return nil
	}
	if v.postingList.hasRowsBelow() && len(v.postingList.postings)-v.postingList.cursor > loadMoreThreshold {
		return nil
	}

	v.postingPaging.loading = true
	v.moreRequestID++
	return v.fetchMorePostings(v.vc.ctx, v.moreRequestID, *source, v.postingPaging.nextPage)
}

// reloadPostings reads the box on screen again, on the user's say-so.
func (v *mailView) reloadPostings() tea.Cmd {
	source := v.currentSource()
	if source == nil {
		return nil
	}
	return v.requestPostings(*source)
}

// boxChanged is the doorbell: something arrived in, left, or was changed in a box. Only
// the box on screen is worth re-reading, and one re-read is armed at a time — a delivery
// rings once per posting, and a catch-up after a reconnect rings for everything at once.
func (v *mailView) boxChanged(boxID int64) tea.Cmd {
	if v.liveRefreshDue || !v.showsBox(boxID) {
		return nil
	}
	v.liveRefreshDue = true
	return refreshMailLaterCmd(boxID, liveRefreshDelay)
}

// refreshBox re-reads the box, unless something is open over the list — a form, a picker,
// a write that hasn't landed. Then the change waits: it is the reader's place in the list
// that a re-read would disturb, and holding onto it costs a timer rather than the change.
func (v *mailView) refreshBox(boxID int64) tea.Cmd {
	v.liveRefreshDue = false
	if !v.showsBox(boxID) {
		return nil
	}
	if v.CapturingInput() || v.pendingMutations > 0 {
		v.liveRefreshDue = true
		return refreshMailLaterCmd(boxID, liveRetryDelay)
	}

	v.liveRequestID++
	return v.fetchBoxRefresh(v.vc.ctx, v.liveRequestID, *v.currentSource())
}

// showsBox reports whether the list on screen is that box's. Labels and collections page
// through their own feeds, and a change that names no box stands for every actual box.
func (v *mailView) showsBox(boxID int64) bool {
	source := v.currentSource()
	if source == nil || isOrganizedMailSource(source.Kind) {
		return false
	}
	return boxID == AnyBoxChanged || boxID == source.ID
}

// screenerUpdatesUnavailable is said in the mail list because that is where The Screener
// announces itself — the count above the threads is what stops keeping up.
func (v *mailView) screenerUpdatesUnavailable(err error) {
	v.noteFailure("The Screener won't update live", err)
}

// screenerUpdatesStopped is said once rather than standing over the list: opening The
// Screener reads the count again anyway, and so does the next look at the labels.
func (v *mailView) screenerUpdatesStopped() {
	v.notice = "The Screener stopped updating live"
}

// noteFailure keeps the reason to a line, in the words the CLI would use for it.
// `hey watch` is where the whole of it is.
func (v *mailView) noteFailure(what string, err error) {
	v.notice = truncateToWidth(errorNotice(what, err), max(v.vc.width-2, 40))
}

func (v *mailView) startSearch() tea.Cmd {
	if v.requests.loading || len(v.boxes) == 0 {
		return nil
	}
	form := newMailSearchForm(v.searchQuery, v.vc.styles)
	v.openModal(form)
	return form.init()
}

// requestSearch runs a search from its first page. Results grow downwards from there, the
// same way a box does.
func (v *mailView) requestSearch(query string) tea.Cmd {
	v.searchNextPage = 0
	v.searchLoadingMore = false
	v.searchMoreID++
	requestID, ctx := v.requests.begin(v.vc.ctx, mailRequestSearch)
	return v.fetchSearchResults(ctx, requestID, query, 1)
}

// loadMoreSearchResults reads the page of matches below the ones the reader has scrolled
// to, or below results they can already see the end of.
func (v *mailView) loadMoreSearchResults() tea.Cmd {
	if !v.searchActive || v.searchLoadingMore || v.searchNextPage == 0 {
		return nil
	}
	if v.searchList.hasRowsBelow() && len(v.searchList.postings)-v.searchList.cursor > loadMoreThreshold {
		return nil
	}

	v.searchLoadingMore = true
	v.searchMoreID++
	return v.fetchMoreSearchResults(v.vc.ctx, v.searchMoreID, v.searchQuery, v.searchNextPage)
}

// requestBundle opens an unread bundle row: the unseen threads it groups, from their
// first page. They grow downwards from there, the same way a box does.
func (v *mailView) requestBundle(postingID int64) tea.Cmd {
	v.bundleNextPage = ""
	v.bundleLoadingMore = false
	v.bundleMoreID++
	requestID, ctx := v.requests.begin(v.vc.ctx, mailRequestBundle)
	return v.fetchBundle(ctx, requestID, v.currentBoxID(), postingID)
}

// requestContactThreads opens a read bundle row: every thread with its contact, from
// the first page, in the same list the unseen bundle uses.
func (v *mailView) requestContactThreads(contactID int64) tea.Cmd {
	v.bundleNextPage = ""
	v.bundleLoadingMore = false
	v.bundleMoreID++
	requestID, ctx := v.requests.begin(v.vc.ctx, mailRequestBundle)
	return v.fetchContactThreads(ctx, requestID, v.currentBoxID(), contactID)
}

// loadMoreBundlePostings reads the page of the bundle below the ones the reader has
// scrolled to, or below threads they can already see the end of.
func (v *mailView) loadMoreBundlePostings() tea.Cmd {
	if !v.bundleActive || v.bundleLoadingMore || v.bundleNextPage == "" {
		return nil
	}
	if v.bundleList.hasRowsBelow() && len(v.bundleList.postings)-v.bundleList.cursor > loadMoreThreshold {
		return nil
	}

	v.bundleLoadingMore = true
	v.bundleMoreID++
	if v.bundleContactID != 0 {
		return v.fetchMoreContactThreads(v.vc.ctx, v.bundleMoreID, v.bundleContactID, v.bundleNextPage)
	}
	return v.fetchMoreBundlePostings(v.vc.ctx, v.bundleMoreID, v.bundlePostingID, v.bundleNextPage)
}

// loadMoreSeenPostings reads the page of seen threads below the ones the reader has
// scrolled to, or below threads they can already see the end of.
func (v *mailView) loadMoreSeenPostings() tea.Cmd {
	if !v.seenActive || v.seenLoadingMore || v.seenNextPage == "" {
		return nil
	}
	if v.seenList.hasRowsBelow() && len(v.seenList.postings)-v.seenList.cursor > loadMoreThreshold {
		return nil
	}

	v.seenLoadingMore = true
	v.seenMoreID++
	return v.fetchMoreSeenPostings(v.vc.ctx, v.seenMoreID, v.seenNextPage)
}

func (v *mailView) requestTopic(boxID, topicID, postingID int64, title string) tea.Cmd {
	requestID, ctx := v.requests.begin(v.vc.ctx, mailRequestTopic)
	return v.fetchTopic(ctx, requestID, boxID, topicID, postingID, title)
}

func (v *mailView) postingIndex(postingID int64) int {
	// Trash identities are topic IDs; a posting completion from an overlaid search
	// must never match one just because its numeric ID happens to be the same.
	if v.currentSourceKind() == mail.KindTrash {
		return -1
	}
	return postingIndexIn(v.postingList.postings, postingID)
}

func postingIndexIn(postings []mail.Posting, postingID int64) int {
	for i := range postings {
		if postings[i].ID == postingID {
			return i
		}
	}
	return -1
}

func (v *mailView) removePostingAt(index int) {
	v.postingList.removeAt(index)
}

// removeFromOverlaidLists takes a row out of the lists drawn over the box list. Nothing
// re-reads those — a search's results and a bundle's threads are drawn once when they
// open — so a row left behind stays on screen offering to file a thread that has
// already moved.
func (v *mailView) removeFromOverlaidLists(postingID int64) {
	for _, list := range []*contentList{&v.searchList, &v.bundleList} {
		if index := postingIndexIn(list.postings, postingID); index >= 0 {
			list.removeAt(index)
		}
	}
}

func (v *mailView) moveAttachmentCursor(delta int) {
	if len(v.attachments) == 0 {
		return
	}
	v.attachmentCursor = max(0, min(v.attachmentCursor+delta, len(v.attachments)-1))
	v.rebuildTopicContent()
	if marker := strings.Index(v.topicContent, "│ › "); marker >= 0 {
		v.topicViewport.EnsureVisible(strings.Count(v.topicContent[:marker], "\n"), 0, 0)
	}
}

func (v *mailView) saveSelectedAttachment() tea.Cmd {
	attachment := v.selectedAttachment()
	if attachment == nil || v.vc.saveAttachment == nil {
		return nil
	}
	topicID := v.topicID
	return func() tea.Msg {
		destination, err := attachmentfiles.Destination("", attachment.Filename)
		if err == nil {
			_, err = v.vc.saveAttachment(v.vc.ctx, destination, attachment.URL, false)
		}
		return attachmentSavedMsg{topicID: topicID, attachmentID: attachment.ID, path: destination, err: err}
	}
}

func (v *mailView) openSelectedAttachment() tea.Cmd {
	attachment := v.selectedAttachment()
	if attachment == nil || v.vc.saveAttachment == nil || v.vc.openAttachment == nil || v.vc.newAttachmentTempDir == nil {
		return nil
	}
	topicID := v.topicID
	if !attachmentfiles.OpensInViewer(attachment.Filename) {
		err := apierr.ErrUsageHint("it could run a program", "press s to save it")
		return func() tea.Msg {
			return attachmentOpenedMsg{topicID: topicID, attachmentID: attachment.ID, filename: attachment.Filename, err: err}
		}
	}
	return func() tea.Msg {
		directory, err := v.vc.newAttachmentTempDir()
		if err != nil {
			return attachmentOpenedMsg{topicID: topicID, attachmentID: attachment.ID, filename: attachment.Filename, err: err}
		}
		destination, err := attachmentfiles.Destination(directory, attachment.Filename)
		if err == nil {
			_, err = v.vc.saveAttachment(v.vc.ctx, destination, attachment.URL, false)
		}
		if err == nil {
			err = v.vc.openAttachment(destination)
		}
		if err != nil {
			_ = os.RemoveAll(directory)
		}
		return attachmentOpenedMsg{topicID: topicID, attachmentID: attachment.ID, filename: attachment.Filename, err: err}
	}
}

func (v *mailView) selectedAttachment() *messageAttachment {
	if v.attachmentCursor < 0 || v.attachmentCursor >= len(v.attachments) {
		return nil
	}
	return &v.attachments[v.attachmentCursor]
}

func (v *mailView) currentAttachmentAction(topicID int64, attachmentID string) bool {
	if !v.inThread || topicID != v.topicID {
		return false
	}
	for _, attachment := range v.attachments {
		if attachment.ID == attachmentID {
			return true
		}
	}
	return false
}

// showLatestEntry opens a thread on its newest message, which is where whatever
// brought the reader here arrived; k walks back through what came before it. The
// viewport stops at the end of the content, so a short last message shows the tail
// of the one above it too.
func (v *mailView) showLatestEntry() {
	if len(v.entryOffsets) == 0 {
		v.topicViewport.GotoTop()
		return
	}
	v.topicViewport.SetYOffset(v.entryOffsets[len(v.entryOffsets)-1])
}

// jumpEntry scrolls the thread to the next or previous message header.
func (v *mailView) jumpEntry(delta int) {
	if len(v.entryOffsets) == 0 {
		return
	}
	current := v.topicViewport.YOffset()
	if delta > 0 {
		for _, offset := range v.entryOffsets {
			if offset > current {
				v.topicViewport.SetYOffset(offset)
				return
			}
		}
		return
	}
	for i := len(v.entryOffsets) - 1; i >= 0; i-- {
		if v.entryOffsets[i] < current {
			v.topicViewport.SetYOffset(v.entryOffsets[i])
			return
		}
	}
	v.topicViewport.GotoTop()
}

func (v *mailView) clearLinkSelection() {
	if v.selectedLink < 0 && v.selectedLinkKey == "" {
		return
	}
	v.restoreLinkBody(v.selectedLink)
	v.selectedLink = -1
	v.selectedLinkKey = ""
	if v.bodyFind.query != "" {
		v.topicViewport.SetContentLines(v.bodyFind.highlight(v.topicLines))
	}
}

func (v *mailView) handleLinkKey(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	if !v.inThread || len(v.links) == 0 {
		return nil, false
	}
	if msg.Key().Code == tea.KeyTab {
		v.followFind = false
		delta := 1
		if msg.Key().Mod.Contains(tea.ModShift) {
			delta = -1
		}
		previous := v.selectedLink
		if v.selectedLink < 0 {
			v.selectedLink = 0
			if delta < 0 {
				v.selectedLink = len(v.links) - 1
			}
		} else {
			v.selectedLink = (v.selectedLink + delta + len(v.links)) % len(v.links)
		}
		v.selectedLinkKey = v.links[v.selectedLink].key
		v.updateLinkSelection(previous, v.selectedLink)
		v.revealLink()
		return nil, true
	}
	if msg.Key().Code == tea.KeyEnter && v.selectedLink >= 0 {
		if !v.linkDestinationReviewable() {
			return nil, true
		}
		link := v.links[v.selectedLink]
		if v.vc.openURL == nil {
			return nil, true
		}
		topicID, destination := v.topicID, link.destination
		return func() tea.Msg {
			return linkOpenedMsg{topicID: topicID, err: v.vc.openURL(destination)}
		}, true
	}
	return nil, false
}

func (v *mailView) revealLink() {
	if v.selectedLink < 0 || v.selectedLink >= len(v.links) {
		return
	}
	link := v.links[v.selectedLink]
	height := max(v.topicViewport.Height(), 1)
	if link.startLine < v.topicViewport.YOffset() {
		v.topicViewport.SetYOffset(link.startLine)
	}
	if link.endLine >= v.topicViewport.YOffset()+height {
		v.topicViewport.SetYOffset(link.endLine - height + 1)
	}
}

func (v *mailView) rebuildTopicContent() {
	key := v.selectedLinkKey
	rendered, offsets, links, bodies := v.renderEntriesWithLinks(v.entries)
	v.topicContent = rendered + v.imageContent
	v.topicLines = strings.Split(v.topicContent, "\n")
	v.entryOffsets = offsets
	v.links = links
	v.linkBodies = bodies
	v.selectedLink = -1
	for i := range links {
		if links[i].key == key && key != "" {
			v.selectedLink = i
			break
		}
	}
	if v.bodyFind.query != "" {
		v.scanBodyFind()
	}
	if v.followFind {
		v.selectFindLink()
	} else if v.selectedLink >= 0 {
		v.selectLinkBody(v.selectedLink)
	} else {
		v.selectedLinkKey = ""
	}
	v.topicViewport.SetContentLines(v.bodyFind.highlight(v.topicLines))
}

func (v *mailView) updateLinkSelection(previous, selected int) {
	if previous >= 0 && v.links[previous].body != v.links[selected].body {
		v.restoreLinkBody(previous)
	}
	v.selectLinkBody(selected)
	if v.bodyFind.query != "" {
		v.topicViewport.SetContentLines(v.bodyFind.highlight(v.topicLines))
	}
}

func (v *mailView) restoreLinkBody(linkIndex int) {
	if linkIndex < 0 || linkIndex >= len(v.links) {
		return
	}
	bodyIndex := v.links[linkIndex].body
	if bodyIndex < 0 || bodyIndex >= len(v.linkBodies) {
		return
	}
	body := v.linkBodies[bodyIndex]
	if body.start < 0 || body.start+len(body.lines) > len(v.topicLines) {
		return
	}
	copy(v.topicLines[body.start:body.start+len(body.lines)], body.lines)
}

func (v *mailView) selectLinkBody(linkIndex int) {
	if linkIndex < 0 || linkIndex >= len(v.links) {
		return
	}
	link := v.links[linkIndex]
	if link.body < 0 || link.body >= len(v.linkBodies) {
		return
	}
	body := v.linkBodies[link.body]
	if body.entry < 0 || body.entry >= len(v.entries) || body.start < 0 || body.start+len(body.lines) > len(v.topicLines) {
		return
	}
	selected := markdown.RenderLinked(v.entries[body.entry].Body, max(v.vc.width-4, 40), link.occurrence)
	lines := strings.Split(v.vc.styles.entryBody.Render(selected.Text), "\n")
	if len(lines) != len(body.lines) {
		return
	}
	copy(v.topicLines[body.start:body.start+len(lines)], lines)
}

func (v *mailView) openSelected() tea.Cmd {
	selected := v.postingList.selectedPosting()
	if v.searchActive {
		selected = v.searchList.selectedPosting()
	}
	if v.seenActive {
		selected = v.seenList.selectedPosting()
	}
	if v.bundleActive {
		selected = v.bundleList.selectedPosting()
	}
	if selected == nil {
		return nil
	}
	// A bundle names a topic only when it holds one unseen thread — otherwise its row
	// opens the bundle itself: the unseen threads while there are any, or every thread
	// with its contact once it has been read through, which is where the web app sends
	// a read bundle. The posting's own id is never a topic id, so anything else without
	// one has nowhere to go.
	if selected.TopicID == 0 {
		if selected.IsBundle {
			if selected.Seen {
				return v.requestContactThreads(selected.Creator.ID)
			}
			return v.requestBundle(selected.ID)
		}
		err := fmt.Errorf("this item does not identify an email thread")
		return func() tea.Msg { return errMsg{err} }
	}
	// Posting.Name is the thread's subject; Summary is only the last message's
	// excerpt, kept as the fallback for a posting with no name.
	title := selected.Name
	if title == "" {
		title = selected.Summary
	}
	return v.requestTopic(v.currentBoxID(), selected.TopicID, selected.ID, title)
}

// markPostingSeen marks a thread as seen once it has been opened, the way the
// web app beacons an observation after it renders a topic. A thread that is
// already seen costs no request, and a bubbled up one is left alone: reading it
// does not dismiss it, only the seen key does. The server draws the same line
// in Posting#observed.
func (v *mailView) markPostingSeen(boxID, postingID int64) tea.Cmd {
	opened := v.openedPosting(postingID)
	if opened == nil || opened.Seen || opened.BubbledUp {
		return nil
	}
	sourceKind := v.currentSourceKind()
	v.pendingMutations++
	return func() tea.Msg {
		err := v.vc.sdk.Postings().MarkSeen(v.vc.ctx, []int64{postingID})
		return postingSeenMsg{boxID: boxID, sourceKind: sourceKind, postingID: postingID, err: err}
	}
}

func (v *mailView) openedPosting(postingID int64) *mail.Posting {
	list := &v.postingList
	if v.searchActive {
		list = &v.searchList
	}
	if v.seenActive {
		list = &v.seenList
	}
	if v.bundleActive {
		list = &v.bundleList
	}
	for i := range list.postings {
		if list.postings[i].ID == postingID {
			return &list.postings[i]
		}
	}
	return nil
}

// --- Posting actions ---

func (v *mailView) startMove() {
	selected := v.actionPosting()
	currentSource := v.actionSource()
	if selected == nil || currentSource == nil {
		return
	}
	picker := newMovePicker(*selected, v.boxes, *currentSource)
	if len(picker.destinations) == 0 {
		v.notice = "No other boxes available"
		return
	}
	v.openModal(picker)
}

// startCoverPicker opens the cover picker. Only the Imbox can be covered, which
// is haystack's rule, so anywhere else the key says why rather than doing nothing.
func (v *mailView) startCoverPicker() tea.Cmd {
	if !v.showsImbox() {
		v.notice = "Only the Imbox can be covered"
		return nil
	}
	v.openModal(newCoverPicker(v.cover))
	return nil
}

// applyCover puts the chosen art over Previously Seen and remembers it. The cover is
// on screen either way; failing to write it only costs the choice on the next run,
// which is worth a notice and not a refusal to change the cover.
func (v *mailView) applyCover(preset coverPreset) {
	v.cover = preset
	v.postingList.setCover(v.cover)
	if v.vc.saveCover != nil {
		if err := v.vc.saveCover(string(v.cover)); err != nil {
			v.notice = "Could not remember the cover: " + err.Error()
		}
	}
}

func (v *mailView) startFolderPicker() tea.Cmd {
	if v.folderDiscoveryErr != "" {
		v.notice = "Retrying labels…"
		return v.requestSources()
	}
	selected := v.actionPosting()
	if selected == nil {
		return nil
	}
	v.openModal(newFolderPicker(*selected, v.boxes))
	return nil
}

func (v *mailView) filePosting(postingID, folderID int64, folderName string) tea.Cmd {
	return v.doFolderAction("Label "+terminal.SanitizeLine(folderName)+" added", false, func() error {
		return v.vc.sdk.Postings().File(v.vc.ctx, folderID, postingID)
	})
}

func (v *mailView) createFolderForPosting(postingID int64, folderName string) tea.Cmd {
	return v.doFolderAction("Label "+terminal.SanitizeLine(folderName)+" created", true, func() error {
		return v.vc.sdk.Postings().CreateFolder(v.vc.ctx, folderName, postingID)
	})
}

func (v *mailView) unfilePosting(postingID, folderID int64, folderName string) tea.Cmd {
	label := "All labels removed"
	if folderID != 0 {
		label = "Label " + terminal.SanitizeLine(folderName) + " removed"
	}
	return v.doFolderAction(label, false, func() error {
		return v.vc.sdk.Postings().Unfile(v.vc.ctx, folderID, postingID)
	})
}

func (v *mailView) doFolderAction(label string, created bool, fn func() error) tea.Cmd {
	sourceID, sourceKind := v.currentSourceIdentity()
	v.pendingMutations++
	return func() tea.Msg {
		return folderActionDoneMsg{
			action:     label,
			sourceID:   sourceID,
			sourceKind: sourceKind,
			created:    created,
			err:        fn(),
		}
	}
}

func (v *mailView) startCollectionPicker() tea.Cmd {
	if v.collectionDiscoveryErr != "" {
		v.notice = "Retrying collections…"
		return v.requestSources()
	}
	selected := v.actionList().selectedPosting()
	if selected == nil {
		return nil
	}
	if selected.TopicID == 0 {
		v.notice = "This item does not identify an email thread"
		return nil
	}
	picker := newCollectionMembershipPicker(*selected, v.boxes)
	if len(picker.collections) == 0 {
		v.notice = "No collections available"
		return nil
	}
	v.openModal(picker)
	return nil
}

func (v *mailView) addPostingToCollection(postingID, topicID int64, collection mail.Collection) tea.Cmd {
	label := "Added to collection " + terminal.SanitizeLine(collection.Name)
	return v.doCollectionAction(label, postingID, topicID, collection, true)
}

func (v *mailView) removePostingFromCollection(postingID, topicID int64, collection mail.Collection) tea.Cmd {
	label := "Removed from collection " + terminal.SanitizeLine(collection.Name)
	return v.doCollectionAction(label, postingID, topicID, collection, false)
}

func (v *mailView) doCollectionAction(label string, postingID, topicID int64, collection mail.Collection, added bool) tea.Cmd {
	sourceID, sourceKind := v.currentSourceIdentity()
	seen := v.seenActive
	v.pendingMutations++
	return func() tea.Msg {
		var err error
		if added {
			err = v.vc.sdk.Collections().AddTopic(v.vc.ctx, topicID, collection.ID)
		} else {
			err = v.vc.sdk.Collections().RemoveTopic(v.vc.ctx, topicID, collection.ID)
		}
		return collectionActionDoneMsg{
			action:     label,
			sourceID:   sourceID,
			sourceKind: sourceKind,
			postingID:  postingID,
			collection: collection,
			added:      added,
			seen:       seen,
			err:        err,
		}
	}
}

func updatePostingCollection(list *contentList, index int, collection mail.Collection, added bool) {
	memberships := list.postings[index].Collections
	for i, membership := range memberships {
		if membership.ID != collection.ID {
			continue
		}
		if !added {
			list.postings[index].Collections = append(memberships[:i], memberships[i+1:]...)
		}
		return
	}
	if added {
		list.postings[index].Collections = append(memberships, collection)
	}
}

func (v *mailView) movePostingToBox(postingID int64, destination mail.Source) tea.Cmd {
	return v.doPostingAction("Thread moved to "+destination.Name, v.boxMoveEffect(), v.currentBoxID(), postingID, func() error {
		return v.vc.sdk.Postings().Move(v.vc.ctx, destination.ID, postingID)
	})
}

// actionList is the list a thread action works on: the Previously Seen screen's list
// while it is open, the box list otherwise. Search results and bundles navigate only.
func (v *mailView) actionList() *contentList {
	if v.seenActive {
		return &v.seenList
	}
	return &v.postingList
}

// actionPosting is the posting a key acts on: the open thread's own while one is on
// screen, and the list's selection otherwise. Reading a thread moves the cursor off
// the row it was opened from — the automatic mark-seen resorts it under the cover —
// so a picker opened from a thread has to be told which posting it is for rather
// than reading the list underneath.
func (v *mailView) actionPosting() *mail.Posting {
	if v.inThread {
		return v.fileablePosting()
	}
	return v.actionList().selectedPosting()
}

// actionSource is the box a thread action files out of: the Imbox while the Previously
// Seen screen is open — its threads are the Imbox's whatever source the screen was
// opened over — and the source on screen otherwise.
func (v *mailView) actionSource() *mail.Source {
	if v.seenActive {
		return v.imboxSource()
	}
	return v.currentSource()
}

func (v *mailView) imboxSource() *mail.Source {
	if index := v.imboxIndex(); index >= 0 {
		return &v.boxes[index]
	}
	return nil
}

// imboxIndex is where the Imbox sits among the sources, by the kind HEY serves rather
// than its name, which the user can change; -1 before the sources are read.
func (v *mailView) imboxIndex() int {
	for i := range v.boxes {
		if v.boxes[i].Kind == mail.KindBox && v.boxes[i].BoxKind == hey.BoxKindImbox {
			return i
		}
	}
	return -1
}

const unfileableThreadNotice = "Can't file this thread from here"

// fileOpenThread files the thread on screen the way the same key files it on the
// list, matching the web app's topic toolbar keeping its hotkeys live while a
// thread is open. Only a thread opened from a filing list — a box or Previously
// Seen — has a posting row to act on: over search results, bundles, and topics
// opened directly the key answers with a notice instead of silence.
func (v *mailView) fileOpenThread(key string) tea.Cmd {
	posting := v.fileablePosting()
	if posting == nil {
		v.notice = unfileableThreadNotice
		return nil
	}
	move := v.postingAction(key, *posting, v.threadBoxKind)
	if move == nil {
		return nil
	}
	// Set Aside and Reply Later leave the thread on screen, in the box it landed
	// in, so the next filing key can act on it there. Trash closes it: the Trash
	// is not a box you file out of, and the web app returns to the list too.
	if key == "t" || key == "T" {
		v.ExitThread()
	}
	// Filing keys pressed faster than their requests answer can complete out of
	// order, so each dispatch takes a sequence number and only the latest one
	// records where the thread landed.
	v.threadFilingSeq++
	seq := v.threadFilingSeq
	return func() tea.Msg {
		msg := move()
		if done, ok := msg.(postingActionDoneMsg); ok {
			done.filingSeq = seq
			return done
		}
		return msg
	}
}

// openThreadPicker opens the label or move picker over the thread on screen. Both
// pickers file the posting they are given, so they answer to the same rule the
// filing keys do rather than opening over a thread there is nothing to file.
func (v *mailView) openThreadPicker(key string) tea.Cmd {
	if v.fileablePosting() == nil {
		v.notice = unfileableThreadNotice
		return nil
	}
	if key == "b" || key == "B" {
		return v.startFolderPicker()
	}
	v.startMove()
	return nil
}

// fileablePosting is the posting the open thread files on: the snapshot taken when
// the thread opened, standing in for a row the list may no longer hold — the
// automatic mark-seen resorts it under the cover and clamps the cursor away, and a
// live refresh can drop it off the head page — while the thread stays on screen.
//
// Where the thread was opened from does not come into it. Every posting HEY serves
// carries its own box, so a thread found through a search, a bundle, a contact or a
// label files out of the box it is actually in rather than out of whatever list is
// behind it. Only a topic opened by its id has no row, and nothing to file.
func (v *mailView) fileablePosting() *mail.Posting {
	if v.threadFromTrash || v.threadPosting.ID == 0 {
		return nil
	}
	return &v.threadPosting
}

func (v *mailView) handlePostingAction(key string) tea.Cmd {
	if !isPostingActionKey(key) {
		return nil
	}
	if v.refuseForLostSelection() {
		return nil
	}
	if key == "t" || key == "T" {
		return v.trash()
	}
	if selection := v.actionList().selectedPostings(); len(selection) > 0 {
		switch key {
		case "e", "E":
			return v.markSelectionSeen(selection)
		case "u", "U":
			return v.markSelectionUnseen(selection)
		}
		v.refuseForSelection()
		return nil
	}
	selected := v.actionList().selectedPosting()
	if selected == nil {
		return nil
	}
	return v.postingAction(key, *selected, v.postingBoxKind(*selected))
}

// isPostingActionKey reports whether postingAction does anything with key, so a key that
// means nothing to a thread is not answered with a refusal about the selection.
func isPostingActionKey(key string) bool {
	switch key {
	case "l", "a", "A", "e", "E", "u", "U", "i", "I", "d", "D", "p", "P", "t", "T", "!", "-", "+", "r", "R", "f", "F":
		return true
	}
	return false
}

// trashTargets is what t acts on: every selected row when there is a selection, the row
// under the cursor otherwise. The selection wins even when it is a single row, since the
// cursor moves away from what was selected.
func (v *mailView) trashTargets() []mail.Posting {
	list := v.actionList()
	if selected := list.selectedPostings(); len(selected) > 0 {
		return selected
	}
	if cursor := list.selectedPosting(); cursor != nil {
		return []mail.Posting{*cursor}
	}
	return nil
}

// trash files what t acts on into the Trash, in one request whatever the count, the way
// the web app's toolbar acts on a selection rather than on the row under the cursor. The
// rows leave the list when HEY answers and take their selection with them; a failure
// leaves the selection standing for another try.
func (v *mailView) trash() tea.Cmd {
	targets := v.trashTargets()
	if len(targets) == 0 {
		return nil
	}
	if bundles := bundlesIn(targets); bundles > 0 {
		v.notice = bundleTrashNotice(bundles, len(targets))
		return nil
	}
	ids := postingIDsOf(targets)
	label := "Thread moved to Trash"
	if len(ids) > 1 {
		label = fmt.Sprintf("%d threads moved to Trash", len(ids))
	}
	fromSelection := len(v.actionList().selectedIDs()) > 0
	return v.bulkPostingAction(label, postingActionRemove, ids, fromSelection, func() error {
		return v.vc.sdk.Postings().MoveToTrash(v.vc.ctx, ids...)
	})
}

// markSelectionSeen marks every selected thread seen in one request, the way t trashes
// them, when HEY's web app would: selectionSeenRefusal says when it would not. The rows
// stay where HEY files them, so the selection is let go of when HEY answers rather than
// leaving with the rows; a failure keeps it for another try.
func (v *mailView) markSelectionSeen(selection []mail.Posting) tea.Cmd {
	if v.refuseSelectionSeen(selection, true) {
		return nil
	}
	ids := postingIDsOf(selection)
	label := "Thread marked as seen"
	if len(ids) > 1 {
		label = fmt.Sprintf("%d threads marked as seen", len(ids))
	}
	return v.bulkPostingAction(label, postingActionSeen, ids, true, func() error {
		return v.vc.sdk.Postings().MarkSeen(v.vc.ctx, ids)
	})
}

// markSelectionUnseen is markSelectionSeen the other way. Like the web app it sends every
// selected thread, the ones already unseen included, rather than picking some out.
func (v *mailView) markSelectionUnseen(selection []mail.Posting) tea.Cmd {
	if v.refuseSelectionSeen(selection, false) {
		return nil
	}
	ids := postingIDsOf(selection)
	label := "Thread marked as unseen"
	if len(ids) > 1 {
		label = fmt.Sprintf("%d threads marked as unseen", len(ids))
	}
	return v.bulkPostingAction(label, postingActionUnseen, ids, true, func() error {
		return v.vc.sdk.Postings().MarkUnseen(v.vc.ctx, ids)
	})
}

// refuseSelectionSeen puts up why e (seen) or u (not seen) will not act on the selection,
// and reports whether it refused. The notice describes the selection, so it is settled
// with it like the refusal of every other key.
func (v *mailView) refuseSelectionSeen(selection []mail.Posting, seen bool) bool {
	refusal := v.selectionSeenRefusal(selection, seen)
	if refusal == "" {
		return false
	}
	v.notice = refusal
	v.selectionNotice = refusal
	v.selectionNoticeKey = "u"
	if seen {
		v.selectionNoticeKey = "e"
	}
	return true
}

// selectionSeenRefusal answers the rules HEY's web app enables its bulk Seen and Unseen
// buttons by (haystack's bulk_actions_controller.js), empty when e (seen) or u (not seen)
// may act. Both want every selected thread in the Imbox, by each row's own box rather
// than the list's, since a label or a collection mixes boxes; a row whose box is not
// known counts as outside it. Both are off while an ignored thread is selected. Seen is
// off when every thread is seen already, and unseen when none is — a bubbled-up thread is
// not a seen one, as HEY's seen? has it.
func (v *mailView) selectionSeenRefusal(selection []mail.Posting, seen bool) string {
	selected, ignored, seenCount := len(selection), 0, 0
	for i := range selection {
		if v.boxKindOf(selection[i].BoxID) != hey.BoxKindImbox {
			return "Seen and unseen work on a selection only in the Imbox"
		}
		if selection[i].Muted {
			ignored++
		}
		if selection[i].Seen {
			seenCount++
		}
	}
	key := "unseen"
	if seen {
		key = "seen"
	}
	switch {
	case ignored > 0 && selected == 1:
		return "Stop ignoring this thread to mark it " + key
	case ignored == selected:
		return "Stop ignoring these threads to mark them " + key
	case ignored == 1:
		return "A selected thread is ignored — stop ignoring it to mark threads " + key
	case ignored > 0:
		return fmt.Sprintf("%d selected threads are ignored — stop ignoring them to mark threads %s", ignored, key)
	case seen && seenCount == selected && selected == 1:
		return "Thread is already seen"
	case seen && seenCount == selected:
		return "Selected threads are already seen"
	case !seen && seenCount == 0 && selected == 1:
		return "Thread is already unseen"
	case !seen && seenCount == 0:
		return "Selected threads are already unseen"
	}
	return ""
}

// bulkPostingAction runs fn over ids in one request and reports every one of them when
// HEY answers, so the list lands the effect on each row and, when the ids were the
// selection, lets go of them.
func (v *mailView) bulkPostingAction(label string, effect postingActionEffect, ids []int64, fromSelection bool, fn func() error) tea.Cmd {
	action := v.doPostingAction(label, effect, v.currentBoxID(), ids[0], fn)
	return func() tea.Msg {
		done, ok := action().(postingActionDoneMsg)
		if !ok {
			return nil
		}
		done.postingIDs = ids
		done.fromSelection = fromSelection
		return done
	}
}

// selectionHelpBindings is the help bar while a Space selection stands: the count, and
// only the keys that act on it. Every other thread action is refused until Escape
// clears the selection, so offering them would advertise keys that do nothing. e and u
// are shown only when they would act, the way HEY's web app hides its bulk Seen and
// Unseen buttons — which is also what keeps e off Previously Seen, whose threads are seen.
func (v *mailView) selectionHelpBindings(selected int) []helpBinding {
	count := v.vc.styles.helpDesc.Render(fmt.Sprintf("%d selected", selected))
	bindings := []helpBinding{{key: count}}
	selection := v.actionList().selectedPostings()
	if v.selectionSeenRefusal(selection, true) == "" {
		bindings = append(bindings, helpBinding{"e", "seen"})
	}
	if v.selectionSeenRefusal(selection, false) == "" {
		bindings = append(bindings, helpBinding{"u", "unseen"})
	}
	if v.trashOffered() {
		bindings = append(bindings, helpBinding{"t", "trash"})
	}
	bindings = append(bindings,
		helpBinding{"space/x", "toggle"},
		helpBinding{"esc", "clear"},
		helpBinding{"ctrl+b", "bulk reply"},
	)
	if v.lastBulkReplyID != 0 {
		bindings = append(bindings, helpBinding{"ctrl+u", "undo bulk reply"})
	}
	return modifiersLast(bindings)
}

// refuseForSelection keeps the one-thread actions off a list with a Space selection
// standing. The reader who selected rows means those rows, and running a move, a reply
// or a label on whatever the cursor happens to rest on would act on the wrong thread.
// Only t, e, u and Ctrl+B act on a selection so far; the rest have their own
// confirmation needs and come later. It reports whether it refused.
func (v *mailView) refuseForSelection() bool {
	if v.refuseForLostSelection() {
		return true
	}
	selected := len(v.actionList().selectedIDs())
	if selected == 0 {
		return false
	}
	v.notice = selectionRefusal(selected)
	v.selectionNotice = v.notice
	v.selectionNoticeKey = ""
	return true
}

func selectionRefusal(selected int) string {
	return fmt.Sprintf("%d %s selected — choose a bulk action or press Esc to clear", selected, threadNoun(selected))
}

// refuseForLostSelection holds back the one key that follows a selection going out from
// under the reader. Their threads left the list or went under the cover, and without the
// refusal e, u or t would act on the row under the cursor — a thread they never chose.
// It refuses once: by the next key the reader has seen the notice and means the cursor.
func (v *mailView) refuseForLostSelection() bool {
	list := v.actionList()
	if !list.selectionLost {
		return false
	}
	list.selectionLost = false
	v.notice = "The selected threads left the list — nothing was changed"
	v.selectionNotice = ""
	return true
}

// settleSelectionNotice keeps the refusal honest when the selection changes without a
// key going through HandleContentKey, which would have cleared it: Escape, a live re-read,
// an action landing. A count that no longer matches is replaced, a refusal of e or u is
// asked again of the selection as it now is, and a selection that is gone takes its
// refusal with it. Any other notice is left alone.
func (v *mailView) settleSelectionNotice() {
	if v.selectionNotice == "" {
		return
	}
	if v.notice != v.selectionNotice {
		v.selectionNotice = ""
		return
	}
	list := v.actionList()
	notice := ""
	switch selected := len(list.selectedIDs()); {
	case selected == 0:
	case v.selectionNoticeKey == "e" || v.selectionNoticeKey == "u":
		notice = v.selectionSeenRefusal(list.selectedPostings(), v.selectionNoticeKey == "e")
	default:
		notice = selectionRefusal(selected)
	}
	v.notice = notice
	v.selectionNotice = notice
}

// ClearSelection is the last thing Escape does on a mail list: once nothing ahead of it
// — a modal, an open thread, a read the reader is waiting on — has claimed the key, it
// lets go of the Space selection. It reports whether there was one to let go of.
func (v *mailView) ClearSelection() bool {
	if v.inThread || v.searchActive || v.bundleActive || v.requests.loading {
		return false
	}
	list := v.actionList()
	if len(list.selectedIDs()) == 0 && !list.selectionLost {
		return false
	}
	list.clearSelected()
	v.settleSelectionNotice()
	return true
}

func postingIDsOf(postings []mail.Posting) []int64 {
	ids := make([]int64, len(postings))
	for i := range postings {
		ids[i] = postings[i].ID
	}
	return ids
}

func threadNoun(count int) string {
	if count == 1 {
		return "thread"
	}
	return "threads"
}

// trashOffered reports whether the help bar shows t. A bundle row stands for one
// contact's stream rather than a thread, and HEY trashes through the thread — HEY's
// `remove_via_topic` skips a posting that has none — so trashing a bundle quietly does
// nothing while the list reports it gone. HEY's own web app never lets that happen: the
// Trash button is hidden the moment a bundle is in the selection. The bar drops the key
// for the same reason. An empty list keeps it, as it always has: there is nothing to
// refuse yet.
func (v *mailView) trashOffered() bool {
	return !v.inTrash() && bundlesIn(v.trashTargets()) == 0
}

func bundlesIn(postings []mail.Posting) int {
	bundles := 0
	for i := range postings {
		if postings[i].IsBundle {
			bundles++
		}
	}
	return bundles
}

// bundleTrashNotice says why t did nothing, and what to do about it when the rest of the
// selection could still go.
func bundleTrashNotice(bundles, targets int) string {
	subject := "A bundle cannot be trashed"
	if bundles > 1 {
		subject = fmt.Sprintf("%d bundles cannot be trashed", bundles)
	}
	if bundles == targets {
		return subject
	}
	return subject + " — deselect the bundle to trash the rest"
}

// actionBoxKind is the box kind a list row files out of, empty over a source that
// is not one of HEY's own boxes.
func (v *mailView) actionBoxKind() string {
	if source := v.actionSource(); source != nil {
		return source.BoxKind
	}
	return ""
}

// postingBoxKind is the box kind a posting files out of, taken from the posting's own
// box rather than the list showing it. A search, a label, a collection and a contact's
// threads all draw rows from several boxes at once, so the list's box says nothing
// about where any one row lives. Falls back to the list for a row HEY served without
// a box.
func (v *mailView) postingBoxKind(p mail.Posting) string {
	if kind := v.boxKindOf(p.BoxID); kind != "" {
		return kind
	}
	return v.actionBoxKind()
}

func (v *mailView) boxKindOf(boxID int64) string {
	if boxID == 0 {
		return ""
	}
	for i := range v.boxes {
		if v.boxes[i].Kind == mail.KindBox && v.boxes[i].ID == boxID {
			return v.boxes[i].BoxKind
		}
	}
	return ""
}

// postingAction runs key's action on p. fromBoxKind is the box kind the posting
// files out of — the list's own box for a row, the box the open thread lives in
// for a filing key pressed there — so a move to the box it is already in answers
// with a notice instead of a request.
func (v *mailView) postingAction(key string, p mail.Posting, fromBoxKind string) tea.Cmd {
	boxID := v.currentBoxID()

	switch key {
	// Only lowercase moves to Reply Later: Shift+L navigates to Labels, the
	// way Shift+K reaches Collections.
	case "l":
		return v.moveSelectedToKnownBox("Reply Later", hey.BoxKindLater, fromBoxKind, boxID, p.ID, func() error {
			return v.vc.sdk.Postings().MoveToReplyLater(v.vc.ctx, p.ID)
		})
	case "a", "A":
		return v.moveSelectedToKnownBox("Set Aside", hey.BoxKindSetAside, fromBoxKind, boxID, p.ID, func() error {
			return v.vc.sdk.Postings().MoveToSetAside(v.vc.ctx, p.ID)
		})
	case "e", "E":
		return v.doPostingAction("Thread marked as seen", postingActionSeen, boxID, p.ID, func() error {
			return v.vc.sdk.Postings().MarkSeen(v.vc.ctx, []int64{p.ID})
		})
	case "u", "U":
		if p.Muted {
			v.notice = "Stop ignoring this thread to mark it unseen"
			return nil
		}
		if !p.Seen && !p.BubbledUp {
			v.notice = "Thread is already unseen"
			return nil
		}
		return v.doPostingAction("Thread marked as unseen", postingActionUnseen, boxID, p.ID, func() error {
			return v.vc.sdk.Postings().MarkUnseen(v.vc.ctx, []int64{p.ID})
		})
	case "i", "I":
		return v.moveSelectedToImbox(fromBoxKind, boxID, p.ID)
	case "d", "D":
		return v.moveSelectedToKnownBox("The Feed", hey.BoxKindFeed, fromBoxKind, boxID, p.ID, func() error {
			return v.vc.sdk.Postings().MoveToFeed(v.vc.ctx, p.ID)
		})
	case "p", "P":
		return v.moveSelectedToKnownBox("Paper Trail", hey.BoxKindTrail, fromBoxKind, boxID, p.ID, func() error {
			return v.vc.sdk.Postings().MoveToPaperTrail(v.vc.ctx, p.ID)
		})
	case "t", "T":
		return v.doPostingAction("Thread moved to Trash", postingActionRemove, boxID, p.ID, func() error {
			return v.vc.sdk.Postings().MoveToTrash(v.vc.ctx, p.ID)
		})
	case "!":
		return v.doPostingAction("Thread marked as spam", postingActionRemove, boxID, p.ID, func() error {
			return v.vc.sdk.Postings().MarkSpam(v.vc.ctx, p.ID)
		})
	case "-":
		if p.Muted {
			v.notice = "Already ignoring thread"
			return nil
		}
		return v.doPostingAction("Thread ignored", postingActionIgnore, boxID, p.ID, func() error {
			return v.vc.sdk.Postings().Mute(v.vc.ctx, p.ID)
		})
	case "+":
		if !p.Muted {
			v.notice = "Thread is not ignored"
			return nil
		}
		return v.doPostingAction("Stopped ignoring thread", postingActionStopIgnoring, boxID, p.ID, func() error {
			return v.vc.sdk.Postings().Unmute(v.vc.ctx, p.ID)
		})
	case "r", "R":
		if p.TopicID == 0 {
			return v.openSelected()
		}
		return v.loadReplyContext(p.TopicID, p.Summary)
	case "f", "F":
		if p.TopicID == 0 {
			return v.openSelected()
		}
		return v.loadForwardContext(p.TopicID, p.Summary)
	}
	return nil
}

func (v *mailView) moveSelectedToImbox(fromBoxKind string, boxID, postingID int64) tea.Cmd {
	if source := v.imboxSource(); source != nil {
		imboxID := source.ID
		return v.moveSelectedToKnownBox("Imbox", hey.BoxKindImbox, fromBoxKind, boxID, postingID, func() error {
			return v.vc.sdk.Postings().Move(v.vc.ctx, imboxID, postingID)
		})
	}
	v.notice = "Imbox is unavailable"
	return nil
}

func (v *mailView) moveSelectedToKnownBox(name, kind, fromBoxKind string, boxID, postingID int64, fn func() error) tea.Cmd {
	// The destination is one of HEY's own box kinds, so the posting's kind answers
	// whether the move would do anything — a label or a collection carries none and
	// is never the destination.
	if fromBoxKind == kind {
		v.notice = "Already in " + name
		return nil
	}
	move := v.doPostingAction("Thread moved to "+name, v.boxMoveEffect(), boxID, postingID, fn)
	return func() tea.Msg {
		done, ok := move().(postingActionDoneMsg)
		if !ok {
			return nil
		}
		done.destinationKind = kind
		return done
	}
}

func (v *mailView) boxMoveEffect() postingActionEffect {
	if v.seenActive {
		return postingActionRemove
	}
	if isOrganizedMailSource(v.currentSourceKind()) {
		return postingActionNone
	}
	return postingActionRemove
}

func (v *mailView) doPostingAction(label string, effect postingActionEffect, boxID, postingID int64, fn func() error) tea.Cmd {
	sourceKind := v.currentSourceKind()
	seen := v.seenActive
	v.pendingMutations++
	return func() tea.Msg {
		err := fn()
		return postingActionDoneMsg{
			action:     label,
			boxID:      boxID,
			sourceKind: sourceKind,
			postingID:  postingID,
			effect:     effect,
			seen:       seen,
			err:        err,
		}
	}
}

func (v *mailView) finishMutation() {
	if v.pendingMutations > 0 {
		v.pendingMutations--
	}
}

// --- SDK type converters ---

// searchMatchToPosting makes a search match look like a posting, so the results list is
// the same list as a box's. A match names its own topic, where a posting only carries the
// URL of one, and the entry that matched is the row's date, excerpt and sender.
func searchMatchToPosting(match generated.SearchMatch) mail.Posting {
	// A search match is sanitized here as a posting is in mail.NewPosting: it is a row
	// in the same list.
	posting := mail.Posting{
		ID:        match.PostingId,
		TopicID:   match.Topic.Id,
		Name:      terminal.SanitizeLine(match.Topic.Name),
		CreatedAt: match.Topic.UpdatedAt,
		Creator: mail.Contact{
			ID:           match.Topic.Creator.Id,
			Name:         terminal.SanitizeLine(match.Topic.Creator.Name),
			EmailAddress: terminal.SanitizeLine(match.Topic.Creator.EmailAddress),
		},
	}
	if len(match.Entries) > 0 {
		entry := match.Entries[0]
		posting.CreatedAt = entry.CreatedAt
		posting.Summary = terminal.SanitizeLine(entry.Summary)
		posting.AlternativeSenderName = terminal.SanitizeLine(entry.AlternativeSenderName)
		posting.Creator = mail.Contact{
			ID:           entry.Creator.Id,
			Name:         terminal.SanitizeLine(entry.Creator.Name),
			EmailAddress: terminal.SanitizeLine(entry.Creator.EmailAddress),
		}
	}
	return posting
}

// --- Fetch commands ---

func (v *mailView) fetchSources(requestID uint64) tea.Cmd {
	return func() tea.Msg {
		result, err := v.vc.sdk.Boxes().List(v.vc.ctx)
		if err != nil {
			return errMsg{err}
		}
		var sdkBoxes []generated.Box
		if result != nil {
			sdkBoxes = *result
		}
		sources := make([]mail.Source, 0, len(sdkBoxes))
		for _, box := range sdkBoxes {
			sources = append(sources, mail.ListedBoxSource(box))
		}

		folders, folderErr := internalfolders.List(v.vc.ctx, v.vc.sdk)
		if folderErr == nil {
			for _, label := range folders {
				sources = append(sources, mail.Source{Kind: mail.KindFolder, ID: label.ID, Name: label.Name, AppURL: label.AppURL})
			}
		}
		collections, collectionErr := v.vc.sdk.Collections().List(v.vc.ctx)
		if collectionErr == nil && collections != nil {
			for _, collection := range *collections {
				sources = append(sources, mail.Source{Kind: mail.KindCollection, ID: collection.Id, Name: collection.Name, AppURL: collection.AppUrl})
			}
		}
		message := mailSourcesLoadedMsg{requestID: requestID, sources: sources, folderErr: folderErr, collectionErr: collectionErr}
		if screener, err := v.vc.sdk.Clearances().Summary(v.vc.ctx); err == nil && screener != nil {
			message.screenerCount = int(screener.PendingClearancesCount)
			message.screenerStream = screener.SignedStreamName
		}
		return message
	}
}

func (v *mailView) refreshScreenerCount() tea.Cmd {
	return func() tea.Msg {
		summary, err := v.vc.sdk.Clearances().Summary(v.vc.ctx)
		if err != nil {
			return screenerCountLoadedMsg{err: err}
		}
		if summary == nil {
			return screenerCountLoadedMsg{}
		}
		return screenerCountLoadedMsg{
			count:          int(summary.PendingClearancesCount),
			screenerStream: summary.SignedStreamName,
		}
	}
}

func (v *mailView) fetchPostings(ctx context.Context, requestID uint64, source mail.Source, page string) tea.Cmd {
	return func() tea.Msg {
		postings, nextPage, err := v.readPostingsPage(ctx, source, page)
		return postingsLoadedMsg{
			requestID: requestID, boxID: source.ID, sourceKind: source.Kind,
			postings: postings, nextPage: nextPage, err: err,
		}
	}
}

// fetchMorePostings reads the page below the list, in the growing lane and without the
// spinner: what the reader is looking at is already on screen.
func (v *mailView) fetchMorePostings(ctx context.Context, requestID uint64, source mail.Source, page string) tea.Cmd {
	return func() tea.Msg {
		postings, nextPage, err := v.readPostingsPage(ctx, source, page)
		return postingsAppendedMsg{
			requestID: requestID, boxID: source.ID, sourceKind: source.Kind,
			postings: postings, nextPage: nextPage, err: err,
		}
	}
}

// fetchBoxRefresh re-reads the top page of a box for the live update. It reads that and
// nothing else: the pages the reader scrolled down to, a search and a thread all stay as
// they were.
func (v *mailView) fetchBoxRefresh(ctx context.Context, requestID uint64, source mail.Source) tea.Cmd {
	return func() tea.Msg {
		postings, nextPage, err := v.readPostingsPage(ctx, source, "")
		return postingsRefreshedMsg{
			requestID: requestID, boxID: source.ID, sourceKind: source.Kind,
			postings: postings, nextPage: nextPage, err: err,
		}
	}
}

// readPostingsPage reads one page of a source and answers the cursor for the page after
// it, empty once the source has nothing more to give. An empty page reads the first one.
// Which endpoint that is is internal/mail's business: a box is read on its own route,
// where HEY's ordering for it lives.
func (v *mailView) readPostingsPage(ctx context.Context, source mail.Source, page string) ([]mail.Posting, string, error) {
	read, err := mail.ReadPage(ctx, v.vc.sdk, source, page)
	if err != nil {
		return nil, "", err
	}
	postings := mail.Postings(read.Postings)
	if source.Kind == mail.KindTrash {
		for i := range postings {
			postings[i].TopicID = read.Postings[i].Id
		}
	}
	return postings, read.Cursor, nil
}

func (v *mailView) fetchSearchResults(ctx context.Context, requestID uint64, query string, page int) tea.Cmd {
	return func() tea.Msg {
		postings, nextPage, err := v.readSearchPage(ctx, query, page)
		return searchResultsLoadedMsg{requestID: requestID, query: query, postings: postings, nextPage: nextPage, err: err}
	}
}

// fetchMoreSearchResults reads the page of matches below the ones on screen, in the growing
// lane and without the spinner.
func (v *mailView) fetchMoreSearchResults(ctx context.Context, requestID uint64, query string, page int) tea.Cmd {
	return func() tea.Msg {
		postings, nextPage, err := v.readSearchPage(ctx, query, page)
		return searchResultsAppendedMsg{requestID: requestID, query: query, postings: postings, nextPage: nextPage, err: err}
	}
}

// readSearchPage reads one page of matches and answers the number of the page after it,
// zero once the search has nothing more to give. Search numbers its pages where a box
// cursors them, so this is a page number rather than a token.
func (v *mailView) readSearchPage(ctx context.Context, query string, page int) ([]mail.Posting, int, error) {
	results, err := v.vc.sdk.Search().SearchPage(ctx, hey.SearchParams{Query: query, Page: max(page, 1)})
	if err != nil {
		return nil, 0, err
	}
	var matches []generated.SearchMatch
	if results != nil && results.Result != nil {
		matches = results.Result.Matches
	}
	postings := make([]mail.Posting, 0, len(matches))
	for _, match := range matches {
		postings = append(postings, searchMatchToPosting(match))
	}
	nextPage := 0
	if results != nil {
		nextPage = results.NextPage
	}
	return postings, nextPage, nil
}

func (v *mailView) fetchBundle(ctx context.Context, requestID uint64, boxID, postingID int64) tea.Cmd {
	return func() tea.Msg {
		postings, title, nextPage, err := v.readBundlePage(ctx, postingID, "")
		return bundleLoadedMsg{requestID: requestID, boxID: boxID, postingID: postingID, title: title, postings: postings, nextPage: nextPage, err: err}
	}
}

// fetchMoreBundlePostings reads the page of the bundle below the ones on screen, in the
// growing lane and without the spinner.
func (v *mailView) fetchMoreBundlePostings(ctx context.Context, requestID uint64, postingID int64, cursor string) tea.Cmd {
	return func() tea.Msg {
		postings, _, nextPage, err := v.readBundlePage(ctx, postingID, cursor)
		return bundleAppendedMsg{requestID: requestID, postingID: postingID, postings: postings, nextPage: nextPage, err: err}
	}
}

// readBundlePage reads one page of the unseen threads a bundle posting groups, titled
// the way the web app titles its bundle view.
func (v *mailView) readBundlePage(ctx context.Context, postingID int64, cursor string) ([]mail.Posting, string, string, error) {
	page, err := v.vc.sdk.Postings().BundleUnseenPage(ctx, postingID, cursor)
	if err != nil {
		return nil, "", "", err
	}
	return mail.Postings(page.Postings), "New from " + terminal.SanitizeLine(page.Contact.Name), page.NextPage, nil
}

func (v *mailView) fetchSeenPostings(ctx context.Context, requestID uint64) tea.Cmd {
	return func() tea.Msg {
		postings, nextPage, err := v.readSeenPage(ctx, "")
		return seenLoadedMsg{requestID: requestID, postings: postings, nextPage: nextPage, err: err}
	}
}

// fetchMoreSeenPostings reads the page of seen threads below the ones on screen, in the
// growing lane and without the spinner.
func (v *mailView) fetchMoreSeenPostings(ctx context.Context, requestID uint64, cursor string) tea.Cmd {
	return func() tea.Msg {
		postings, nextPage, err := v.readSeenPage(ctx, cursor)
		return seenAppendedMsg{requestID: requestID, postings: postings, nextPage: nextPage, err: err}
	}
}

// readSeenPage reads one page of the Imbox's Previously Seen threads on their own
// route, where HEY orders them by when they were seen.
func (v *mailView) readSeenPage(ctx context.Context, cursor string) ([]mail.Posting, string, error) {
	page, err := mail.ReadSeenPage(ctx, v.vc.sdk, cursor)
	if err != nil {
		return nil, "", err
	}
	return mail.Postings(page.Postings), page.Cursor, nil
}

func (v *mailView) fetchContactThreads(ctx context.Context, requestID uint64, boxID, contactID int64) tea.Cmd {
	return func() tea.Msg {
		postings, title, nextPage, err := v.readContactThreadsPage(ctx, contactID, "")
		return bundleLoadedMsg{requestID: requestID, boxID: boxID, contactID: contactID, title: title, postings: postings, nextPage: nextPage, err: err}
	}
}

// fetchMoreContactThreads reads the page of the contact's threads below the ones on
// screen, in the growing lane and without the spinner.
func (v *mailView) fetchMoreContactThreads(ctx context.Context, requestID uint64, contactID int64, cursor string) tea.Cmd {
	return func() tea.Msg {
		postings, _, nextPage, err := v.readContactThreadsPage(ctx, contactID, cursor)
		return bundleAppendedMsg{requestID: requestID, contactID: contactID, postings: postings, nextPage: nextPage, err: err}
	}
}

// readContactThreadsPage reads one page of the threads a contact is on, titled with
// HEY's own heading for the list.
func (v *mailView) readContactThreadsPage(ctx context.Context, contactID int64, cursor string) ([]mail.Posting, string, string, error) {
	page, err := v.vc.sdk.Contacts().ThreadsPage(ctx, contactID, cursor)
	if err != nil {
		return nil, "", "", err
	}
	title := terminal.SanitizeLine(page.Contact.EntriesTitle)
	if title == "" {
		title = "All threads with " + terminal.SanitizeLine(page.Contact.Name)
	}
	return mail.Postings(page.Contact.Postings), title, page.NextPage, nil
}

// tuiThreadLimits is what the TUI reads a thread within: threadload's defaults, at the
// TUI's own concurrency.
var tuiThreadLimits = func() threadload.Limits {
	limits := threadload.DefaultLimits
	limits.Concurrency = maxConcurrentMessageFetches
	return limits
}()

// fetchTopic reads a whole thread through threadload — every page of the index, every
// body within the limits. Image URLs are handed off for a separate read. A
// thread read only in part is shown with a notice rather than refused: the reader is
// looking at it, and can see what is missing.
func (v *mailView) fetchTopic(ctx context.Context, requestID uint64, boxID, topicID, postingID int64, title string) tea.Cmd {
	return func() tea.Msg {
		thread, err := threadload.Load(ctx, threadload.NewSDKSource(v.vc.sdk), threadload.Request{
			TopicID: topicID,
			Hydrate: true,
			Limits:  tuiThreadLimits,
		})
		if err != nil {
			return topicLoadedMsg{requestID: requestID, boxID: boxID, topicID: topicID, title: title, err: err}
		}
		if len(thread.Entries) == 0 {
			return topicLoadedMsg{requestID: requestID, boxID: boxID, topicID: topicID, title: title, err: fmt.Errorf("topic %d returned no data", topicID)}
		}

		entries := make([]mail.Entry, len(thread.Entries))
		var attachments []messageAttachment
		var imageURLs []string
		// Only a terminal that can draw the images pays for finding them.
		wantImages := v.vc.imageRenderer.protocol() == imageProtocolKitty && v.vc.imageFetcher != nil
		for i, loaded := range thread.Entries {
			entries[i] = mail.LoadedEntry(loaded)
			if loaded.Message == nil {
				continue
			}
			for position, attachment := range htmlutil.ExtractAttachments(loaded.Message.Content) {
				attachments = append(attachments, messageAttachment{
					ID:          fmt.Sprintf("%d:%d", loaded.Entry.Id, position+1),
					MessageID:   loaded.Entry.Id,
					Filename:    attachment.Filename,
					ContentType: attachment.ContentType,
					ByteSize:    attachment.ByteSize,
					URL:         attachment.URL,
				})
			}
			if wantImages {
				imageURLs = append(imageURLs, extractImageURLs(loaded.Message.Content)...)
			}
			// The loader's copy is released once the entry has what it shows.
			thread.Entries[i].Message = nil
		}

		if title == "" {
			title = entries[0].Summary
		}

		return topicLoadedMsg{
			requestID:   requestID,
			boxID:       boxID,
			topicID:     topicID,
			postingID:   postingID,
			title:       title,
			entries:     entries,
			attachments: attachments,
			imageURLs:   imageURLs,
			notice:      thread.Notice(tuiThreadLimits),
			complete:    thread.Complete(),
		}
	}
}

// --- Entry rendering ---

// renderEntries renders the thread's messages and returns the content along
// with the line each message header starts on, for j/k jumps.
func (v *mailView) renderEntries(entries []mail.Entry) (string, []int) {
	rendered, offsets, _, _ := v.renderEntriesWithLinks(entries)
	return rendered, offsets
}

func (v *mailView) renderEntriesWithLinks(entries []mail.Entry) (string, []int, []mailLink, []mailLinkBody) {
	var b strings.Builder
	offsets := make([]int, 0, len(entries))
	lineCount := 0
	links := []mailLink{}
	bodies := []mailLinkBody{}
	write := func(s string) {
		b.WriteString(s)
		lineCount += strings.Count(s, "\n")
	}
	sepWidth := max(v.vc.width-4, 40)
	sep := v.vc.styles.separator.Render(strings.Repeat("─", sepWidth))

	// The subject heads the thread, centered over the first message the way
	// the web app titles a topic.
	if subject := terminal.SanitizeLine(v.topicName); subject != "" {
		centered := lipgloss.NewStyle().Width(sepWidth).Align(lipgloss.Center).Foreground(colorBright).Bold(true).
			Render(truncateStr(subject, sepWidth))
		write(centered + "\n\n")
	}

	for i, e := range entries {
		if i > 0 {
			write(sep + "\n")
		}
		offsets = append(offsets, lineCount)

		from := e.Creator.Name
		if from == "" {
			from = e.Creator.EmailAddress
		}
		if e.AlternativeSenderName != "" {
			from = e.AlternativeSenderName
		}
		if e.Sender.EmailAddress != "" {
			from = e.Sender.EmailAddress
			if e.Sender.Name != "" {
				from = fmt.Sprintf("%s <%s>", terminal.SanitizeLine(e.Sender.Name), terminal.SanitizeLine(e.Sender.EmailAddress))
			}
		}

		// A note or a share notice was never emailed, so it is headed by what it is
		// rather than by a From line that reads as mail that went out.
		heading := v.vc.styles.entryFrom.Render(terminal.SanitizeLine(from))
		date := v.vc.styles.entryDate.Render(formatDisplayDateTime(e.CreatedAt))
		if label, tag, internal := mail.InternalEntryLabel(e.Kind, terminal.SanitizeLine(from)); internal {
			heading = v.vc.styles.entryFrom.Render(label)
			date += v.vc.styles.entryDate.Render("  · " + tag)
		}

		// Each arm below opens with a blank line, which is what separates the header
		// from whatever follows it. The summary is HEY's ~105-character preview of the
		// body, so it stands in only where HEY served no body at all — the same ladder
		// as printThreadStyled in internal/cmd/topic.go. Printed beside a body it repeats
		// the message's opening line; printed for a body that was read and rendered to
		// nothing, or for one that was not read, it passes a preview off as the message.
		write(fmt.Sprintf("%s  %s\n", heading, date))
		switch {
		case !e.Body.IsEmpty():
			linked := markdown.RenderLinked(e.Body, sepWidth, -1)
			bodyStartLine := lineCount + 1
			bodyText := v.vc.styles.entryBody.Render(linked.Text)
			bodyIndex := len(bodies)
			var runs []markdown.LinkTextRun
			for _, link := range linked.Links {
				runs = append(runs, link.TextRuns...)
			}
			bodies = append(bodies, mailLinkBody{entry: i, start: bodyStartLine, lines: strings.Split(bodyText, "\n"), linkRuns: runs})
			for i, occurrence := range linked.Links {
				key := fmt.Sprintf("%d\x00%d\x00%s", e.ID, i, occurrence.Destination)
				links = append(links, mailLink{
					destination: occurrence.Destination,
					startLine:   bodyStartLine + occurrence.StartLine,
					endLine:     bodyStartLine + occurrence.EndLine,
					body:        bodyIndex,
					occurrence:  i,
					textRuns:    occurrence.TextRuns,
					key:         key,
				})
			}
			write("\n" + bodyText + "\n")
		case e.BodyState == string(threadload.StateHydrated):
			write("\n" + v.vc.styles.entryDate.Render("(empty body)") + "\n")
		case e.BodyState == string(threadload.StateBodyless) && e.Summary != "":
			write("\n" + terminal.SanitizeLine(e.Summary) + "\n")
		case e.BodyState == string(threadload.StateBodyless):
			write("\n" + v.vc.styles.entryDate.Render("(no body)") + "\n")
		default:
			write("\n" + v.vc.styles.entryDate.Render("(body not read: "+e.BodyState+")") + "\n")
		}
		entryAttachments := attachmentsForMessage(v.attachments, e.ID)
		if panel := renderAttachmentPanel(entryAttachments, selectedAttachmentForMessage(v.attachments, v.attachmentCursor, e.ID)); panel != "" {
			write("\n" + panel + "\n")
		}
		write("\n")
	}

	return b.String(), offsets, links, bodies
}
