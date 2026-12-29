package cmd

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/basecamp/hey-cli/internal/apierr"
)

// eventForm reads the form-encoded body an event write sends. Calendar events take forms
// rather than JSON, because that is the shape HEY's endpoints parse.
func eventForm(t *testing.T, r *http.Request) url.Values {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("reading form: %v", err)
	}
	values, err := url.ParseQuery(string(body))
	if err != nil {
		t.Fatalf("parsing form %q: %v", body, err)
	}
	return values
}

func TestEventsAddTimedEvent(t *testing.T) {
	response, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/calendar/events.json" {
			t.Errorf("request = %s %s, want POST /calendar/events.json", r.Method, r.URL.Path)
		}
		form := eventForm(t, r)
		if got := form.Get("calendar_event[summary]"); got != "Design review" {
			t.Errorf("summary = %q", got)
		}
		if got := form.Get("calendar_event[calendar_id]"); got != "9" {
			t.Errorf("calendar_id = %q", got)
		}
		if got := form.Get("calendar_event[starts_at]"); got != "2026-09-02" {
			t.Errorf("starts_at = %q", got)
		}
		if got := form.Get("calendar_event[ends_at]"); got != "2026-09-02" {
			t.Errorf("ends_at = %q, want the start date", got)
		}
		if got := form.Get("calendar_event[all_day]"); got != "0" {
			t.Errorf("all_day = %q, want 0", got)
		}
		if got := form.Get("calendar_event[starts_at_time]"); got != "14:00:00" {
			t.Errorf("starts_at_time = %q", got)
		}
		if got := form.Get("calendar_event[ends_at_time]"); got != "15:00:00" {
			t.Errorf("ends_at_time = %q", got)
		}
		if got := form.Get("calendar_event[starts_at_time_zone_name]"); got != "Europe/Zagreb" {
			t.Errorf("starts_at_time_zone_name = %q", got)
		}
		if got := form.Get("calendar_event[location]"); got != "Studio, 3rd floor" {
			t.Errorf("location = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":4821,"type":"Calendar::Event","title":"Design review"}`)
	}),
		"event", "add", "Design review", "--calendar", "9",
		"--starts-on", "2026-09-02", "--start-time", "14:00", "--end-time", "15:00",
		"--time-zone", "Europe/Zagreb", "--location", "Studio, 3rd floor")
	if err != nil {
		t.Fatalf("execute events add: %v", err)
	}
	if response.Summary != "Event created" {
		t.Errorf("summary = %q", response.Summary)
	}
	data, ok := response.Data.(map[string]any)
	if !ok || data["id"] != float64(4821) {
		t.Errorf("structured data = %#v", response.Data)
	}
}

// A time-zone flag is a promise to interpret the submitted clocks in that IANA zone. A
// typo must not be sent to HEY, which otherwise accepts it and silently falls back to the
// request's zone. Add and whole-event edit use the same preflight as occurrence edits.
func TestEventsRefuseInvalidExplicitFieldsBeforeReading(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "add time zone", args: []string{"event", "add", "Design review", "--time-zone", "Not/AZone"}, want: "invalid time-zone: Not/AZone"},
		{name: "edit time zone", args: []string{"event", "edit", "4821", "--time-zone", "Not/AZone"}, want: "invalid time-zone: Not/AZone"},
		{name: "edit reminder", args: []string{"event", "edit", "4821", "--remind", "soon"}, want: "invalid remind: soon"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				http.Error(w, "unexpected request", http.StatusInternalServerError)
			}), tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want usage error containing %q", err, tt.want)
			}
			if requests.Load() != 0 {
				t.Errorf("requests = %d, want none", requests.Load())
			}
		})
	}
}

// An event nobody named a time for is an all-day event. `hey event add "Sarah's birthday"`
// is the everyday case, and answering it with a nine-o'clock appointment would be a guess.
func TestEventsAddWithoutATimeIsAllDay(t *testing.T) {
	_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		form := eventForm(t, r)
		if got := form.Get("calendar_event[all_day]"); got != "1" {
			t.Errorf("all_day = %q, want 1", got)
		}
		if got := form.Get("calendar_event[starts_at_time]"); got != "" {
			t.Errorf("starts_at_time = %q, want none on an all-day event", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":4822,"type":"Calendar::Event","title":"Sarah's birthday"}`)
	}), "event", "add", "Sarah's birthday", "--calendar", "9", "--starts-on", "2026-09-02")
	if err != nil {
		t.Fatalf("execute events add: %v", err)
	}
}

// A start with no end runs for an hour, which is what the web form offers too.
func TestEventsAddDefaultsTheEndTime(t *testing.T) {
	_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := eventForm(t, r).Get("calendar_event[ends_at_time]"); got != "10:15:00" {
			t.Errorf("ends_at_time = %q, want an hour after 09:15", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":4823,"type":"Calendar::Event","title":"Standup"}`)
	}), "event", "add", "Standup", "--calendar", "9", "--starts-on", "2026-09-02", "--start-time", "09:15", "--time-zone", "America/Chicago")
	if err != nil {
		t.Fatalf("execute events add: %v", err)
	}
}

func TestEventsAddRepeatsAndReminds(t *testing.T) {
	_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		form := eventForm(t, r)
		if got := form.Get("repeat_frequency"); got != "every_weekday" {
			t.Errorf("repeat_frequency = %q", got)
		}
		if got := form.Get("calendar_recurrence_schedule[recurs_until_type]"); got != "count" {
			t.Errorf("recurs_until_type = %q, want count", got)
		}
		if got := form.Get("calendar_recurrence_schedule[recurs_count]"); got != "20" {
			t.Errorf("recurs_count = %q", got)
		}
		if got := form["timed_reminder_durations[]"]; len(got) != 2 || got[0] != "86400" || got[1] != "3600" {
			t.Errorf("reminders = %v, want a day and an hour in seconds", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":4824,"type":"Calendar::Event","title":"Standup"}`)
	}),
		"event", "add", "Standup", "--calendar", "9", "--start-time", "09:15", "--time-zone", "America/Chicago",
		"--repeat", "every_weekday", "--repeat-times", "20", "--remind", "1d", "--remind", "1h")
	if err != nil {
		t.Fatalf("execute events add: %v", err)
	}
}

// Without --calendar a new event goes where HEY files one when none is named:
// `owned_calendars.internal.normal.first!`. HEY lists calendars by when they were made, so the
// personal calendar (which answers 404 when filed on) and then Maybe come before it — Maybe is
// the trap that is easy to miss, because it is owned and internal and only its kind says no.
func TestEventsAddFilesOnHEYsDefaultCalendar(t *testing.T) {
	_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/calendars.json":
			_, _ = io.WriteString(w, `{"calendars":[`+
				`{"calendar":{"id":1101,"name":"","kind":"normal","personal":true}},`+
				`{"calendar":{"id":1102,"name":"Maybe","kind":"maybe","owned":true}},`+
				`{"calendar":{"id":1103,"name":"Holidays in Croatia","kind":"normal","external":true,"owned":true}},`+
				`{"calendar":{"id":1104,"name":"Family","kind":"normal"}},`+
				`{"calendar":{"id":1105,"name":"General","kind":"normal","owned":true}}]}`)
		case "/calendar/events.json":
			if got := eventForm(t, r).Get("calendar_event[calendar_id]"); got != "1105" {
				t.Errorf("calendar_id = %q, want 1105, the first ordinary calendar the reader owns", got)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":4825,"type":"Calendar::Event","title":"Design review"}`)
		default:
			http.NotFound(w, r)
		}
	}), "event", "add", "Design review", "--starts-on", "2026-09-02")
	if err != nil {
		t.Fatalf("execute events add: %v", err)
	}
}

// Maybe takes an event when it is named, but it is never the default, so a reader with no
// ordinary calendar of their own is asked to name one rather than filed on Maybe.
func TestEventsAddNeverDefaultsToMaybe(t *testing.T) {
	_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/calendars.json":
			_, _ = io.WriteString(w, `{"calendars":[`+
				`{"calendar":{"id":1101,"name":"","kind":"normal","personal":true}},`+
				`{"calendar":{"id":1102,"name":"Maybe","kind":"maybe","owned":true}}]}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}), "event", "add", "Design review", "--starts-on", "2026-09-02")
	var cliErr *apierr.Error
	if !errors.As(err, &cliErr) || cliErr.Code != apierr.CodeUsage || !strings.Contains(cliErr.Message, "no calendar to file the event on") {
		t.Fatalf("error = %v, want the no-calendar usage error", err)
	}
}

// The one that matters: HEY clears the notes, location, link, attached email, reminders and
// time zones on any write that leaves them out, so renaming an event has to send all of them
// back or it wipes the lot.
func TestEventsEditKeepsWhatItWasNotAskedToChange(t *testing.T) {
	_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/calendars.json":
			_, _ = io.WriteString(w, `{"calendars":[{"calendar":{"id":9,"name":"Work","owned":true}}]}`)
		case r.URL.Path == "/calendars/9/recordings.json":
			_, _ = io.WriteString(w, `{"Calendar::Event":[{"id":4821,"type":"Calendar::Event","title":"Design review","starts_at":"2026-09-02T12:00:00Z","ends_at":"2026-09-02T13:00:00Z","starts_at_time_zone":"Europe/Zagreb","ends_at_time_zone":"Europe/Zagreb","description":"Bring the roadmap","location":"Studio, 3rd floor","url":"https://meet.example.com/design","attached_entry":{"id":551},"reminders":[{"duration":600}]}]}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/calendar/events/4821.json":
			form := eventForm(t, r)
			if got := form.Get("calendar_event[summary]"); got != "Design review (moved)" {
				t.Errorf("summary = %q", got)
			}
			if got := form.Get("calendar_event[description]"); got != "Bring the roadmap" {
				t.Errorf("description = %q, want the notes sent back", got)
			}
			if got := form.Get("calendar_event[location]"); got != "Studio, 3rd floor" {
				t.Errorf("location = %q, want the location sent back", got)
			}
			if got := form.Get("calendar_event[url]"); got != "https://meet.example.com/design" {
				t.Errorf("url = %q, want the link sent back", got)
			}
			if got := form.Get("calendar_event[entry_id]"); got != "551" {
				t.Errorf("entry_id = %q, want the attached email sent back", got)
			}
			if got := form["timed_reminder_durations[]"]; len(got) != 1 || got[0] != "600" {
				t.Errorf("reminders = %v, want the ten-minute reminder sent back", got)
			}
			if got := form.Get("calendar_event[starts_at_time_zone_name]"); got != "Europe/Zagreb" {
				t.Errorf("starts_at_time_zone_name = %q, want the zone sent back", got)
			}
			// 12:00Z is 14:00 in Zagreb, and that wall-clock time is what HEY stores.
			if got := form.Get("calendar_event[starts_at_time]"); got != "14:00:00" {
				t.Errorf("starts_at_time = %q, want the event's own clock time", got)
			}
			if got := form.Get("calendar_event[starts_at]"); got != "2026-09-02" {
				t.Errorf("starts_at = %q", got)
			}
			// Nothing was said about guests, so nothing is said on the wire: submitting a
			// roster makes the caller the organizer and sends invitations.
			if got := form["calendar_event[attendance_email_addresses][]"]; got != nil {
				t.Errorf("attendees = %v, want none submitted", got)
			}
			_, _ = io.WriteString(w, `{"id":4821,"type":"Calendar::Event","title":"Design review (moved)"}`)
		default:
			t.Errorf("unexpected request = %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}), "event", "edit", "4821", "--title", "Design review (moved)")
	if err != nil {
		t.Fatalf("execute events edit: %v", err)
	}
}

// An all-day edit carries calendar dates without clock times.
func TestEventsEditAllDayEventOmitsClockTimes(t *testing.T) {
	_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/calendars.json":
			_, _ = io.WriteString(w, `{"calendars":[{"calendar":{"id":9,"name":"Work","owned":true}}]}`)
		case r.URL.Path == "/calendars/9/recordings.json":
			_, _ = io.WriteString(w, `{"Calendar::Event":[{"id":4821,"type":"Calendar::Event","title":"Sarah's birthday","all_day":true,"starts_at":"2026-09-02T00:00:00Z","ends_at":"2026-09-02T00:00:00Z"}]}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/calendar/events/4821.json":
			form := eventForm(t, r)
			for _, field := range []string{
				"calendar_event[starts_at_time]",
				"calendar_event[ends_at_time]",
			} {
				if form.Has(field) {
					t.Errorf("%s was sent as %q, want it left out", field, form.Get(field))
				}
			}
			_, _ = io.WriteString(w, `{"id":4821,"type":"Calendar::Event","title":"Sarah's birthday (edited)","all_day":true}`)
		default:
			t.Errorf("unexpected request = %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}), "event", "edit", "4821", "2026-09-02", "--title", "Sarah's birthday (edited)")
	if err != nil {
		t.Fatalf("execute all-day event edit: %v", err)
	}
}

// Giving a date reads that day rather than a window around today — as the window
// [day-1, day+2), since HEY's recordings window is a pair of instants and the degenerate
// same-day window can never contain a timed event.
func TestEventsEditReadsTheDayItIsGiven(t *testing.T) {
	_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/calendars.json":
			_, _ = io.WriteString(w, `{"calendars":[{"calendar":{"id":9,"name":"Work","owned":true}}]}`)
		case r.URL.Path == "/calendars/9/recordings.json":
			if got := r.URL.Query().Get("starts_on"); got != "2026-09-01" {
				t.Errorf("starts_on = %q, want the day before", got)
			}
			if got := r.URL.Query().Get("ends_on"); got != "2026-09-04" {
				t.Errorf("ends_on = %q, want two days after so a timed event is inside the window", got)
			}
			_, _ = io.WriteString(w, `{"Calendar::Event":[{"id":4821,"type":"Calendar::Event","title":"Design review","all_day":true,"starts_at":"2026-09-02T00:00:00Z","ends_at":"2026-09-02T00:00:00Z"}]}`)
		case r.Method == http.MethodPatch:
			if got := eventForm(t, r).Get("calendar_event[location]"); got != "Studio, 3rd floor" {
				t.Errorf("location = %q", got)
			}
			_, _ = io.WriteString(w, `{"id":4821,"type":"Calendar::Event","title":"Design review"}`)
		default:
			t.Errorf("unexpected request = %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}), "event", "edit", "4821", "2026-09-02", "--location", "Studio, 3rd floor")
	if err != nil {
		t.Fatalf("execute events edit: %v", err)
	}
}

// --calendar is where the event moves to, so it is not where the event is looked for: the
// event is found on the calendar it is on now, and the update names the one it moves to.
func TestEventsEditMovesTheEventToAnotherCalendar(t *testing.T) {
	var read []string
	response, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/calendars.json":
			_, _ = io.WriteString(w, `{"calendars":[{"calendar":{"id":12,"name":"Nina","owned":true}},{"calendar":{"id":9,"name":"Elena","owned":true}}]}`)
		case r.URL.Path == "/calendars/9/recordings.json":
			read = append(read, r.URL.Path)
			_, _ = io.WriteString(w, `{"Calendar::Event":[{"id":4821,"type":"Calendar::Event","title":"Parent-teacher conference","starts_at":"2026-10-01T15:00:00Z","ends_at":"2026-10-01T15:30:00Z","calendar":{"id":9}}]}`)
		case r.URL.Path == "/calendars/12/recordings.json":
			read = append(read, r.URL.Path)
			_, _ = io.WriteString(w, `{}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/calendar/events/4821.json":
			form := eventForm(t, r)
			if got := form.Get("calendar_event[calendar_id]"); got != "12" {
				t.Errorf("calendar_id = %q, want the calendar it moves to", got)
			}
			if got := form.Get("calendar_event[summary]"); got != "Parent-teacher conference" {
				t.Errorf("summary = %q, want the title kept", got)
			}
			_, _ = io.WriteString(w, `{"id":4821,"type":"Calendar::Event","title":"Parent-teacher conference","calendar":{"id":12}}`)
		default:
			t.Errorf("unexpected request = %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}), "event", "edit", "4821", "2026-10-01", "--calendar", "12")
	if err != nil {
		t.Fatalf("execute event edit: %v", err)
	}
	if !response.OK {
		t.Errorf("response = %+v, want ok", response)
	}
	if want := "/calendars/12/recordings.json /calendars/9/recordings.json"; strings.Join(read, " ") != want {
		t.Errorf("read %v, want the calendar it moves to and then the one it is on", read)
	}
}

// HEY does not refuse a move it will not make — an invitation moves only onto a calendar
// nobody else is on — it answers with the event where it was. That is not an update.
func TestEventsEditSaysSoWhenHEYKeepsTheEventWhereItWas(t *testing.T) {
	_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/calendars.json":
			_, _ = io.WriteString(w, `{"calendars":[{"calendar":{"id":9,"name":"Elena","owned":true}},{"calendar":{"id":12,"name":"Family","owned":true}}]}`)
		case r.URL.Path == "/calendars/9/recordings.json":
			_, _ = io.WriteString(w, `{"Calendar::Event":[{"id":4821,"type":"Calendar::Event","title":"Swim meet","starts_at":"2026-10-03T08:00:00Z","ends_at":"2026-10-03T11:00:00Z","calendar":{"id":9}}]}`)
		case r.URL.Path == "/calendars/12/recordings.json":
			_, _ = io.WriteString(w, `{}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/calendar/events/4821.json":
			_, _ = io.WriteString(w, `{"id":4821,"type":"Calendar::Event","title":"Swim meet","calendar":{"id":9}}`)
		default:
			t.Errorf("unexpected request = %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}), "event", "edit", "4821", "2026-10-03", "--calendar", "12")

	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Code != apierr.CodeForbidden {
		t.Fatalf("error = %v, want a forbidden refusal", err)
	}
	if want := "HEY did not move event 4821 to calendar 12; it is still on calendar 9"; apiErr.Message != want {
		t.Errorf("message = %q, want %q", apiErr.Message, want)
	}
}

// An older HEY redirects after an update rather than answering with the event, so the answer
// names no calendar; the event is read again on the day it starts to see where it is.
func TestEventsEditReadsAMoveBackWhenHEYDoesNotSayWhereTheEventIs(t *testing.T) {
	for _, tt := range []struct {
		name, onCalendar, wantErr string
	}{
		{name: "moved", onCalendar: "12"},
		{name: "kept where it was", onCalendar: "9", wantErr: "HEY did not move event 4821 to calendar 12; it is still on calendar 9"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			moved := false
			event := func(calendar string) string {
				return `{"Calendar::Event":[{"id":4821,"type":"Calendar::Event","title":"Swim meet","starts_at":"2026-10-03T08:00:00Z","ends_at":"2026-10-03T11:00:00Z","calendar":{"id":` + calendar + `}}]}`
			}
			_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/calendars.json":
					_, _ = io.WriteString(w, `{"calendars":[{"calendar":{"id":9,"name":"Elena","owned":true}},{"calendar":{"id":12,"name":"Nina","owned":true}}]}`)
				case r.URL.Path == "/calendars/9/recordings.json":
					if !moved || tt.onCalendar == "9" {
						_, _ = io.WriteString(w, event("9"))
						return
					}
					_, _ = io.WriteString(w, `{}`)
				case r.URL.Path == "/calendars/12/recordings.json":
					if moved && tt.onCalendar == "12" {
						_, _ = io.WriteString(w, event("12"))
						return
					}
					_, _ = io.WriteString(w, `{}`)
				case r.Method == http.MethodPatch && r.URL.Path == "/calendar/events/4821.json":
					moved = true
					_, _ = io.WriteString(w, `{"id":4821,"type":"Calendar::Event"}`)
				default:
					t.Errorf("unexpected request = %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}), "event", "edit", "4821", "2026-10-03", "--calendar", "12")

			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("execute event edit: %v", err)
				}
				return
			}
			var apiErr *apierr.Error
			if !errors.As(err, &apiErr) || apiErr.Code != apierr.CodeForbidden || apiErr.Message != tt.wantErr {
				t.Fatalf("error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

// The read-back reads UTC days, and HEY may have kept the day the event started on as well
// as the one it was asked to start on, so it reads from a day before the earlier to a day
// after the later.
func TestEventsEditReadsAMoveBackAroundBothDays(t *testing.T) {
	var window []string
	moved := false
	_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/calendars.json":
			_, _ = io.WriteString(w, `{"calendars":[{"calendar":{"id":9,"name":"Elena","owned":true}},{"calendar":{"id":12,"name":"Nina","owned":true}}]}`)
		case r.URL.Path == "/calendars/9/recordings.json" && !moved:
			_, _ = io.WriteString(w, `{"Calendar::Event":[{"id":4821,"type":"Calendar::Event","title":"School trip","all_day":true,"starts_at":"2026-10-03T00:00:00Z","ends_at":"2026-10-03T00:00:00Z","calendar":{"id":9}}]}`)
		case r.URL.Path == "/calendars/9/recordings.json":
			window = []string{r.URL.Query().Get("starts_on"), r.URL.Query().Get("ends_on")}
			_, _ = io.WriteString(w, `{}`)
		case r.URL.Path == "/calendars/12/recordings.json" && moved:
			_, _ = io.WriteString(w, `{"Calendar::Event":[{"id":4821,"type":"Calendar::Event","title":"School trip","all_day":true,"starts_at":"2026-10-10T00:00:00Z","ends_at":"2026-10-10T00:00:00Z","calendar":{"id":12}}]}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/calendar/events/4821.json":
			moved = true
			_, _ = io.WriteString(w, `{"id":4821,"type":"Calendar::Event"}`)
		default:
			t.Errorf("unexpected request = %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}), "event", "edit", "4821", "2026-10-03", "--calendar", "12", "--starts-on", "2026-10-10", "--ends-on", "2026-10-10")
	if err != nil {
		t.Fatalf("execute event edit: %v", err)
	}
	if want := []string{"2026-10-02", "2026-10-12"}; strings.Join(window, " ") != strings.Join(want, " ") {
		t.Errorf("read back %v, want %v", window, want)
	}
}

// A read-back that fails after the write went through keeps its own code, so a caller can
// tell an expired sign-in or a missing calendar from HEY refusing the move.
func TestEventsEditKeepsTheCodeOfAFailedReadBack(t *testing.T) {
	moved := false
	_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/calendars.json":
			_, _ = io.WriteString(w, `{"calendars":[{"calendar":{"id":9,"name":"Elena","owned":true}}]}`)
		case r.URL.Path == "/calendars/9/recordings.json" && !moved:
			_, _ = io.WriteString(w, `{"Calendar::Event":[{"id":4821,"type":"Calendar::Event","title":"Swim meet","all_day":true,"starts_at":"2026-10-03T00:00:00Z","ends_at":"2026-10-03T00:00:00Z","calendar":{"id":9}}]}`)
		case r.URL.Path == "/calendars/9/recordings.json":
			http.NotFound(w, r)
		case r.Method == http.MethodPatch && r.URL.Path == "/calendar/events/4821.json":
			moved = true
			_, _ = io.WriteString(w, `{"id":4821,"type":"Calendar::Event"}`)
		default:
			t.Errorf("unexpected request = %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}), "event", "edit", "4821", "2026-10-03", "--calendar", "12")

	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Code != apierr.CodeNotFound {
		t.Fatalf("error = %v, want the read-back's own not-found", err)
	}
	if want := "HEY saved event 4821 without saying which calendar it is on"; !strings.HasPrefix(apiErr.Message, want) {
		t.Errorf("message = %q, want it to start %q", apiErr.Message, want)
	}
}

// The event is looked for calendar by calendar, so a calendar after the one it is on that
// cannot be read is never asked.
func TestEventsEditStopsAtTheCalendarTheEventIsOn(t *testing.T) {
	_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/calendars.json":
			_, _ = io.WriteString(w, `{"calendars":[{"calendar":{"id":9,"name":"Elena","owned":true}},{"calendar":{"id":12,"name":"Nina","owned":true}}]}`)
		case r.URL.Path == "/calendars/9/recordings.json":
			_, _ = io.WriteString(w, `{"Calendar::Event":[{"id":4821,"type":"Calendar::Event","title":"Swim meet","all_day":true,"starts_at":"2026-10-03T00:00:00Z","ends_at":"2026-10-03T00:00:00Z","calendar":{"id":9}}]}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/calendar/events/4821.json":
			_, _ = io.WriteString(w, `{"id":4821,"type":"Calendar::Event","title":"Swim meet (moved)","calendar":{"id":9}}`)
		default:
			t.Errorf("unexpected request = %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}), "event", "edit", "4821", "2026-10-03", "--title", "Swim meet (moved)")
	if err != nil {
		t.Fatalf("execute event edit: %v", err)
	}
}

// HEY answers 404 for a calendar it will not file on — the personal calendar, a subscription —
// and for an event deleted since it was read, so the refusal names the move rather than
// guessing which.
func TestEventsEditNamesTheCalendarHEYWillNotFileOn(t *testing.T) {
	_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/calendars.json":
			_, _ = io.WriteString(w, `{"calendars":[{"calendar":{"id":9,"name":"Elena","owned":true}},{"calendar":{"id":14,"name":"US Holidays","owned":true,"external":true}}]}`)
		case r.URL.Path == "/calendars/9/recordings.json":
			_, _ = io.WriteString(w, `{"Calendar::Event":[{"id":4821,"type":"Calendar::Event","title":"Swim meet","starts_at":"2026-10-03T08:00:00Z","ends_at":"2026-10-03T11:00:00Z","calendar":{"id":9}}]}`)
		case r.URL.Path == "/calendars/14/recordings.json":
			_, _ = io.WriteString(w, `{}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/calendar/events/4821.json":
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected request = %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}), "event", "edit", "4821", "2026-10-03", "--calendar", "14")

	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Code != apierr.CodeNotFound {
		t.Fatalf("error = %v, want a not-found naming the calendar", err)
	}
	if want := "HEY answered not found moving event 4821 to calendar 14"; apiErr.Message != want {
		t.Errorf("message = %q, want %q", apiErr.Message, want)
	}
}

// Writing blind would clear the notes, location, link and reminders of whichever event 4821
// turns out to be, so an event that cannot be read is not written.
func TestEventsEditRefusesAnEventItCannotRead(t *testing.T) {
	var writes atomic.Int32
	_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/calendars.json":
			_, _ = io.WriteString(w, `{"calendars":[{"calendar":{"id":9,"name":"Work","owned":true}}]}`)
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}), "event", "edit", "4821", "--title", "Design review (moved)")
	if err == nil || !strings.Contains(err.Error(), `event "4821" not found`) {
		t.Fatalf("error = %v, want a not-found refusal", err)
	}
	if writes.Load() != 0 {
		t.Errorf("writes = %d, want none", writes.Load())
	}
}

// An id alone deletes the whole event. It is read first, only to make sure it is not a day
// of a series written out on its own; a series, or an id the read does not find, is deleted.
func TestEventsDeleteCommand(t *testing.T) {
	for _, tt := range []struct {
		name, recordings string
	}{
		{name: "the series", recordings: `{"Calendar::Event":[{"id":4821,"type":"Calendar::Event","title":"Design review","recurring":true,"starts_at":"2026-09-01T12:00:00Z","ends_at":"2026-09-01T13:00:00Z"}]}`},
		{name: "not found in the year", recordings: `{}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var deleted atomic.Int32
			response, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/calendars.json":
					_, _ = io.WriteString(w, `{"calendars":[{"calendar":{"id":9,"name":"Work","owned":true}}]}`)
				case r.Method == http.MethodGet && r.URL.Path == "/calendars/9/recordings.json":
					_, _ = io.WriteString(w, tt.recordings)
				case r.Method == http.MethodDelete && r.URL.Path == "/calendar/events/4821.json":
					deleted.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request = %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}), "event", "delete", "4821")
			if err != nil {
				t.Fatalf("execute events delete: %v", err)
			}
			if deleted.Load() != 1 {
				t.Errorf("deletes = %d, want one", deleted.Load())
			}
			if response.Summary != "Event deleted" {
				t.Errorf("summary = %q", response.Summary)
			}
		})
	}
}

func TestParseNotice(t *testing.T) {
	tests := []struct {
		notice  string
		seconds float64
		invalid bool
	}{
		{notice: "10m", seconds: 600},
		{notice: "1h", seconds: 3600},
		{notice: "2d", seconds: 172800},
		{notice: "90s", seconds: 90},
		{notice: "0m", invalid: true},
		{notice: "-1h", invalid: true},
		{notice: "0d", invalid: true},
		{notice: "tomorrow", invalid: true},
		{notice: "d", invalid: true},
	}
	for _, tt := range tests {
		duration, err := parseNotice(tt.notice)
		if tt.invalid {
			if err == nil {
				t.Errorf("parseNotice(%q) = %v, want an error", tt.notice, duration)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseNotice(%q): %v", tt.notice, err)
			continue
		}
		if duration.Seconds() != tt.seconds {
			t.Errorf("parseNotice(%q) = %v, want %v seconds", tt.notice, duration, tt.seconds)
		}
	}
}
