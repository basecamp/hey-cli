package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	actioncable "github.com/basecamp/actioncable-client/go/v2"
	"github.com/spf13/cobra"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/cable"
	internalfolders "github.com/basecamp/hey-cli/internal/folders"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/terminal"
)

const changesChannel = "Postings::ChangesChannel"

// A failed read of the changes feed is retried on its own, doubling the wait each time so
// a server that stays down isn't hammered, and asyncScriptLimit caps how many --run-async
// commands run at once so a catch-up of thousands of changes can't fork a process for each.
const (
	firstWatchRetry   = 2 * time.Second
	longestWatchRetry = 2 * time.Minute
	asyncScriptLimit  = 16
)

// The three changes a posting goes through; the one that is a reading of the
// first two — new is the added and updated postings that are new mail, as decided
// here (watch_new.go) rather than by every reader; and resync, the watch's word
// that a box changed more than it could follow. All but new are reported by
// default; new is asked for, and asking for new alone leaves a resync out, so a
// script for new mail never runs on one. The calendar's changes are named in
// watch_calendar.go, reported by default, and switched off entirely by the
// email-specific flags: --box, --label, or an --events list that names only mail changes.
var (
	postingChanges   = []string{"added", "updated", "deleted"}
	defaultChanges   = append([]string{"added", "updated", "deleted", "resync"}, calendarWatchChanges...)
	watchableChanges = append([]string{"added", "updated", "deleted", "new", "resync"}, calendarWatchChanges...)
)

type watchCommand struct {
	cmd         *cobra.Command
	boxes       []string
	labels      []string
	events      []string
	since       string
	asyncScript string
	syncScript  string
	exitOnFirst bool
	timeout     time.Duration
}

func newWatchCommand() *watchCommand {
	watchCommand := &watchCommand{}
	watchCommand.cmd = &cobra.Command{
		Use:   "watch",
		Short: "Follow email threads and calendars as they change",
		Long: `Print email threads and calendar changes as they happen: piped or with --json, one
JSON object per line; at a terminal, one text line each. Runs until interrupted. What
changed before the watch began is not reported, unless --since reads back to it first —
save a change from just before it: HEY's clock is read to the whole second, and taken back
by however long reading it took, so a change up to a second before the watch asked, plus
that request's time, may be reported. Its "at" says when it happened.

Changes can drive a command instead of being printed, and that is a choice between two
behaviours: --run-async spawns the command per change and moves on, so a slow one never
holds up the watch and two can overlap; --run-sync waits for each and runs them in order.
Pass one or the other.

Every added and updated line says whether the thread is new mail: unseen, not muted, and
active since the watch last saw it — or since the watch began, for a thread it has not
seen, so the backlog --since reads is not new. Reading a thread, muting or
moving it is not new activity; a reply on a known thread is. --events new selects the new
ones, alone or alongside added, updated and deleted, and a script sees HEY_NEW=1 for them.

The calendars are followed too, by default: recording_added, recording_updated and
recording_deleted cover every recording the calendars hold — events, todos, habits and
their completions, journal entries, time tracks, countdowns and day titles — each line
naming its calendar; calendar_added, calendar_updated and calendar_deleted are
the calendars themselves coming and going. The email-specific flags switch the calendars
off: --box or --label scopes the watch to mail, and an --events list naming only mail
changes (added, updated, deleted, new, resync) does the same.

--label keeps only mail already filed under that label (by id or name, from
hey label list). --events new reports new mail that already has the label, and a
thread this watch already saw without the label that later gains it when the feed
returns an update with the folder. A thread already filed under one selected label
is not new when it later gains another. A late tag on a thread the watch has never
seen still needs --events updated (or updated alongside new). A 409 skip-ahead
forgets the label baseline, since the watch never read the gap, so a later update
is not a late "gained the label" alert; the resync line, when one is reported,
already marks that gap. Deletions and resyncs carry no folders, so they are left
out while --label is set. Each reported line includes label {id,name}.

Besides the thread changes, three lines describe the watch itself: "ready" once every box
and calendar is caught up and the subscription is live (again after every reconnect's
catch-up), "disconnected" when the connection drops, and "resync" when a box changed more
than the feed can list one change at a time and the watch skipped ahead — re-read that
box. One resync covers the whole catch-up and comes once the box is followed again: a box
still too busy after the skip is skipped again on the retry backoff, and its "at" is the
last skip. A resync is an event of its own: reported by default, scripts run for it and
--exit-on-first counts it, and --events can leave it out, as --events new does. A
calendar's feed falls behind the same way, and calendar_resync is the same word for it.
Ready and disconnected are written to stdout only.`,
		Annotations: map[string]string{
			"agent_notes": "Long-running, and driven by a websocket rather than polling: use it instead of polling hey box view in a loop. " +
				"Piped or with --json, writes one JSON object per change to stdout (NDJSON), not the usual envelope, and does not apply --jq. " +
				"A mail line carries `change`, `at`, `box` (`id`, `kind`, `name`), `posting_id`, `thread_id`, `new` and `posting`; a deleted line carries no `posting`, `thread_id` or `new`. " +
				"`thread_id` is the topic ID for hey thread read, absent for a bundle row that names no single thread. " +
				"A recording_added, recording_updated or recording_deleted line carries `calendar` (`id`, `name`) instead of `box`, plus `recording_id` and `recording_type`, and `recording` on all but recording_deleted. " +
				"Use --exit-on-first to block until one change lands and then exit; a ready line comes first. For new mail only, add --events new. " +
				"ready and disconnected lines carry no `box`, are not written when --run-async or --run-sync is given, and never count for --exit-on-first. " +
				"Passing both --run-async and --run-sync is a usage error. " +
				"Either command gets the line's JSON on stdin and its fields as `HEY_CHANGE`, `HEY_AT`, `HEY_BOX_ID`, `HEY_BOX_KIND`, `HEY_BOX_NAME`, `HEY_POSTING_ID` and `HEY_THREAD_ID` " +
				"(`HEY_CALENDAR_ID`, `HEY_CALENDAR_NAME`, `HEY_RECORDING_ID` and `HEY_RECORDING_TYPE` for a calendar change), with `HEY_NEW=1` for new mail and `HEY_NEW=0` otherwise, " +
				"and it takes over stdout: the watch prints no lines of its own.",
		},
		Example: `  hey watch
  hey watch --box imbox --events added
  hey watch --label 789 --events new
  hey watch --label agent-trades --events new --run-async './wake-agent.sh'
  hey watch --box imbox --events new --exit-on-first
  hey watch --box imbox --events new --run-async 'notify-send -a HEY "New mail in HEY"'
  hey watch --run-sync ./triage.sh
  hey watch --since 2026-08-18T09:00:00Z`,
		RunE: watchCommand.run,
		Args: cobra.NoArgs,
	}

	flags := watchCommand.cmd.Flags()
	flags.StringArrayVar(&watchCommand.boxes, "box", nil, "Box whose changes to report, by name or ID (repeatable, defaults to all; every box is followed either way, so new mail is judged across all of them)")
	flags.StringArrayVar(&watchCommand.labels, "label", nil, "Label whose mail to report, by name or ID (repeatable; calendars off; only mail already filed under the label; a thread already filed under one selected label is not new when it gains another; a 409 skip-ahead forgets the label baseline)")
	flags.StringSliceVar(&watchCommand.events, "events", defaultChanges, "Changes to report: added, updated, deleted, resync and new for mail; recording_added, recording_updated, recording_deleted, calendar_added, calendar_updated, calendar_deleted and calendar_resync for the calendars")
	flags.StringVar(&watchCommand.since, "since", "", "Report changes since this time first (RFC 3339 or YYYY-MM-DD)")
	flags.StringVar(&watchCommand.asyncScript, "run-async", "", "Shell command to spawn per change, without waiting for it")
	flags.StringVar(&watchCommand.syncScript, "run-sync", "", "Shell command to run per change, one at a time, waiting for each")
	flags.BoolVar(&watchCommand.exitOnFirst, "exit-on-first", false, "Exit after the first change")
	flags.DurationVar(&watchCommand.timeout, "timeout", 0, "Give up waiting after this long (for example 30m)")

	return watchCommand
}

func (c *watchCommand) run(cmd *cobra.Command, args []string) error {
	if err := requireAuth(); err != nil {
		return err
	}

	changes, err := c.watchedChanges()
	if err != nil {
		return err
	}
	if c.asyncScript != "" && c.syncScript != "" {
		return apierr.ErrUsage("pass either --run-async or --run-sync, not both")
	}

	ctx, stopListeningForSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stopListeningForSignals()

	if c.timeout > 0 {
		timed, giveUp := context.WithTimeout(ctx, c.timeout)
		defer giveUp()
		ctx = timed
	}

	// New mail is measured against the watch's start, so that is taken before
	// the boxes' cursors are read — and the cursors start at it, so nothing
	// that lands between the two sits behind a cursor, read by nothing.
	started, err := serverNow(ctx)
	if err != nil {
		return err
	}
	newMail := trackNewMail(started)

	boxes, err := c.watchedBoxes(ctx, started)
	if err != nil {
		return err
	}

	labels, err := c.watchedLabels(ctx)
	if err != nil {
		return err
	}

	watch := &postingsWatch{
		boxes:           boxes,
		labels:          labels,
		seenPostings:    map[int64]bool{},
		labeledPostings: map[int64]bool{},
		changes:         changes,
		asyncScript:     c.asyncScript,
		syncScript:      c.syncScript,
		exitOnFirst:     c.exitOnFirst,
		newMail:         newMail,
		out:             cmd.OutOrStdout(),
		errOut:          cmd.ErrOrStderr(),
		styled:          writer.IsStyled(),
		connection:      make(chan struct{}, 1),
		unread:          map[int64]bool{},
		running:         make(chan struct{}, asyncScriptLimit),
	}

	if c.watchingCalendars(changes) {
		calendars, calendarsErr := c.watchedCalendars(ctx, started)
		if calendarsErr != nil {
			return calendarsErr
		}
		defer calendars.poll.Stop()
		watch.calendar = calendars
	}

	client, err := cable.Dial(ctx, cfg.BaseURL, authMgr)
	if err != nil {
		return watchDialError(err)
	}
	defer func() { _ = client.Close() }()
	watch.cable = client

	if watch.calendar != nil {
		watch.subscribeCalendars(ctx)
	}

	subscription, err := client.Subscribe(ctx, actioncable.Identifier{Channel: changesChannel},
		actioncable.OnConnected(func(reconnected bool) {
			if reconnected {
				watch.noteConnection(true)
			}
		}),
		actioncable.OnDisconnected(func(willReconnect bool) { watch.noteConnection(false) }))
	if err != nil {
		return apierr.ErrAPI(0, fmt.Sprintf("could not subscribe to posting changes: %v", err))
	}

	if err := watch.listen(ctx, subscription); err != nil {
		return err
	}

	// A synchronous script's verdict is the command's verdict when we only waited
	// for the one change, and there's no other way to answer with its exit code.
	if c.exitOnFirst && watch.lastScriptExit != 0 {
		os.Exit(watch.lastScriptExit)
	}

	return nil
}

// watchDialError tells the two ways a dial fails apart: the server turned the
// credentials down, or it couldn't be reached at all.
func watchDialError(err error) error {
	var classified *apierr.Error
	if errors.As(err, &classified) && classified.Code == apierr.CodeAuth {
		return classified
	}

	var disconnect *actioncable.DisconnectError
	if errors.As(err, &disconnect) && disconnect.Reason == actioncable.ReasonUnauthorized {
		return apierr.ErrAuth("HEY's cable server turned these credentials down — run `hey auth login` again, or log in with `hey auth login --cookie` if the server doesn't take access tokens on a websocket yet")
	}

	return apierr.ErrNetwork(fmt.Errorf("could not connect to HEY's cable server: %w", err))
}

func (c *watchCommand) watchedChanges() (map[string]bool, error) {
	changes := map[string]bool{}
	for _, event := range c.events {
		event = strings.ToLower(strings.TrimSpace(event))
		if !slices.Contains(watchableChanges, event) {
			return nil, apierr.ErrUsage(fmt.Sprintf("unknown event %q — pass any of %s", event, strings.Join(watchableChanges, ", ")))
		}
		changes[event] = true
	}

	if len(changes) == 0 {
		return nil, apierr.ErrUsage("--events needs at least one of " + strings.Join(watchableChanges, ", "))
	}

	return changes, nil
}

func (c *watchCommand) watchedBoxes(ctx context.Context, started time.Time) (map[int64]*watchedBox, error) {
	listed, err := sdk.Boxes().List(ctx)
	if err != nil {
		return nil, apierr.FromSDK(err)
	}
	if listed == nil {
		return nil, apierr.ErrAPI(0, "could not list boxes")
	}

	// Every box is followed, whatever --box says: a thread's activity in one
	// box is what decides whether its next change in another is new mail — a
	// reply in The Feed, then a move into the Imbox, is not — so the record
	// has to see them all. --box picks the boxes whose changes are reported.
	watched := map[int64]*watchedBox{}
	reported := 0
	for _, box := range *listed {
		cursor, err := watchCursor(box.PostingChangesUrl, c.since)
		if err != nil {
			return nil, err
		}
		if cursor.Since == "" {
			continue
		}
		if c.since == "" {
			cursor.Since = watchStartSince(started)
		}

		watched[box.Id] = &watchedBox{id: box.Id, kind: box.Kind, name: box.Name, cursor: cursor, reported: c.watching(box)}
		if watched[box.Id].reported {
			reported++
		}
	}

	if reported == 0 {
		return nil, apierr.ErrNotFound("box", strings.Join(c.boxes, ", "))
	}

	return watched, nil
}

func (c *watchCommand) watching(box generated.Box) bool {
	if len(c.boxes) == 0 {
		return true
	}

	return slices.ContainsFunc(c.boxes, func(wanted string) bool { return boxIs(box, wanted) })
}

func boxIs(box generated.Box, wanted string) bool {
	return strings.EqualFold(wanted, box.Kind) ||
		strings.EqualFold(wanted, box.Name) ||
		wanted == strconv.FormatInt(box.Id, 10)
}

// watchedLabels resolves --label values once, by id or name from the same list
// `hey label list` shows. Every wanted label must match exactly one entry.
func (c *watchCommand) watchedLabels(ctx context.Context) ([]watchEventLabel, error) {
	if len(c.labels) == 0 {
		return nil, nil
	}

	listed, err := internalfolders.List(ctx, sdk)
	if err != nil {
		return nil, apierr.FromSDK(err)
	}

	resolved := make([]watchEventLabel, 0, len(c.labels))
	for _, wanted := range c.labels {
		label, err := resolveWatchLabel(listed, wanted)
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, label)
	}
	return resolved, nil
}

func resolveWatchLabel(listed []internalfolders.Label, wanted string) (watchEventLabel, error) {
	wanted = strings.TrimSpace(wanted)
	if wanted == "" {
		return watchEventLabel{}, apierr.ErrUsage("--label needs a label name or ID")
	}

	// A numeric --label is an ID first: a label named "789" must not block ID 789.
	if id, err := strconv.ParseInt(wanted, 10, 64); err == nil {
		for _, label := range listed {
			if label.ID == id {
				return watchEventLabel{ID: label.ID, Name: label.Name}, nil
			}
		}
	}

	var matches []internalfolders.Label
	for _, label := range listed {
		if strings.EqualFold(wanted, label.Name) {
			matches = append(matches, label)
		}
	}
	switch len(matches) {
	case 0:
		return watchEventLabel{}, apierr.ErrNotFound("label", wanted)
	case 1:
		return watchEventLabel{ID: matches[0].ID, Name: matches[0].Name}, nil
	default:
		return watchEventLabel{}, apierr.ErrUsage(fmt.Sprintf("label %q is ambiguous — pass an ID from hey label list", wanted))
	}
}

// watchCursor reads the cursor out of a box's changes URL, moved by --since. Its since
// is HEY's, which neither caller keeps without --since: a watch's first read replaces it
// with the watch's start (watchStartSince), and a skip-ahead with HEY's clock at the
// skip. Both keep the feed version it names.
func watchCursor(changesURL, since string) (hey.PostingChangesCursor, error) {
	if changesURL == "" {
		return hey.PostingChangesCursor{}, nil
	}

	cursor, err := hey.PostingChangesCursorFrom(changesURL)
	if err != nil {
		return hey.PostingChangesCursor{}, err
	}
	if since == "" {
		return cursor, nil
	}

	at, err := parseWatchSince(since)
	if err != nil {
		return hey.PostingChangesCursor{}, err
	}
	cursor.Since = at.UTC().Format(watchCursorTimeLayout)

	return cursor, nil
}

const watchCursorTimeLayout = "2006-01-02T15:04:05.000Z"

func parseWatchSince(since string) (time.Time, error) {
	if at, err := time.Parse(time.RFC3339, since); err == nil {
		return at, nil
	}
	if at, err := time.Parse("2006-01-02", since); err == nil {
		return at, nil
	}
	return time.Time{}, apierr.ErrUsage(fmt.Sprintf("could not read --since %q — pass an RFC 3339 time or YYYY-MM-DD", since))
}

type watchedBox struct {
	id       int64
	kind     string
	name     string
	cursor   hey.PostingChangesCursor
	reported bool // --box named it, or named nothing
	recovery feedRecovery
}

// feedRecovery is how far a box's or a calendar's feed is into getting back from a 409.
// One skip-ahead usually does it; a feed busier than that — more than an increment's
// worth of changes after HEY's clock at the skip — answers 409 again straight after.
// That is one episode, not several. Its skips after the first wait on the retry backoff
// rather than following every doorbell, which would ring as fast as the feed is
// changing, and its one resync goes out with the clean read that ends it: after every
// skip it took, so a reader that re-reads on it is not left stale by a later one.
type feedRecovery struct {
	skipped   bool      // the episode has skipped ahead
	skippedTo time.Time // where its last skip landed: the resync's at
	holding   bool      // the retry, not a doorbell, reads the feed next
}

// watchEvent is one changed posting or calendar recording, as a line of NDJSON or as a
// script's stdin — or a word about the watch itself, which has neither. A mail line
// carries the box and the posting; a calendar line carries the calendar and the
// recording instead, and an existing mail reader never sees the new fields. New is set
// on every added and updated posting, true or false, and on nothing else.
type watchEvent struct {
	Change        string               `json:"change"`
	At            string               `json:"at"`
	Box           *watchEventBox       `json:"box,omitempty"`
	Label         *watchEventLabel     `json:"label,omitempty"`
	PostingID     int64                `json:"posting_id,omitempty"`
	ThreadID      int64                `json:"thread_id,omitempty"`
	New           *bool                `json:"new,omitempty"`
	Posting       *generated.Posting   `json:"posting,omitempty"`
	Calendar      *watchEventCalendar  `json:"calendar,omitempty"`
	RecordingID   int64                `json:"recording_id,omitempty"`
	RecordingType string               `json:"recording_type,omitempty"`
	Recording     *generated.Recording `json:"recording,omitempty"`
}

type watchEventCalendar struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func (e watchEvent) isNew() bool {
	return e.New != nil && *e.New
}

// The watch's own news. A resync is a change — something happened, more than the
// feed could list — so it goes wherever changes go, when --events asks for it;
// ready and disconnected are written to stdout only: a script runs per change,
// and neither is one.
const (
	watchReady        = "ready"
	watchDisconnected = "disconnected"
	watchResync       = "resync"
)

type watchEventBox struct {
	ID   int64  `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type watchEventLabel struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// postingsWatch holds what a run of the command follows: the boxes and how far each
// one has been read, and what to do with a change once it arrives.
type postingsWatch struct {
	boxes           map[int64]*watchedBox
	labels          []watchEventLabel
	seenPostings    map[int64]bool // posting IDs this watch has already classified
	labeledPostings map[int64]bool // last known match of posting ID to a watched label
	calendar        *calendarsWatch
	cable           *actioncable.Client
	changes         map[string]bool
	asyncScript     string
	syncScript      string
	exitOnFirst     bool
	newMail         *newMail
	out             io.Writer
	errOut          io.Writer
	styled          bool
	connection      chan struct{}
	transitionsMu   sync.Mutex
	transitions     []bool
	catchingUp      bool
	unread          map[int64]bool
	backoff         time.Duration
	retry           <-chan time.Time
	running         chan struct{}
	reported        int
	lastScriptExit  int
}

func (w *postingsWatch) listen(ctx context.Context, subscription *actioncable.Subscription) error {
	if err := w.catchUp(ctx); err != nil {
		return err
	}

	for !w.finished() {
		select {
		case <-ctx.Done():
			// An interrupt or a --timeout is how a watch is meant to end.
			return nil
		case <-w.connection:
			if err := w.followConnection(ctx); err != nil {
				return err
			}
		case <-w.retry:
			w.retry = nil
			if err := w.retryUnread(ctx); err != nil {
				return err
			}
		case <-w.calendarWake():
			w.coalesceCalendarRing()
		case <-w.calendarDue():
			if err := w.readRungCalendars(ctx); err != nil {
				return err
			}
		case <-w.calendarPoll():
			if err := w.pollCalendarList(ctx); err != nil {
				return err
			}
		case message, open := <-subscription.Messages():
			if !open {
				return w.closedError(ctx, subscription.Err())
			}
			if err := w.read(ctx, message); err != nil {
				return err
			}
		}
	}

	return nil
}

// closedError tells the ways the subscription's messages dry up apart: the watch was
// interrupted or timed out, which is how it's meant to end, or the connection went away
// for good and there is nothing left listening — which a watch left running unattended
// has to hear about rather than exiting quietly. ended is what the subscription says
// closed it.
func (w *postingsWatch) closedError(ctx context.Context, ended error) error {
	var classified *apierr.Error
	authenticationFailed := errors.As(ended, &classified) && classified.Code == apierr.CodeAuth

	switch {
	case ctx.Err() != nil:
		return nil //nolint:nilerr // an interrupt or a --timeout is how a watch is meant to end
	case authenticationFailed:
		return classified
	case errors.Is(ended, actioncable.ErrRejected):
		return apierr.ErrAuth("HEY's cable server turned this subscription down — run `hey auth login` again, or log in with `hey auth login --cookie` if the server doesn't take access tokens on a websocket yet")
	default:
		return apierr.ErrNetwork(fmt.Errorf("HEY's cable server hung up for good — nothing is watching for changes any more: %w", ended))
	}
}

// noteConnection is called from the cable client's own goroutine with every drop
// and reconnect. The transitions queue up in the order they happened, and the
// signal never blocks the connection: one wake-up drains them all.
func (w *postingsWatch) noteConnection(connected bool) {
	w.transitionsMu.Lock()
	w.transitions = append(w.transitions, connected)
	w.transitionsMu.Unlock()

	select {
	case w.connection <- struct{}{}:
	default:
	}
}

// followConnection acts on the queued transitions in order: a drop is announced,
// a reconnect catches every box up and then announces ready. Order is what keeps
// a reader's picture right — a reconnect that completed while a slow catch-up
// held the loop must not have its earlier drop announced after its ready. The
// transitions are taken one at a time, so a drop queued behind a reconnect is
// still in the queue while the reconnect catches up, where readyOnceCaughtUp
// can see it.
func (w *postingsWatch) followConnection(ctx context.Context) error {
	for {
		connected, queued := w.nextTransition()
		if !queued {
			return nil
		}
		if !connected {
			// A ready still owed by a catch-up is owed no longer: the next
			// reconnect catches up afresh and announces its own.
			w.catchingUp = false
			w.announce(watchDisconnected)
			continue
		}
		if err := w.catchUp(ctx); err != nil {
			return err
		}
	}
}

// catchUp reads every box and calendar and announces ready — but only once every one has
// been read. A read that failed is retried on the backoff with its cursor
// where it was, and ready waits for it: a reader told ready while a box is
// still behind would take the gap for a clean picture. From ready on, anything
// after the cursors is reported: a reader that wants a gap-free picture reads
// its own state now, not before.
func (w *postingsWatch) catchUp(ctx context.Context) error {
	if err := w.readEveryBox(ctx); err != nil {
		return err
	}
	if err := w.readEveryCalendar(ctx); err != nil {
		return err
	}
	w.catchingUp = true
	w.readyOnceCaughtUp(ctx)

	return nil
}

// retryUnread reads the boxes and calendars whose last read failed, and announces the
// ready a catch-up left owing once the last of them is read.
func (w *postingsWatch) retryUnread(ctx context.Context) error {
	if err := w.readUnreadBoxes(ctx); err != nil {
		return err
	}
	if err := w.readUnreadCalendars(ctx); err != nil {
		return err
	}
	w.readyOnceCaughtUp(ctx)

	return nil
}

// readyOnceCaughtUp pays the ready a catch-up owes, once no box is behind —
// and not while a drop is waiting to be acted on: the connection went away
// during the reads, so the stream would say ready with the subscription
// already down. The drop cancels the debt when it is drained, and the
// reconnect's catch-up announces its own. Nor when the watch is on its way
// out: a catch-up that reported the change --exit-on-first was waiting for,
// or one cut short by an interrupt, is not a watch that is live.
//
// The look at the queue and the announcement are one critical section with
// noteConnection's queueing, so a drop lands either before the look — and
// withholds the ready — or after the ready is out, where the stream's order
// is the order things happened. The cable's goroutine waits on one line of
// output at most.
func (w *postingsWatch) readyOnceCaughtUp(ctx context.Context) {
	if !w.catchingUp || len(w.unread) > 0 || w.calendarsBehind() || w.finished() || ctx.Err() != nil {
		return
	}

	w.transitionsMu.Lock()
	defer w.transitionsMu.Unlock()
	if slices.Contains(w.transitions, false) {
		return
	}
	w.catchingUp = false
	w.announce(watchReady)
}

// nextTransition takes the oldest queued transition, if there is one.
func (w *postingsWatch) nextTransition() (connected, queued bool) {
	w.transitionsMu.Lock()
	defer w.transitionsMu.Unlock()

	if len(w.transitions) == 0 {
		return false, false
	}
	connected = w.transitions[0]
	w.transitions = w.transitions[1:]

	return connected, true
}

func (w *postingsWatch) readEveryBox(ctx context.Context) error {
	for _, id := range slices.Sorted(maps.Keys(w.boxes)) {
		if err := w.readBox(ctx, w.boxes[id]); err != nil {
			return err
		}
	}

	return nil
}

// readUnreadBoxes retries the boxes whose last read failed. Their cursors haven't moved,
// so the changes they missed are still ahead of them.
func (w *postingsWatch) readUnreadBoxes(ctx context.Context) error {
	for _, id := range slices.Sorted(maps.Keys(w.unread)) {
		if err := w.readBox(ctx, w.boxes[id]); err != nil {
			return err
		}
	}

	return nil
}

func (w *postingsWatch) read(ctx context.Context, message actioncable.Message) error {
	var notification struct {
		BoxID int64 `json:"box_id"`
	}
	if err := message.Unmarshal(&notification); err != nil {
		fmt.Fprintf(w.errOut, "warning: could not read a change notification: %v\n", err)
		return nil
	}

	// A box holding for its retry after a repeated 409 is read by the retry: a doorbell
	// would only skip it ahead again.
	if box, watching := w.boxes[notification.BoxID]; watching && !box.recovery.holding {
		if err := w.readBox(ctx, box); err != nil {
			return err
		}
		// The box a catch-up left behind may be the one that just rang.
		w.readyOnceCaughtUp(ctx)
	}

	return nil
}

func (w *postingsWatch) readBox(ctx context.Context, box *watchedBox) error {
	changes, err := sdk.Postings().AllChanges(ctx, box.id, box.cursor)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return nil //nolint:nilerr // an interrupt or a --timeout is how a watch is meant to end
		case permanentReadError(err):
			return apierr.FromSDK(err)
		default:
			fmt.Fprintf(w.errOut, "warning: could not read changes in %s: %v\n", box.name, err)
			w.readAgainLater(box)
			return nil
		}
	}
	if changes.FullSyncRequired {
		return w.recoverBox(ctx, box)
	}
	w.wasRead(box)
	if box.recovery.skipped {
		w.report(ctx, watchEvent{Change: watchResync, At: watchTime(box.recovery.skippedTo)}, box, nil)
	}
	box.recovery = feedRecovery{}

	if changes.NextCursor != nil {
		box.cursor = *changes.NextCursor
	}

	// Every added and updated posting is classified as new or not, and then
	// recorded — in every box and whatever --events or --box asks for, so a
	// thread's activity is known when its next change comes, even when this
	// one went unreported. Recorded one at a time, so a posting a read carries
	// twice is new once at most.
	for _, posting := range changes.Added {
		w.report(ctx, watchEvent{Change: "added", At: watchTime(posting.CreatedAt), PostingID: posting.Id, New: w.classify(box, posting)}, box, &posting)
	}
	for _, posting := range changes.Updated {
		w.report(ctx, watchEvent{Change: "updated", At: watchTime(posting.UpdatedAt), PostingID: posting.Id, New: w.classify(box, posting)}, box, &posting)
	}
	for _, posting := range changes.Deleted {
		w.report(ctx, watchEvent{Change: "deleted", At: watchTime(posting.DeletedAt), PostingID: posting.Id}, box, nil)
	}

	return nil
}

// recoverBox gets a box that answered 409 back onto its feed by skipping it ahead. The
// first skip of an episode is announced on stderr and read from straight away, since
// one skip usually lands on a feed the watch can follow; the resync line, the reader's
// cue to re-read the box, goes out with the clean read (readBox). A 409 after a skip
// skips again without a word and leaves the box on the retry backoff, which doubles
// while the feed stays too busy to follow. A box that is gone is not worth re-reading,
// and a skip that has not happened — its retry is on the backoff — says nothing.
func (w *postingsWatch) recoverBox(ctx context.Context, box *watchedBox) error {
	skippedTo, skipped, err := w.skipAhead(ctx, box)
	if err != nil || !skipped {
		return err
	}

	first := !box.recovery.skipped
	box.recovery.skipped = true
	box.recovery.skippedTo = skippedTo
	if !first {
		box.recovery.holding = true
		w.readAgainLater(box)
		return nil
	}

	fmt.Fprintf(w.errOut, "notice: too much changed in %s to follow one change at a time — skipped ahead, read the box with `hey box view %s`\n", box.name, box.kind)
	return w.readBox(ctx, box)
}

// resetLabelBaseline forgets the label match state a skip-ahead invalidated. The
// watch never read the gap, so a label added there is not a gain it saw; clearing
// seenPostings as well as labeledPostings keeps the next sighting from counting as
// a gain on its own.
func (w *postingsWatch) resetLabelBaseline() {
	clear(w.seenPostings)
	clear(w.labeledPostings)
}

// classify decides whether a posting is new mail and records it, in that order.
// With --label, a thread this watch already saw without the label that later
// gains it counts as new, so --events new reports that filing. Match state is
// updated on every classification so a remove-then-re-add is another gain.
func (w *postingsWatch) classify(box *watchedBox, posting generated.Posting) *bool {
	isNew := w.newMail.isNew(box.id, posting)
	if len(w.labels) > 0 {
		matched := labeling(&posting, w.labels) != nil
		seen := w.seenPostings[posting.Id]
		wasLabeled := w.labeledPostings[posting.Id]
		if matched && seen && !wasLabeled {
			isNew = true
		}
		w.seenPostings[posting.Id] = true
		w.labeledPostings[posting.Id] = matched
	}
	w.newMail.record(posting)
	return &isNew
}

// permanentReadError tells a read that will never work from one that might. A malformed
// cursor or credentials the server won't take doesn't get better by waiting two minutes,
// and a watch that retried it silently would sit there for hours and still exit 0.
func permanentReadError(err error) bool {
	// A credential failure comes from our own auth strategy, which the SDK passes
	// back untouched, so it is already classified and hey.AsError would read it as
	// a generic API error. A watch that retried a session the server has ended
	// would redial every fifteen seconds for as long as it was left running.
	var cliErr *apierr.Error
	if errors.As(err, &cliErr) {
		return cliErr.Code == apierr.CodeUsage || cliErr.Code == apierr.CodeAuth
	}

	switch hey.AsError(err).Code {
	case hey.CodeUsage, hey.CodeAuth:
		return true
	default:
		return false
	}
}

// readAgainLater keeps a box that couldn't be read on the list, and arms the retry that
// comes back to it. Without it a failed read consumes the notification that prompted it,
// and the change stays invisible until the next email happens along.
func (w *postingsWatch) readAgainLater(box *watchedBox) {
	w.unread[box.id] = true
	w.armRetry()
}

// armRetry starts the shared backoff timer, once: the boxes and the calendars retry on
// the same clock, and whichever read fails first sets it running.
func (w *postingsWatch) armRetry() {
	if w.retry == nil {
		w.backoff = min(max(2*w.backoff, firstWatchRetry), longestWatchRetry)
		w.retry = time.After(w.backoff)
	}
}

func (w *postingsWatch) wasRead(box *watchedBox) {
	delete(w.unread, box.id)
	w.settleBackoff()
}

// settleBackoff lets the retry delay start over once nothing is behind any more.
func (w *postingsWatch) settleBackoff() {
	if len(w.unread) == 0 && !w.calendarsBehind() {
		w.backoff = 0
	}
}

// skipAhead moves a box's cursor to HEY's clock when it answered (serverNowAnswered),
// which is the only way back once a box has changed more than an increment can carry,
// and says where it skipped to and whether it did.
//
// Not to the since in the box's posting_changes_url, which is what it used to take:
// that is the box's last posting activity rather than HEY's clock, and a deletion or a
// bundled posting can come later than it. The list is still read, for the feed's
// version and to learn whether the box is still there — and read past the SDK's ETag
// cache (newUncachedSDKClient — a skip is rare enough to build one each time), because HEY's ETag for it is the box rows, which neither
// posting activity nor a new feed version touches. A 304 would hand back the version
// HEY had just refused, and a version HEY refuses answers 409 on every read.
//
// A box the server no longer lists, or no longer serves a changes feed for, has no
// cursor to skip to: keeping the one it had would answer 409 on every read, and
// installing an empty one would be a usage error on every read instead. Either way the
// box can't be followed any more, so it stops being watched — and nothing was skipped.
// A clock that cannot be read leaves the cursor where it was, to be tried again on the
// retry's backoff like any read that failed.
func (w *postingsWatch) skipAhead(ctx context.Context, box *watchedBox) (time.Time, bool, error) {
	// A skip that could not be made is tried again by the retry, not by the next doorbell,
	// which would only meet the same 409 and the same failing read.
	later := func() {
		box.recovery.holding = true
		w.readAgainLater(box)
	}
	client, err := newUncachedSDKClient(ctx)
	if err != nil {
		return time.Time{}, false, w.skipFailed(ctx, box.name, err, later)
	}
	listed, err := client.Boxes().List(ctx)
	if err != nil {
		return time.Time{}, false, w.skipFailed(ctx, box.name, err, later)
	}
	if listed == nil {
		return time.Time{}, false, apierr.ErrAPI(0, "could not list boxes")
	}

	for _, listedBox := range *listed {
		if listedBox.Id != box.id {
			continue
		}
		cursor, err := watchCursor(listedBox.PostingChangesUrl, "")
		if err != nil {
			return time.Time{}, false, err
		}
		if cursor.Since == "" {
			break
		}

		now, err := serverNowAnswered(ctx)
		if err != nil {
			return time.Time{}, false, w.skipFailed(ctx, box.name, err, later)
		}
		cursor.Since = watchStartSince(now)
		box.cursor = cursor
		w.newMail.skippedTo(box.id, cursor)
		w.resetLabelBaseline()
		return now, true, nil
	}

	return time.Time{}, false, w.stopWatching(box)
}

// skipFailed says what a skip-ahead's failed read — its client, its list or HEY's
// clock — comes to: nothing, when the watch is being interrupted or timed out, which is
// how a watch is meant to end; the error, when waiting will not help; and otherwise a
// warning and the retry's backoff (later), with the cursor where it was. A 500 on the
// list is a reason to try again, not to stop watching.
func (w *postingsWatch) skipFailed(ctx context.Context, name string, err error, later func()) error {
	switch {
	case ctx.Err() != nil:
		return nil //nolint:nilerr // an interrupt or a --timeout is how a watch is meant to end
	case permanentReadError(err):
		return apierr.FromSDK(err)
	default:
		fmt.Fprintf(w.errOut, "warning: could not skip %s ahead: %v\n", name, err)
		later()
		return nil
	}
}

// stopWatching drops a box the watch can't follow any longer. When it was the last one
// whose changes are reported there is nothing left to wait for — the others are only
// followed for the record — and saying so beats a watch that sits there for good,
// reporting nothing.
func (w *postingsWatch) stopWatching(box *watchedBox) error {
	fmt.Fprintf(w.errOut, "notice: %s can no longer be followed — it is gone from this account\n", box.name)
	delete(w.boxes, box.id)
	delete(w.unread, box.id)

	for _, remaining := range w.boxes {
		if remaining.reported {
			return nil
		}
	}

	return apierr.ErrNotFound("box", box.name)
}

// report hands one change on — printed, or run through the script — and says
// whether it did. A calendar change carries its calendar instead of a box, so
// box and posting are nil for it.
func (w *postingsWatch) report(ctx context.Context, event watchEvent, box *watchedBox, posting *generated.Posting) bool {
	if w.finished() || !w.reporting(event) {
		return false
	}
	if box != nil {
		if !box.reported {
			return false
		}
		event.Box = &watchEventBox{ID: box.id, Kind: box.kind, Name: box.name}
		if posting != nil {
			event.Posting = posting
			event.ThreadID = resolvePostingTopicID(*posting)
		}
	}
	if len(w.labels) > 0 {
		// --label keeps only postings whose change payload already lists the folder.
		// Deletions and resyncs carry no folders, so they never match.
		matched := labeling(posting, w.labels)
		if matched == nil {
			return false
		}
		event.Label = matched
	}
	w.reported++

	switch {
	case w.asyncScript != "":
		w.spawnScript(ctx, event)
	case w.syncScript != "":
		w.lastScriptExit = w.runScript(ctx, event)
	case w.styled:
		fmt.Fprintln(w.out, watchLine(event))
	default:
		w.writeJSON(event)
	}

	return true
}

// reporting says whether a change is handed on. --events is a union: a posting
// change is reported when its own change was asked for, or when new was and the
// posting is new mail; a resync when it was asked for, which it is by default.
func (w *postingsWatch) reporting(event watchEvent) bool {
	if !slices.Contains(postingChanges, event.Change) {
		return w.changes[event.Change]
	}

	return w.changes[event.Change] || (w.changes["new"] && event.isNew())
}

// labeling is the watched label a posting is already filed under, if any. The
// change feed's Posting carries folders when HEY includes them; that is what
// --label filters on, without a second round trip.
func labeling(posting *generated.Posting, labels []watchEventLabel) *watchEventLabel {
	if posting == nil {
		return nil
	}
	for i := range labels {
		for _, folder := range posting.Folders {
			if folder.Id == labels[i].ID {
				return &labels[i]
			}
		}
	}
	return nil
}

func (w *postingsWatch) finished() bool {
	return w.exitOnFirst && w.reported > 0
}

// announce writes a word about the watch itself to whoever reads the stream. A
// script runs per change and this is not one, so a --run-* watch isn't told,
// and it never counts towards --exit-on-first.
func (w *postingsWatch) announce(change string) {
	if w.asyncScript != "" || w.syncScript != "" {
		return
	}

	event := watchEvent{Change: change, At: watchTime(time.Now())}
	if w.styled {
		fmt.Fprintln(w.out, watchLine(event))
	} else {
		w.writeJSON(event)
	}
}

// spawnScript starts the script and leaves it to get on with it. Whether it worked,
// and whether it overlaps with the next one, is the script's business — and it outlives
// the watch, so interrupting `hey` doesn't cut a script off halfway.
//
// Only asyncScriptLimit of them run at once, though: a --since catch-up carries thousands
// of changes, and a slow script would have a process per change all fighting for the
// machine. Once they're all busy the watch waits for one to finish — or for an interrupt,
// which drops the change rather than hanging on a script that never ends.
func (w *postingsWatch) spawnScript(ctx context.Context, event watchEvent) {
	command, err := w.scriptCommand(context.WithoutCancel(ctx), w.asyncScript, event)
	if err != nil {
		fmt.Fprintf(w.errOut, "warning: could not run %q: %v\n", w.asyncScript, err)
		return
	}

	select {
	case w.running <- struct{}{}:
	case <-ctx.Done():
		return
	}

	if err := command.Start(); err != nil {
		<-w.running
		fmt.Fprintf(w.errOut, "warning: could not run %q: %v\n", w.asyncScript, err)
		return
	}

	go func() {
		_ = command.Wait()
		<-w.running
	}()
}

func (w *postingsWatch) runScript(ctx context.Context, event watchEvent) int {
	command, err := w.scriptCommand(ctx, w.syncScript, event)
	if err != nil {
		fmt.Fprintf(w.errOut, "warning: could not run %q: %v\n", w.syncScript, err)
		return 1
	}

	if err := command.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			fmt.Fprintf(w.errOut, "warning: %q exited %d\n", w.syncScript, exit.ExitCode())
			return exit.ExitCode()
		}

		fmt.Fprintf(w.errOut, "warning: could not run %q: %v\n", w.syncScript, err)
		return 1
	}

	return 0
}

// scriptCommand hands the event over twice: as JSON on the script's stdin, for jq, and
// as environment variables, for a one-liner that only wants to know what happened.
func (w *postingsWatch) scriptCommand(ctx context.Context, script string, event watchEvent) (*exec.Cmd, error) {
	payload, err := json.Marshal(event)
	if err != nil {
		return nil, err
	}

	command := shellCommand(ctx, script)
	command.Stdin = bytes.NewReader(append(payload, '\n'))
	command.Stdout = w.out
	command.Stderr = w.errOut
	command.Env = append(withoutWatchVariables(os.Environ()), event.environment()...)

	return command, nil
}

// The variables a script is handed per event. Any of them already in the
// environment — a watch started by another watch's script, say — would reach
// the script for an event that does not set it: HEY_NEW=1 on an update that is
// not new, a thread id on a deletion. They are the event's to set or leave unset.
var watchVariables = []string{
	"HEY_CHANGE", "HEY_AT", "HEY_BOX_ID", "HEY_BOX_KIND", "HEY_BOX_NAME", "HEY_LABEL_ID", "HEY_LABEL_NAME", "HEY_POSTING_ID", "HEY_THREAD_ID", "HEY_NEW",
	"HEY_CALENDAR_ID", "HEY_CALENDAR_NAME", "HEY_RECORDING_ID", "HEY_RECORDING_TYPE",
}

func withoutWatchVariables(environment []string) []string {
	return slices.DeleteFunc(slices.Clone(environment), func(variable string) bool {
		name, _, _ := strings.Cut(variable, "=")
		return slices.Contains(watchVariables, name)
	})
}

func (w *postingsWatch) writeJSON(event watchEvent) {
	payload, err := output.MarshalJSON(event)
	if err != nil {
		fmt.Fprintf(w.errOut, "warning: could not write a change: %v\n", err)
		return
	}

	fmt.Fprintln(w.out, string(payload))
}

func shellCommand(ctx context.Context, script string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.CommandContext(ctx, "cmd", "/c", script) // #nosec G204 -- running the command the caller asked for is the point
	}

	return exec.CommandContext(ctx, "sh", "-c", script) // #nosec G204 -- running the command the caller asked for is the point
}

func (e watchEvent) environment() []string {
	environment := []string{
		"HEY_CHANGE=" + e.Change,
		"HEY_AT=" + e.At,
	}
	if e.Box != nil {
		environment = append(environment,
			"HEY_BOX_ID="+strconv.FormatInt(e.Box.ID, 10),
			"HEY_BOX_KIND="+e.Box.Kind,
			"HEY_BOX_NAME="+e.Box.Name)
	}
	if e.Label != nil {
		environment = append(environment,
			"HEY_LABEL_ID="+strconv.FormatInt(e.Label.ID, 10),
			"HEY_LABEL_NAME="+e.Label.Name)
	}
	if e.PostingID != 0 {
		environment = append(environment, "HEY_POSTING_ID="+strconv.FormatInt(e.PostingID, 10))
	}
	if e.ThreadID != 0 {
		environment = append(environment, "HEY_THREAD_ID="+strconv.FormatInt(e.ThreadID, 10))
	}
	if e.Calendar != nil {
		environment = append(environment,
			"HEY_CALENDAR_ID="+strconv.FormatInt(e.Calendar.ID, 10),
			"HEY_CALENDAR_NAME="+e.Calendar.Name)
	}
	if e.RecordingID != 0 {
		environment = append(environment, "HEY_RECORDING_ID="+strconv.FormatInt(e.RecordingID, 10))
	}
	if e.RecordingType != "" {
		environment = append(environment, "HEY_RECORDING_TYPE="+e.RecordingType)
	}
	if e.isNew() {
		environment = append(environment, "HEY_NEW=1")
	} else {
		environment = append(environment, "HEY_NEW=0")
	}

	return environment
}

func watchLine(event watchEvent) string {
	var sourceName, description string
	if event.Box != nil {
		sourceName = event.Box.Name
	}
	if event.Calendar != nil {
		sourceName = event.Calendar.Name
	}
	change := event.Change
	if event.isNew() {
		change += " (new)"
	}
	switch {
	case event.Change == watchReady:
		description = "watching for changes"
	case event.Change == watchDisconnected:
		description = "connection lost — reconnecting"
	case event.Change == watchResync || event.Change == watchCalendarResync:
		description = "too much changed to follow one change at a time — skipped ahead"
	case event.Posting != nil:
		description = fmt.Sprintf("%s — %s (thread %d)", terminal.SanitizeLine(event.Posting.Creator.Name), truncate(terminal.SanitizeLine(event.Posting.Summary), 50), event.ThreadID)
	case event.Recording != nil:
		description = fmt.Sprintf("%s (%s %d)", truncate(terminal.SanitizeLine(event.Recording.Title), 50), event.RecordingType, event.RecordingID)
	case event.RecordingID != 0:
		description = fmt.Sprintf("%s %d", event.RecordingType, event.RecordingID)
	case event.Calendar != nil:
		description = fmt.Sprintf("calendar %d", event.Calendar.ID)
	default:
		description = fmt.Sprintf("posting %d", event.PostingID)
	}

	return fmt.Sprintf("%s  %-13s %-24s %s", event.At, change, terminal.SanitizeLine(sourceName), description)
}

func watchTime(at time.Time) string {
	if at.IsZero() {
		return ""
	}

	return at.UTC().Format("2006-01-02T15:04:05.000Z")
}
