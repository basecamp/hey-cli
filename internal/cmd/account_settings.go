package cmd

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/store"
)

// accountSettings is what `hey account settings` shows: the identity's date and time
// settings, undo send, and the address new mail goes out from. A nil DefaultSender sends
// from the address last used.
type accountSettings struct {
	TimeZone      string         `json:"time_zone"`
	TimeZoneName  string         `json:"time_zone_name,omitempty"`
	AutoTimeZone  bool           `json:"auto_time_zone"`
	TimeFormat    string         `json:"time_format"`
	WeekStart     string         `json:"week_start"`
	UndoSend      bool           `json:"undo_send"`
	DefaultSender *defaultSender `json:"default_sender"`
}

type defaultSender struct {
	ID    int64  `json:"id"`
	Email string `json:"email"`
}

type timeZoneChange struct {
	AutoTimeZone bool   `json:"auto_time_zone"`
	TimeZone     string `json:"time_zone,omitempty"`
}

var settingsBreadcrumb = output.Breadcrumb{Action: "settings", Command: "hey account settings", Description: "Show the settings"}

func newAccountSettingsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "settings",
		Short: "Show the identity's date, time and sending settings",
		Args:  cobra.NoArgs,
		Annotations: map[string]string{
			"agent_notes": "Identity-wide, whatever --account selects: time_zone and auto_time_zone, time_format (12h or 24h), week_start, undo_send and default_sender, which is null when mail goes out from the address last used. Change them with hey account time-zone, time-format, week-start, undo-send and senders default.",
		},
		Example: "  hey account settings\n  hey account settings --json",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			settings, err := readAccountSettings(cmd.Context(), rootSDK)
			if err != nil {
				return err
			}
			if writer.IsStyled() {
				timeZone := settings.TimeZone
				if settings.AutoTimeZone {
					timeZone += " (automatic)"
				}
				sender := "the address last used"
				if settings.DefaultSender != nil {
					sender = settings.DefaultSender.Email
				}
				table := newTable(cmd.OutOrStdout())
				table.addRow([]string{"Time zone", timeZone})
				table.addRow([]string{"Time format", settings.TimeFormat})
				table.addRow([]string{"Week starts on", settings.WeekStart})
				table.addRow([]string{"Undo send", switchWord(settings.UndoSend)})
				table.addRow([]string{"Default sender", sender})
				table.print()
				return nil
			}
			return writeOK(settings, output.WithSummary("Account settings"))
		},
	}
}

func readAccountSettings(ctx context.Context, client *hey.Client) (accountSettings, error) {
	identity, err := client.Identity().GetIdentity(ctx)
	if err != nil {
		return accountSettings{}, apierr.FromSDK(err)
	}
	if identity == nil {
		return accountSettings{}, apierr.ErrAPI(0, "HEY returned no identity data")
	}
	settings := accountSettings{
		TimeZone:     identity.TimeZone,
		TimeZoneName: identity.TimeZoneName,
		AutoTimeZone: identity.AutoTimeZone,
		TimeFormat:   timeFormatWord(identity.TimeFormat),
		WeekStart:    weekdayWord(time.Weekday(identity.FirstWeekDay)),
		UndoSend:     identity.UndoSend,
	}
	for _, sender := range identity.Senders {
		if sender.Default {
			settings.DefaultSender = &defaultSender{ID: sender.Id, Email: sender.EmailAddress}
			break
		}
	}
	return settings, nil
}

func newAccountTimeZoneCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "time-zone <zone|auto>",
		Short: "Set the time zone, or follow the computer's",
		Args:  usageExactOneArg(),
		Annotations: map[string]string{
			"agent_notes": "auto turns automatic time zone on, keeping the stored zone; a zone name such as Europe/Zagreb turns it off and stores that zone. HEY checks the zone name.",
		},
		Example: "  hey account time-zone Europe/Zagreb\n  hey account time-zone auto",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			change, err := setTimeZone(cmd.Context(), rootSDK, args[0])
			if err != nil {
				return err
			}
			summary := "Time zone set to " + change.TimeZone
			if change.AutoTimeZone {
				summary = "Time zone set to automatic"
			}
			return writeMutation(cmd, summary, change, output.WithBreadcrumbs(settingsBreadcrumb))
		},
	}
}

func setTimeZone(ctx context.Context, client *hey.Client, zone string) (timeZoneChange, error) {
	zone = strings.TrimSpace(zone)
	if zone == "" {
		return timeZoneChange{}, apierr.ErrUsage("time zone must be a zone name or auto")
	}
	change := timeZoneChange{AutoTimeZone: strings.EqualFold(zone, "auto")}
	if !change.AutoTimeZone {
		change.TimeZone = zone
	}
	if err := client.Identity().UpdateAutoTimeZone(ctx, change.AutoTimeZone, change.TimeZone); err != nil {
		return timeZoneChange{}, apierr.FromSDK(err)
	}
	return change, nil
}

func newAccountTimeFormatCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "time-format <12h|24h>",
		Short:   "Show times on a 12-hour or 24-hour clock",
		Args:    usageExactOneArg(),
		Example: "  hey account time-format 24h",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			format, err := setTimeFormat(cmd.Context(), rootSDK, args[0])
			if err != nil {
				return err
			}
			return writeMutation(cmd, "Time format set to "+format, map[string]string{"time_format": format},
				output.WithBreadcrumbs(settingsBreadcrumb))
		},
	}
}

// setTimeFormat answers the format HEY stored.
func setTimeFormat(ctx context.Context, client *hey.Client, format string) (string, error) {
	var requested hey.TimeFormat
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "12h":
		requested = hey.TimeFormatTwelveHour
	case "24h":
		requested = hey.TimeFormatTwentyFourHour
	default:
		return "", apierr.ErrUsage(fmt.Sprintf("time format must be 12h or 24h, not %q", format))
	}
	stored, err := client.Identity().UpdateTimeFormat(ctx, requested)
	if err != nil {
		return "", apierr.FromSDK(err)
	}
	return timeFormatWord(stored), nil
}

func newAccountWeekStartCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "week-start <day>",
		Short:   "Choose the day calendar weeks start on",
		Args:    usageExactOneArg(),
		Example: "  hey account week-start monday",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			day, err := setWeekStart(cmd.Context(), rootSDK, args[0])
			if err != nil {
				return err
			}
			writeThroughStore(cmd.Context(), func(s *store.Store) { rememberWeekStart(cmd.Context(), s, day) })
			word := weekdayWord(day)
			return writeMutation(cmd, "Weeks start on "+word, map[string]string{"week_start": word},
				output.WithBreadcrumbs(settingsBreadcrumb))
		},
	}
}

// setWeekStart answers the day HEY stored.
func setWeekStart(ctx context.Context, client *hey.Client, day string) (time.Weekday, error) {
	requested, err := parseWeekday(day)
	if err != nil {
		return 0, err
	}
	stored, err := client.Identity().UpdateFirstWeekDay(ctx, requested)
	if err != nil {
		return 0, apierr.FromSDK(err)
	}
	return stored, nil
}

func parseWeekday(value string) (time.Weekday, error) {
	for day := time.Sunday; day <= time.Saturday; day++ {
		if strings.EqualFold(strings.TrimSpace(value), day.String()) {
			return day, nil
		}
	}
	return 0, apierr.ErrUsage(fmt.Sprintf("week start must be a day of the week, such as monday, not %q", value))
}

func newAccountUndoSendCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "undo-send <on|off>",
		Short:   "Turn undo send on or off",
		Args:    usageExactOneArg(),
		Example: "  hey account undo-send off",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			enabled, err := parseSwitch(args[0], "undo send")
			if err != nil {
				return err
			}
			if err := setUndoSend(cmd.Context(), rootSDK, enabled); err != nil {
				return err
			}
			return writeMutation(cmd, "Undo send turned "+switchWord(enabled), map[string]bool{"undo_send": enabled},
				output.WithBreadcrumbs(settingsBreadcrumb))
		},
	}
}

func setUndoSend(ctx context.Context, client *hey.Client, enabled bool) error {
	return apierr.FromSDK(client.Identity().UpdateUndoSend(ctx, enabled))
}

func timeFormatWord(format generated.TimeFormat) string {
	if format == hey.TimeFormatTwentyFourHour {
		return "24h"
	}
	return "12h"
}

func weekdayWord(day time.Weekday) string {
	return strings.ToLower(day.String())
}

func parseSwitch(value, setting string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "on":
		return true, nil
	case "off":
		return false, nil
	default:
		return false, apierr.ErrUsage(fmt.Sprintf("%s must be on or off, not %s", setting, strconv.Quote(value)))
	}
}

func switchWord(on bool) string {
	if on {
		return "on"
	}
	return "off"
}
