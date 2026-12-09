package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/terminal"
)

// --- Screener messages ---

type screenerPendingLoadedMsg struct {
	requestID uint64
	rows      []screenerRow
	count     int
	nextPage  string
	err       error
}

// screenerPendingRefreshedMsg is the top of the queue read again after someone arrived in
// or left The Screener while it was open. Its own lane, so it can never be taken for a
// page the user asked for, and the rows land under the cursor rather than replacing it.
type screenerPendingRefreshedMsg struct {
	requestID uint64
	rows      []screenerRow
	count     int
	nextPage  string
	err       error
}

type screenerScreenedLoadedMsg struct {
	requestID uint64
	rows      []screenerRow
	nextPage  string
	err       error
}

// screenerRowsAppendedMsg is the page below the one on screen in either pane, read because
// the reader scrolled towards the bottom of it. count is only answered for the queue.
type screenerRowsAppendedMsg struct {
	requestID uint64
	tab       screenerTab
	rows      []screenerRow
	count     int
	nextPage  string
	err       error
}

type screenerDecisionDoneMsg struct {
	clearanceID int64
	name        string
	status      generated.ClearanceStatus
	err         error
}

type screenerClearedMsg struct{ err error }

// screenerClosedMsg asks the app to put the mail view back on screen. toImbox is set when
// the reader emptied The Screener: with nobody left to decide on, it goes back to the
// Imbox, the way the web app does, rather than to whichever box it was opened over.
type screenerClosedMsg struct{ toImbox bool }

// --- Screener panes ---

type screenerTab int

const (
	screenerPendingTab screenerTab = iota
	screenerHistoryTab
)

var screenerTabItems = []navItem{
	{label: "The Screener"},
	{label: "Screener History"},
}

// screenerRow is one sender in either pane: someone waiting to be screened, or
// someone already screened in or out.
type screenerRow struct {
	id       int64
	entryID  int64 // the most recent email they sent, which space previews; pending rows only
	name     string
	email    string
	subject  string // subject of what they sent, or the address they write from; pending rows only
	summary  string // excerpt of what they sent; pending rows only
	trailing string // when they wrote, or the decision and when it was made
	verdict  string // the decision alone ("Screened in"), a prefix of trailing; empty while pending
	approved bool   // the decision was to screen them in
	denied   bool   // the decision was to screen them out
}

type screenerPane struct {
	rows   []screenerRow
	cursor int
	scroll int
	paging listPaging
	loaded bool
}

func (p *screenerPane) setRows(rows []screenerRow, nextPage string) {
	p.rows = rows
	p.cursor = 0
	p.scroll = 0
	p.loaded = true
	p.paging.read(screenerRowIDs(rows), nextPage)
}

// growRows adds the page below the one at the bottom of the pane, skipping anyone it
// already shows: a sender whose place in the ordering changed between two reads would
// otherwise turn up twice.
func (p *screenerPane) growRows(more []screenerRow, nextPage string) {
	grown := p.rows
	shown := screenerRowIDs(p.rows)
	for _, row := range more {
		if _, alreadyShown := shown[row.id]; !alreadyShown {
			grown = append(grown, row)
		}
	}
	p.keepPlaceIn(grown)
	p.paging.grew(len(more), nextPage)
}

// refreshHead replaces the top page of the pane with a newly read one and leaves the pages
// below it as they were read. A sender who has left the top page goes with it rather than
// sinking into the rows underneath.
func (p *screenerPane) refreshHead(head []screenerRow, nextPage string) {
	fresh := screenerRowIDs(head)
	refreshed := append([]screenerRow(nil), head...)
	for _, row := range p.rows {
		_, wasInHead := p.paging.headIDs[row.id]
		_, isInHead := fresh[row.id]
		if !wasInHead && !isInHead {
			refreshed = append(refreshed, row)
		}
	}
	p.keepPlaceIn(refreshed)
	p.paging.refreshed(fresh, nextPage)
}

func screenerRowIDs(rows []screenerRow) map[int64]struct{} {
	ids := make(map[int64]struct{}, len(rows))
	for _, row := range rows {
		ids[row.id] = struct{}{}
	}
	return ids
}

// keepPlaceIn puts the pane on a newly assembled set of rows while someone is working
// through it: the cursor stays on the sender it was on, and the window stays where it was.
// A sender who has been dealt with elsewhere takes the cursor with them.
func (p *screenerPane) keepPlaceIn(rows []screenerRow) {
	var cursorID int64
	if row := p.selected(); row != nil {
		cursorID = row.id
	}

	p.rows = rows
	p.loaded = true
	p.cursor = 0
	for index := range p.rows {
		if p.rows[index].id == cursorID {
			p.cursor = index
			break
		}
	}
	p.scroll = min(p.scroll, max(len(p.rows)-1, 0))
}

func (p *screenerPane) selected() *screenerRow {
	if p.cursor < 0 || p.cursor >= len(p.rows) {
		return nil
	}
	return &p.rows[p.cursor]
}

// remove takes a sender the pane has finished with out of it. The window comes with them:
// screening off the bottom of a queue the reader has scrolled down would otherwise leave
// the window past the last row, drawing nothing at all where the rows were.
func (p *screenerPane) remove(id int64) {
	for index, row := range p.rows {
		if row.id != id {
			continue
		}
		p.rows = append(p.rows[:index], p.rows[index+1:]...)
		if p.cursor >= len(p.rows) && p.cursor > 0 {
			p.cursor--
		}
		p.scroll = min(p.scroll, p.cursor)
		return
	}
}

func (p *screenerPane) moveUp(visible int) {
	if p.cursor > 0 {
		p.cursor--
		p.ensureVisible(visible)
	}
}

func (p *screenerPane) moveDown(visible int) {
	if p.cursor < len(p.rows)-1 {
		p.cursor++
		p.ensureVisible(visible)
	}
}

func (p *screenerPane) pageDown(visible int) {
	p.cursor, p.scroll = pageBy(p.cursor, p.scroll, visible, len(p.rows), 1)
}

func (p *screenerPane) pageUp(visible int) {
	p.cursor, p.scroll = pageBy(p.cursor, p.scroll, visible, len(p.rows), -1)
}

func (p *screenerPane) ensureVisible(visible int) {
	if p.cursor < p.scroll {
		p.scroll = p.cursor
	}
	if p.cursor >= p.scroll+visible {
		p.scroll = p.cursor - visible + 1
	}
}

// --- Screener view ---

// screenerView is the full-screen Screener, opened with ctrl+s from the mail list.
// It captures every key while it is open, so it is a place you are in rather than a
// picker layered over the mail list.
type screenerView struct {
	vc *viewContext

	tab     screenerTab
	pending screenerPane
	history screenerPane

	pendingCount    int
	confirmingClear bool
	emphaticNo      bool // undocumented Shift+F toggle: "No" becomes "Fuck no!"
	notice          string
	loading         bool
	requestID       uint64
	liveRequestID   uint64 // identifies the only live re-read allowed to update the queue
	moreRequestID   uint64 // identifies the only page-below read allowed to grow a pane
	mutations       int
	decided         bool // the reader has screened someone since opening; only then does emptying close

	preview          *screenerPreview // space's full look at a sender's email, nil when closed
	previewRequestID uint64           // identifies the only preview read allowed to fill it
}

func newScreenerView(vc *viewContext) *screenerView {
	return &screenerView{vc: vc}
}

func (v *screenerView) Init() tea.Cmd {
	v.notice = ""
	v.confirmingClear = false
	v.closePreview()
	v.decided = false
	v.tab = screenerPendingTab
	return v.requestPending()
}

// Restyle renders an open preview again; the rows are plain and styled on every View.
func (v *screenerView) Restyle() {
	if v.preview != nil {
		v.preview.width = 0
	}
}

// Update lands a message and then asks the one question every path shares: did the
// reader's own decisions leave nobody waiting? An empty Screener has nothing left to show,
// so it goes back to the Imbox the way the web app does. Asking after every message
// rather than in each handler is what catches the orders they can land in — a decision
// racing a clear, a page below, or a live re-read that is the first to say the queue is empty.
func (v *screenerView) Update(msg tea.Msg) (tea.Cmd, bool) {
	cmd, handled := v.update(msg)
	if !handled || !v.decided || !v.emptied() {
		return cmd, handled
	}
	// Whatever The Screener had to say — a decision or a clear that failed while the
	// other emptied the queue — would close with it, so it goes over the Imbox instead.
	if v.notice != "" {
		cmd = tea.Batch(cmd, notify(v.notice))
		v.notice = ""
	}
	return tea.Batch(cmd, v.closeToImbox()), true
}

func (v *screenerView) update(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case screenerPreviewLoadedMsg:
		v.previewLoaded(msg)
		return nil, true

	case screenerPendingLoadedMsg:
		if msg.requestID != v.requestID {
			return nil, true
		}
		v.loading = false
		if msg.err != nil {
			v.notice = errorNotice("Could not load The Screener", msg.err)
			return nil, true
		}
		v.pendingCount = msg.count
		v.pending.setRows(msg.rows, msg.nextPage)
		return v.loadMoreRows(), true

	case screenerPendingRefreshedMsg:
		if msg.requestID != v.liveRequestID || v.tab != screenerPendingTab {
			return nil, true
		}
		if msg.err != nil {
			v.notice = errorNotice("Could not refresh The Screener", msg.err)
			return nil, true
		}
		v.pendingCount = msg.count
		v.pending.refreshHead(msg.rows, msg.nextPage)
		v.pending.ensureVisible(v.visibleRows())
		return nil, true

	case screenerScreenedLoadedMsg:
		if msg.requestID != v.requestID {
			return nil, true
		}
		v.loading = false
		if msg.err != nil {
			v.notice = errorNotice("Could not load Screener History", msg.err)
			return nil, true
		}
		v.history.setRows(msg.rows, msg.nextPage)
		return v.loadMoreRows(), true

	case screenerRowsAppendedMsg:
		if msg.requestID != v.moreRequestID || msg.tab != v.tab {
			return nil, true
		}
		pane := v.pane()
		pane.paging.loading = false
		if msg.err != nil {
			v.notice = errorNotice("Could not load more senders", msg.err)
			return nil, true
		}
		if msg.tab == screenerPendingTab {
			v.pendingCount = msg.count
		}
		pane.growRows(msg.rows, msg.nextPage)
		return v.loadMoreRows(), true

	case screenerDecisionDoneMsg:
		if v.mutations > 0 {
			v.mutations--
		}
		if msg.err != nil {
			v.notice = errorNotice("Could not screen "+msg.name, msg.err)
			return nil, true
		}
		v.pending.remove(msg.clearanceID)
		v.pendingCount = max(v.pendingCount-1, 0)
		v.history.loaded = false
		v.decided = true
		// A sender being dealt with can uncover the bottom of the queue, so the senders
		// behind them come up rather than leaving an empty pane with a count over it.
		return tea.Batch(notify(msg.name+" "+screenedVerb(msg.status)), v.loadMoreRows()), true

	case screenerClearedMsg:
		if v.mutations > 0 {
			v.mutations--
		}
		if msg.err != nil {
			v.notice = errorNotice("Could not clear The Screener", msg.err)
			return nil, true
		}
		v.pending.setRows(nil, "")
		v.pendingCount = 0
		v.decided = true
		return notify("The Screener is clearing. Everyone waiting will be asked about again on their next email."), true
	}
	if v.preview != nil && v.preview.find.editing {
		return v.preview.find.update(msg), true
	}
	return nil, false
}

func (v *screenerView) View() string {
	if v.confirmingClear {
		return v.clearConfirmationView()
	}
	if v.preview != nil {
		return v.previewView()
	}

	var b strings.Builder
	if v.notice != "" {
		b.WriteString(v.vc.styles.title.Render(truncateStr(v.notice, max(v.vc.width, 1))) + "\n")
	}
	b.WriteString(v.explanation() + "\n")

	pane := v.pane()
	if len(pane.rows) == 0 {
		b.WriteString(lipgloss.NewStyle().Foreground(colorMuted).Render("  " + v.emptyMessage()))
		return b.String()
	}
	b.WriteString(renderScreenerRows(pane, v.visibleRows(), v.vc.width))
	if pane.paging.loading {
		b.WriteString(lipgloss.NewStyle().Foreground(colorMuted).Render("  Loading more…"))
	}
	return b.String()
}

// CapturingInput keeps every key inside the Screener while it is open.
func (v *screenerView) CapturingInput() bool { return true }

func (v *screenerView) AccountSwitchBlocked() bool { return v.mutations > 0 }

func (v *screenerView) HelpBindings() []helpBinding {
	if v.confirmingClear {
		return []helpBinding{
			{"y", "clear all unscreened email"},
			{"n/esc", "cancel"},
		}
	}
	if v.preview != nil {
		if v.preview.find.editing {
			return v.preview.find.helpBindings()
		}
		closeKey := "space/esc"
		if v.preview.find.query != "" {
			closeKey = "space/q"
		}
		bindings := []helpBinding{
			{"↑↓", "scroll"},
			{"pgup/pgdown", "page up/down"},
			{closeKey, "close preview"},
		}
		if v.preview.find.query == "" {
			bindings = append(bindings, helpBinding{key: v.screenQuestion()})
		} else {
			bindings = append(bindings, helpBinding{"y", "screen in"})
		}
		return append(bindings, v.preview.find.helpBindings()...)
	}
	bindings := []helpBinding{{"↑↓", "navigate"}, {"pgup/pgdown", "page up/down"}, {"j/k", "next/previous row"}}
	if v.tab == screenerPendingTab {
		bindings = append(bindings,
			helpBinding{key: v.screenQuestion()},
			helpBinding{"space", "preview"},
			helpBinding{"tab", "screener history"},
		)
	} else {
		bindings = append(bindings, helpBinding{"tab", "the screener"})
	}
	bindings = append(bindings, helpBinding{"X", "clear all"})
	return append(bindings, helpBinding{"esc/q", "back to mail"})
}

// screenQuestion renders the screening prompt for the help bar: the question
// in chrome, then Yes and No as keys with their hotkey letters underlined.
func (v *screenerView) screenQuestion() string {
	question := v.vc.styles.helpDesc.Render("Want to get emails from them?")
	yes := renderNavLabel("Yes", "Y", v.vc.styles.helpKey)
	noLabel := "No"
	if v.emphaticNo {
		noLabel = "Fuck no!"
	}
	no := renderNavLabel(noLabel, "N", v.vc.styles.helpKey)
	return question + " " + yes + " " + no
}

func (v *screenerView) SubnavItems() ([]navItem, int, string, bool) {
	label := "The Screener"
	if v.tab == screenerHistoryTab {
		label = "Screener History"
	} else if v.pendingCount > 0 {
		label = fmt.Sprintf("The Screener (%d)", v.pendingCount)
	}
	return screenerTabItems, int(v.tab), label, true
}

func (v *screenerView) SubnavLeft() tea.Cmd  { return v.switchTab(screenerPendingTab) }
func (v *screenerView) SubnavRight() tea.Cmd { return v.switchTab(screenerHistoryTab) }

func (v *screenerView) HandleContentKey(msg tea.KeyPressMsg) tea.Cmd {
	if v.confirmingClear {
		return v.handleClearConfirmationKey(msg)
	}
	if v.preview != nil {
		return v.handlePreviewKey(msg)
	}

	key := msg.String()
	if key == "F" {
		v.emphaticNo = !v.emphaticNo
		return nil
	}
	switch msg.Key().Code {
	case tea.KeyEscape:
		return v.close()
	case tea.KeyTab:
		return v.switchTab(v.otherTab())
	case tea.KeyUp:
		v.pane().moveUp(v.visibleRows())
		return nil
	case tea.KeyDown:
		v.pane().moveDown(v.visibleRows())
		return v.loadMoreRows()
	case tea.KeyPgUp:
		v.pane().pageUp(v.visibleRows())
		return nil
	case tea.KeyPgDown:
		v.pane().pageDown(v.visibleRows())
		return v.loadMoreRows()
	}

	switch key {
	case "q":
		return v.close()
	case "k":
		v.pane().moveUp(v.visibleRows())
	case "j":
		v.pane().moveDown(v.visibleRows())
		return v.loadMoreRows()
	case "y", "i":
		return v.screen(hey.ClearanceApproved)
	case "n":
		return v.screen(hey.ClearanceDenied)
	case "space", " ":
		return v.openPreview()
	case "X":
		v.confirmingClear = true
		v.notice = ""
	}
	return nil
}

// InThread reports the Screener as a detail view so the app treats it as a place
// you are inside of rather than a list row.
func (v *screenerView) InThread() bool { return true }

func (v *screenerView) ExitThread() {}

func (v *screenerView) Loading() bool { return v.loading }

func (v *screenerView) Resize(int, int) {
	v.pane().ensureVisible(v.visibleRows())
}

func (v *screenerView) pane() *screenerPane {
	if v.tab == screenerHistoryTab {
		return &v.history
	}
	return &v.pending
}

func (v *screenerView) otherTab() screenerTab {
	if v.tab == screenerHistoryTab {
		return screenerPendingTab
	}
	return screenerHistoryTab
}

func (v *screenerView) switchTab(tab screenerTab) tea.Cmd {
	if tab == v.tab {
		return nil
	}
	v.tab = tab
	v.notice = ""
	v.pane().ensureVisible(v.visibleRows())
	if v.pane().loaded {
		return nil
	}
	if v.tab == screenerHistoryTab {
		return v.requestScreened()
	}
	return v.requestPending()
}

func (v *screenerView) requestPending() tea.Cmd {
	v.requestID++
	v.moreRequestID++
	v.loading = true
	v.pending.paging.reset()
	return v.fetchPending(v.requestID)
}

// loadMoreRows reads the page below the one the reader has scrolled to in the pane they are
// in, or the one below a pane whose end they can already see. One page is asked for at a
// time, in its own lane: the rows already on screen are what they are working through.
func (v *screenerView) loadMoreRows() tea.Cmd {
	pane := v.pane()
	if pane.paging.loading || !pane.paging.hasMore() {
		return nil
	}
	rowsBelow := len(pane.rows)-pane.scroll > v.visibleRows()
	if rowsBelow && len(pane.rows)-pane.cursor > loadMoreThreshold {
		return nil
	}

	pane.paging.loading = true
	v.moreRequestID++
	return v.fetchMoreRows(v.moreRequestID, v.tab, pane.paging.nextPage)
}

// refreshPending is what the doorbell asks of The Screener: read the queue again under
// the cursor. It waits while a decision is in flight or the clear-everything question is
// on screen — held says so, and the caller comes back to it. When the queue isn't what
// is on screen there is nothing to read now, only to mark for the next look at it.
func (v *screenerView) refreshPending() (cmd tea.Cmd, held bool) {
	if v.mutations > 0 || v.confirmingClear {
		return nil, true
	}
	if v.tab != screenerPendingTab {
		v.pending.loaded = false
		return nil, false
	}

	v.liveRequestID++
	return v.fetchPendingRefresh(v.liveRequestID), false
}

func (v *screenerView) requestScreened() tea.Cmd {
	v.requestID++
	v.moreRequestID++
	v.loading = true
	v.history.paging.reset()
	return v.fetchScreened(v.requestID)
}

func (v *screenerView) screen(status generated.ClearanceStatus) tea.Cmd {
	if v.tab != screenerPendingTab {
		return nil
	}
	row := v.pane().selected()
	if row == nil {
		return nil
	}
	return v.screenRow(*row, status)
}

// screenRow answers Yes or No for one sender: the one under the cursor, or the one open
// in the preview.
func (v *screenerView) screenRow(row screenerRow, status generated.ClearanceStatus) tea.Cmd {
	clearanceID, name := row.id, screenerRowName(row)
	v.mutations++
	v.notice = ""
	return func() tea.Msg {
		_, err := v.vc.sdk.Clearances().Screen(v.vc.ctx, clearanceID, status, hey.ScreenOptions{})
		return screenerDecisionDoneMsg{clearanceID: clearanceID, name: name, status: status, err: err}
	}
}

func (v *screenerView) handleClearConfirmationKey(msg tea.KeyPressMsg) tea.Cmd {
	if msg.Key().Code == tea.KeyEnter || msg.String() == "y" {
		v.confirmingClear = false
		v.mutations++
		return func() tea.Msg {
			return screenerClearedMsg{err: v.vc.sdk.Clearances().Punt(v.vc.ctx)}
		}
	}
	if msg.Key().Code == tea.KeyEscape || msg.String() == "n" || msg.String() == "q" {
		v.confirmingClear = false
	}
	return nil
}

// emptied reports that nobody is left waiting: no row on screen, none on a page not read
// yet, and no decision still on its way to HEY — one landing after The Screener closed
// would never be counted done, and a reopened Screener could not be left.
func (v *screenerView) emptied() bool {
	return len(v.pending.rows) == 0 && v.pendingCount == 0 && v.pending.paging.nextPage == "" && v.mutations == 0
}

// closeToImbox leaves an empty Screener for the Imbox.
func (v *screenerView) closeToImbox() tea.Cmd {
	return func() tea.Msg { return screenerClosedMsg{toImbox: true} }
}

func (v *screenerView) close() tea.Cmd {
	if v.mutations > 0 {
		return nil
	}
	return func() tea.Msg { return screenerClosedMsg{} }
}

func (v *screenerView) explanation() string {
	width := max(v.vc.width-2, 20)
	muted := lipgloss.NewStyle().Foreground(colorMuted)
	if v.tab == screenerHistoryTab {
		return muted.Render("  All the contacts you've screened in or out.") + "\n"
	}
	lines := wrapText("The people below are trying to email you for the first time. You get to decide if you want to hear from them.", width)
	var b strings.Builder
	for _, line := range lines {
		b.WriteString(muted.Render("  "+line) + "\n")
	}
	return b.String()
}

func (v *screenerView) emptyMessage() string {
	if v.tab == screenerHistoryTab {
		return "Nobody has been screened yet"
	}
	return "Nobody is waiting to be screened"
}

func (v *screenerView) visibleRows() int {
	headerLines := strings.Count(v.explanation(), "\n") + 1
	if v.notice != "" {
		headerLines++
	}
	return max(v.vc.height-headerLines, 1)
}

func (v *screenerView) clearConfirmationView() string {
	width := max(v.vc.width-4, 20)
	muted := lipgloss.NewStyle().Foreground(colorMuted)

	var b strings.Builder
	b.WriteString(v.vc.styles.title.Render("Not sure what to do with these?") + "\n\n")
	for _, line := range wrapText("If you don't want to decide on these senders, you can clear them all.", width) {
		b.WriteString(line + "\n")
	}
	b.WriteString("\n")
	for _, line := range wrapText("All emails currently in the Screener will go to the trash. You'll be asked to screen each sender again if they email you in the future.", width) {
		b.WriteString(muted.Render(line) + "\n")
	}
	return b.String()
}

// --- Fetch commands ---

func (v *screenerView) fetchPending(requestID uint64) tea.Cmd {
	return func() tea.Msg {
		rows, count, nextPage, err := v.readPendingPage("")
		return screenerPendingLoadedMsg{requestID: requestID, rows: rows, count: count, nextPage: nextPage, err: err}
	}
}

// fetchPendingRefresh reads the top of the queue in the live lane and without the spinner:
// nobody is waiting on it.
func (v *screenerView) fetchPendingRefresh(requestID uint64) tea.Cmd {
	return func() tea.Msg {
		rows, count, nextPage, err := v.readPendingPage("")
		return screenerPendingRefreshedMsg{requestID: requestID, rows: rows, count: count, nextPage: nextPage, err: err}
	}
}

func (v *screenerView) fetchScreened(requestID uint64) tea.Cmd {
	return func() tea.Msg {
		rows, nextPage, err := v.readScreenedPage("")
		return screenerScreenedLoadedMsg{requestID: requestID, rows: rows, nextPage: nextPage, err: err}
	}
}

// fetchMoreRows reads the page below whichever pane the reader is in, in the growing lane
// and without the spinner.
func (v *screenerView) fetchMoreRows(requestID uint64, tab screenerTab, page string) tea.Cmd {
	return func() tea.Msg {
		message := screenerRowsAppendedMsg{requestID: requestID, tab: tab}
		if tab == screenerHistoryTab {
			message.rows, message.nextPage, message.err = v.readScreenedPage(page)
		} else {
			message.rows, message.count, message.nextPage, message.err = v.readPendingPage(page)
		}
		return message
	}
}

func (v *screenerView) readPendingPage(page string) ([]screenerRow, int, string, error) {
	result, err := v.vc.sdk.Clearances().PendingPage(v.vc.ctx, page)
	if err != nil || result == nil {
		return nil, 0, "", err
	}
	rows := make([]screenerRow, 0, len(result.Clearances))
	for _, clearance := range result.Clearances {
		rows = append(rows, pendingScreenerRow(clearance))
	}
	return rows, result.PendingCount, result.NextPage, nil
}

func (v *screenerView) readScreenedPage(page string) ([]screenerRow, string, error) {
	result, err := v.vc.sdk.Clearances().ScreenedPage(v.vc.ctx, page)
	if err != nil || result == nil {
		return nil, "", err
	}
	rows := make([]screenerRow, 0, len(result.Clearances))
	for _, clearance := range result.Clearances {
		rows = append(rows, screenedScreenerRow(clearance))
	}
	return rows, result.NextPage, nil
}

// --- Rendering ---

func pendingScreenerRow(clearance generated.Clearance) screenerRow {
	subject, summary := clearanceEntryParts(clearance)
	return screenerRow{
		id:       clearance.Id,
		entryID:  clearance.MostRecentEntry.Id,
		name:     terminal.SanitizeLine(clearance.Petitioner.Name),
		email:    terminal.SanitizeLine(clearance.Petitioner.EmailAddress),
		subject:  subject,
		summary:  summary,
		trailing: formatDisplayDate(clearance.MostRecentEntry.CreatedAt),
	}
}

// screenedScreenerRow is a one-line row: the label already carries the address,
// so unlike a pending row there is no subject line under it.
func screenedScreenerRow(clearance generated.Clearance) screenerRow {
	verdict := screenedLabel(clearance.Status)
	trailing := verdict
	if decided := formatDisplayDate(clearance.UpdatedAt); decided != "" {
		trailing += " · " + decided
	}
	return screenerRow{
		id:       clearance.Id,
		name:     terminal.SanitizeLine(clearance.Petitioner.Name),
		email:    terminal.SanitizeLine(clearance.Petitioner.EmailAddress),
		trailing: trailing,
		verdict:  verdict,
		approved: clearance.Status == hey.ClearanceApproved,
		denied:   clearance.Status == hey.ClearanceDenied,
	}
}

// clearanceEntryParts returns the subject and excerpt of what the petitioner
// sent, falling back to their address when HEY serves no entry data.
func clearanceEntryParts(clearance generated.Clearance) (subject, summary string) {
	subject = clearance.MostRecentEntry.Subject
	summary = clearance.MostRecentEntry.Summary
	if subject == "" && summary == "" {
		subject = clearance.Petitioner.EmailAddress
	}
	return terminal.SanitizeLine(subject), terminal.SanitizeLine(summary)
}

// screenedLabel is the decision as the history list titles it; screenedVerb is
// the same decision mid-sentence, as the toast speaks it ("Jane screened in").
// ClearanceStatus is an open enum, so a status HEY adds later is shown as HEY
// named it, sanitized, rather than read as a decision it may not be.
func screenedLabel(status generated.ClearanceStatus) string {
	switch status {
	case hey.ClearanceDenied:
		return "Screened out"
	case hey.ClearanceApproved:
		return "Screened in"
	default:
		return terminal.SanitizeLine(string(status))
	}
}

func screenedVerb(status generated.ClearanceStatus) string {
	return strings.ToLower(screenedLabel(status))
}

func screenerRowName(row screenerRow) string {
	if row.name != "" {
		return row.name
	}
	if row.email != "" {
		return row.email
	}
	return fmt.Sprintf("clearance %d", row.id)
}

// screenerRowLabel is the first-line label: the name with the address in
// angle brackets, as an email From header writes it.
func screenerRowLabel(row screenerRow) string {
	if row.name != "" && row.email != "" {
		return row.name + " <" + row.email + ">"
	}
	return screenerRowName(row)
}

func renderScreenerRows(pane *screenerPane, visible, width int) string {
	// Pending senders show their name, address, subject and right-aligned date.
	// History keeps the sender and a colored decision alongside the date.
	marker, selectedText := cursorStyles()
	selectedGap := selectionStyle(lipgloss.NewStyle())
	labelBase := lipgloss.NewStyle().Foreground(colorBright).Bold(true)
	addressBase := lipgloss.NewStyle().Foreground(colorBright)
	trailingBase := lipgloss.NewStyle().Foreground(colorBright)
	screenedInBase := lipgloss.NewStyle().Foreground(colorPositive)
	screenedOutBase := lipgloss.NewStyle().Foreground(colorNegative)
	subjectBase := lipgloss.NewStyle().Foreground(colorLink).Bold(true)

	var b strings.Builder
	end := min(pane.scroll+visible, len(pane.rows))

	for index := pane.scroll; index < end; index++ {
		row := pane.rows[index]
		isCursor := index == pane.cursor

		emphasize := func(base lipgloss.Style) lipgloss.Style {
			if isCursor {
				return selectedText
			}
			return base
		}
		gapStyle := lipgloss.NewStyle()
		if isCursor {
			gapStyle = selectedGap
		}

		trailing := truncateStr(row.trailing, max(width/2, 10))
		if row.verdict == "" {
			// Unknown senders need their address as well as their name. Keep both
			// beside the subject, with the date still at the right edge.
			available := max(width-4-displayWidth(trailing), 0)
			if available < 12 {
				trailing = ""
				available = max(width-2, 0)
			}
			nameWidth := min(18, available/4)
			addressWidth := 0
			if row.name != "" && row.email != "" && row.name != row.email {
				addressWidth = min(32, available/3)
			}
			subjectWidth := max(available-nameWidth-2, 0)
			if addressWidth > 0 {
				subjectWidth = max(subjectWidth-addressWidth-2, 0)
			}
			if isCursor {
				b.WriteString(marker.Render("│") + gapStyle.Render(" "))
			} else {
				b.WriteString("  ")
			}
			name := truncateToWidth(screenerRowName(row), nameWidth)
			b.WriteString(emphasize(labelBase).Render(name))
			b.WriteString(gapStyle.Render(strings.Repeat(" ", nameWidth-displayWidth(name)+2)))
			if addressWidth > 0 {
				address := truncateToWidth(row.email, addressWidth)
				b.WriteString(emphasize(addressBase).Render(address))
				b.WriteString(gapStyle.Render(strings.Repeat(" ", addressWidth-displayWidth(address)+2)))
			}
			subject := row.subject
			if subject == "" {
				subject = row.summary
			}
			subject = truncateToWidth(subject, subjectWidth)
			b.WriteString(emphasize(subjectBase).Render(subject))
			b.WriteString(gapStyle.Render(strings.Repeat(" ", subjectWidth-displayWidth(subject))))
			if trailing != "" {
				b.WriteString(gapStyle.Render("  ") + emphasize(trailingBase).Render(trailing))
			}
			b.WriteString("\n")
			continue
		}
		label := truncateStr(screenerRowLabel(row), max(width-lipgloss.Width(trailing)-6, 10))
		gap := strings.Repeat(" ", max(width-4-lipgloss.Width(label)-lipgloss.Width(trailing), 1))

		if isCursor {
			b.WriteString(marker.Render("│") + gapStyle.Render(" "))
		} else {
			b.WriteString("  ")
		}
		// Only the name is bold; the "<address>" after it stays regular. A
		// label truncated into the name renders as one bold piece, and a bare
		// address standing in for the name keeps the name's bold.
		name, address := label, ""
		if after, ok := strings.CutPrefix(label, row.name); ok && row.name != "" {
			name, address = row.name, after
		}
		b.WriteString(emphasize(labelBase).Render(name))
		if address != "" {
			b.WriteString(emphasize(addressBase).Render(address))
		}
		b.WriteString(gapStyle.Render(gap))
		if trailing != "" {
			// The decision keeps its own color; the date after it stays
			// bright. A trailing truncated into the verdict falls back to
			// rendering as one bright piece.
			rest := trailing
			if after, ok := strings.CutPrefix(trailing, row.verdict); ok && row.verdict != "" {
				// A status HEY added later is named as served, in neither
				// decision's color.
				verdictBase := trailingBase
				switch {
				case row.approved:
					verdictBase = screenedInBase
				case row.denied:
					verdictBase = screenedOutBase
				}
				b.WriteString(emphasize(verdictBase).Render(row.verdict))
				rest = after
			}
			b.WriteString(emphasize(trailingBase).Render(rest))
		}
		b.WriteString("\n")

	}
	return b.String()
}
