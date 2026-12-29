package mcpserver

import (
	"slices"

	"github.com/basecamp/mcp/catalog"
)

// DomainSpecs curates which slice of the hey-sdk surface each domain gateway
// tool exposes, in tool display order. Tags are hey-sdk's OpenAPI tags (each
// operation carries exactly one); a spec may merge several tags into one
// tool. This mapping is the only hand-maintained part of the catalog —
// everything else derives from the SDK model via the toolkit.
//
// The domains cover everyday mail, task and calendar work. Tags left unmapped are
// reported in Catalog.Unmapped and pinned by tests, so growing the surface
// is a one-line change here plus a snapshot refresh.
var DomainSpecs = []catalog.DomainSpec{
	{
		Key:   "boxes",
		Title: "HEY Boxes",
		Tags:  []string{"Boxes"},
		Blurb: "HEY mail boxes: the Imbox, The Feed, the Paper Trail, Reply Later, Set Aside and Bubble Up, box groups and designations, and incremental posting changes. " +
			boxPaging,
	},
	{
		Key:   "search",
		Title: "HEY Search",
		Tags:  []string{"Search"},
		Blurb: "Search HEY mail: advanced search with the same refinements the search page offers.",
	},
	{
		Key:   "threads",
		Title: "HEY Threads",
		Tags:  []string{"Topics", "Entries", "Messages"},
		Blurb: "HEY email threads: topics and their entries, renaming a thread, full message content, replies and forwards, drafts, and triage (trash, spam, restore, move). create_message, create_reply and update_message only ever save drafts: they never send or schedule mail, and a request to send, schedule or triage in the same call is refused. Updating a scheduled draft clears its schedule. The person can have a draft shown or revised as they like, and sends it with one press of their own: from its page in HEY (app_url), with `hey draft send <id>`, or on a confirmation this assistant asks for, where it can. Each draft save's note says which this client has.",
	},
	{
		Key:   "contacts",
		Title: "HEY Contacts & Screener",
		Tags:  []string{"Contacts"},
		Blurb: "HEY contacts and The Screener: contact records and notes, bundling, and clearance (screening) decisions.",
	},
	{
		Key:   "todos",
		Title: "HEY Calendar To-dos",
		Tags:  []string{"Calendar Todos"},
		Blurb: "HEY Calendar to-dos: create, update, complete, uncomplete, and delete. Read existing to-dos through the calendar domain's get_calendar_recordings.",
	},
	{
		Key:   "calendar",
		Title: "HEY Calendars",
		Tags:  []string{"Calendars", "Calendar Periods"},
		Blurb: "HEY Calendars: list calendars, read their recordings (to-dos and events — the to-do read path), toggle calendar visibility, and read a day or week as HEY draws it (repeating events expanded into occurrences, plus habits), or a year as a grid of days with its all-day and multi-day events.",
	},
	{
		Key:   "timetracks",
		Title: "HEY Calendar Time Tracks",
		Tags:  []string{"Calendar Time Tracks"},
		Blurb: "HEY Calendar time tracks: start tracking, read the ongoing track, stop it (update_time_track with ends_at, optionally filing it under a category_title), record a finished stretch, list, edit or delete completed tracks, and list the categories.",
	},
	{
		Key:   "habits",
		Title: "HEY Calendar Habits",
		Tags:  []string{"Calendar Habits"},
		Blurb: "HEY Calendar habits: create, update, stop, resume and delete habits, and mark or unmark a day complete. List habits through the calendar domain's week read.",
	},
	{
		Key:   "journal",
		Title: "HEY Calendar Journal",
		Tags:  []string{"Calendar Journal"},
		Blurb: "HEY Calendar journal: list and search entries, read one day's entry, and write it. A write replaces the whole entry, so read it first; empty content deletes it.",
	},
	{
		Key:   "identity",
		Title: "HEY Identity",
		Tags:  []string{"Identity"},
		Blurb: "Your HEY identity: accounts, senders, and preferences — the acting_sender_id and acting_user_id lookups that replies and contact writes ask for.",
	},
}

// boxPaging says how HEY sizes a box's pages, in either mode.
const boxPaging = "HEY sizes each page: The Feed sends 2 threads, then 6, 9 and 12, and the other boxes 30, then 10, so a short page isn't the end of a box; one with next_page has more."

// readOnlyBlurbs replace, for a read-only server, the blurb of every domain
// that has a write action and still serves a read: the gateway drops every
// write, and a blurb describing one (create_message, designations, bundling,
// toggling a calendar) would point the model at an action this server doesn't
// list. TestReadOnlyBlurbsCoverEveryWritingDomain holds that every such domain
// is here; search writes nothing, and todos and habits, all writes, aren't
// served read-only.
var readOnlyBlurbs = map[string]string{
	"boxes":      "HEY mail boxes: the Imbox, The Feed, the Paper Trail, Reply Later, Set Aside and Bubble Up, box groups, and incremental posting changes. " + boxPaging,
	"threads":    "HEY email threads: topics and their entries, full message content, and drafts. These actions only read: nothing here sends, saves or changes mail.",
	"contacts":   "HEY contacts and The Screener: contact records and notes, the contacts mail can be addressed to, and the senders waiting in The Screener. These actions only read: nothing here screens, bundles or changes a contact.",
	"calendar":   "HEY Calendars: list calendars, read their recordings (to-dos and events), and read a day or week as HEY draws it (repeating events expanded into occurrences, plus habits), or a year as a grid of days with its all-day and multi-day events.",
	"timetracks": "HEY Calendar time tracks: read the ongoing track, list completed tracks and list the categories. These actions only read: nothing here starts, stops or changes a track.",
	"journal":    "HEY Calendar journal: list and search entries and read one day's entry. These actions only read: nothing here writes the journal.",
	"identity":   "Your HEY identity: accounts, senders, and preferences.",
}

// domainSpecs is DomainSpecs as a server serves it: with the read-only
// blurbs when it is read-only.
func domainSpecs(readOnly bool) []catalog.DomainSpec {
	specs := slices.Clone(DomainSpecs)
	if readOnly {
		for i, spec := range specs {
			if blurb, ok := readOnlyBlurbs[spec.Key]; ok {
				specs[i].Blurb = blurb
			}
		}
	}
	return specs
}
