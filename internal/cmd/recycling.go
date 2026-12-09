package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/output"
)

var recyclerPeriods = []generated.RecyclerPeriod{
	generated.RecyclerPeriodN1Hour,
	generated.RecyclerPeriodN1Day,
	generated.RecyclerPeriodN30Days,
	generated.RecyclerPeriodN60Days,
	generated.RecyclerPeriodN90Days,
	generated.RecyclerPeriodN2Years,
}

// recyclable is something whose mail HEY can recycle: The Feed, first and only on the
// first page, then each contact and domain recycled, then the heavy senders HEY
// suggests recycling. Period is empty for one not recycled.
type recyclable struct {
	RecyclableSGID string `json:"recyclable_sgid"`
	Type           string `json:"type"`
	Name           string `json:"name"`
	Email          string `json:"email_address,omitempty"`
	Period         string `json:"period"`
	Suggested      bool   `json:"suggested"`
}

// recyclingChange is what a change set; a nil Period stopped recycling.
type recyclingChange struct {
	AccountID      int64                     `json:"account_id"`
	RecyclableSGID string                    `json:"recyclable_sgid"`
	Period         *generated.RecyclerPeriod `json:"period"`
}

const recyclingAgentNotes = "Recycling deletes a sender's mail once it is older than a period. Acts on the linked account --account selects, or the only linked account. " +
	"Lists The Feed, the contacts and domains recycled, and on the first page the heavy senders HEY suggests recycling (suggested). " +
	"hey recycling set and stop take the recyclable_sgid from here, or feed. --page continues from the next_page cursor of an earlier listing."

func newRecyclingCommand() *cobra.Command {
	recyclingCommand := newRecyclingListCommand("recycling", "Manage which mail HEY deletes once it is old")
	recyclingCommand.AddCommand(newRecyclingListCommand("list", "List what HEY recycles"))
	recyclingCommand.AddCommand(newRecyclingSetCommand())
	recyclingCommand.AddCommand(newRecyclingStopCommand())
	return recyclingCommand
}

func newRecyclingListCommand(use, short string) *cobra.Command {
	var list pagedList
	command := &cobra.Command{
		Use:         use,
		Short:       short,
		Args:        cobra.NoArgs,
		Annotations: map[string]string{"agent_notes": recyclingAgentNotes},
		Example:     "  hey recycling\n  hey recycling list --all --json",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			read, err := recyclablesReader(cmd.Context(), sdk, cfg.AccountID)
			if err != nil {
				return err
			}
			collected, err := readPagedList(cmd.Context(), list, read)
			if err != nil {
				return err
			}
			return writePagedList(cmd, collected, fmt.Sprintf("%d recyclables", len(collected.Items)),
				func(out io.Writer, recyclables []recyclable) {
					table := newTable(out)
					table.addRow([]string{"Type", "Name", "Email", "Period", "Recyclable SGID"})
					for _, r := range recyclables {
						period := r.Period
						switch {
						case r.Suggested:
							period = "suggested"
						case period == "":
							period = "-"
						}
						table.addRow([]string{r.Type, r.Name, r.Email, period, r.RecyclableSGID})
					}
					table.print()
				},
				output.WithIDField("recyclable_sgid"),
				output.WithBreadcrumbs(output.Breadcrumb{Action: "set", Command: "hey recycling set <recyclable_sgid|feed> <period>", Description: "Recycle a sender's mail"}))
		},
	}
	list.addFlags(command)
	return command
}

func recyclablesReader(ctx context.Context, client *hey.Client, selection string) (pageReader[recyclable], error) {
	user, err := selectedAccountUser(ctx, client, selection)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, cursor string) (pageResult[recyclable], error) {
		page, err := client.Identity().ListRecyclables(ctx, user.AccountId, cursor)
		if err != nil {
			return pageResult[recyclable]{}, apierr.FromSDK(err)
		}
		var recyclables []recyclable
		if cursor == "" {
			recyclables = append(recyclables, recyclableFor(page.Feedbox, false))
		}
		for _, recycler := range page.Recyclers {
			recyclables = append(recyclables, recyclableFor(recycler, false))
		}
		for _, suggested := range page.SuggestedContacts {
			recyclables = append(recyclables, recyclableFor(suggested, true))
		}
		return pageResult[recyclable]{Items: recyclables, Cursor: page.NextPage}, nil
	}, nil
}

func recyclableFor(r generated.Recyclable, suggested bool) recyclable {
	return recyclable{
		RecyclableSGID: r.RecyclableSgid,
		Type:           r.RecyclableType,
		Name:           r.Name,
		Email:          r.EmailAddress,
		Period:         string(r.Period),
		Suggested:      suggested,
	}
}

func newRecyclingSetCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "set <recyclable_sgid|feed> <period>",
		Short: "Recycle a sender's or The Feed's mail after a period",
		Args:  usageExactArgs(2),
		Annotations: map[string]string{
			"agent_notes": "The period is 1_hour, 1_day, 30_days, 60_days, 90_days or 2_years. Takes a recyclable_sgid from hey recycling, or feed for The Feed.",
		},
		Example: "  hey recycling set feed 30_days\n  hey recycling set BAh7CEkiCGdpZAY6BkVU... 90_days",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			change, err := setRecycling(cmd.Context(), sdk, cfg.AccountID, args[0], args[1])
			if err != nil {
				return err
			}
			return writeMutation(cmd, "Recycling after "+string(*change.Period), change)
		},
	}
}

func setRecycling(ctx context.Context, client *hey.Client, selection, target, period string) (recyclingChange, error) {
	recyclerPeriod := generated.RecyclerPeriod(strings.TrimSpace(period))
	if !recyclerPeriod.Valid() {
		periods := make([]string, 0, len(recyclerPeriods))
		for _, p := range recyclerPeriods {
			periods = append(periods, string(p))
		}
		return recyclingChange{}, apierr.ErrUsage(fmt.Sprintf("period must be one of %s", strings.Join(periods, ", ")))
	}
	change, err := recyclingTarget(ctx, client, selection, target)
	if err != nil {
		return recyclingChange{}, err
	}
	if err := client.Identity().UpdateRecycler(ctx, change.AccountID, change.RecyclableSGID, recyclerPeriod); err != nil {
		return recyclingChange{}, apierr.FromSDK(err)
	}
	change.Period = &recyclerPeriod
	return change, nil
}

// recyclingTarget is the recyclable a target names in the selected account: a
// recyclable_sgid as given, or feed for The Feed, which only a listing knows.
func recyclingTarget(ctx context.Context, client *hey.Client, selection, target string) (recyclingChange, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return recyclingChange{}, apierr.ErrUsageHint("a recyclable_sgid or feed is required", "hey recycling")
	}
	user, err := selectedAccountUser(ctx, client, selection)
	if err != nil {
		return recyclingChange{}, err
	}
	change := recyclingChange{AccountID: user.AccountId, RecyclableSGID: target}
	if strings.EqualFold(target, "feed") {
		page, err := client.Identity().ListRecyclables(ctx, user.AccountId, "")
		if err != nil {
			return recyclingChange{}, apierr.FromSDK(err)
		}
		change.RecyclableSGID = page.Feedbox.RecyclableSgid
	}
	return change, nil
}

func newRecyclingStopCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "stop <recyclable_sgid|feed>",
		Short: "Stop recycling a sender's or The Feed's mail",
		Args:  usageExactOneArg(),
		Annotations: map[string]string{
			"agent_notes": "Takes a recyclable_sgid from hey recycling, or feed for The Feed. Mail already recycled is gone.",
		},
		Example: "  hey recycling stop BAh7CEkiCGdpZAY6BkVU...",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			change, err := stopRecycling(cmd.Context(), sdk, cfg.AccountID, args[0])
			if err != nil {
				return err
			}
			return writeMutation(cmd, "Recycling stopped", change)
		},
	}
}

func stopRecycling(ctx context.Context, client *hey.Client, selection, target string) (recyclingChange, error) {
	change, err := recyclingTarget(ctx, client, selection, target)
	if err != nil {
		return recyclingChange{}, err
	}
	if err := client.Identity().DeleteRecycler(ctx, change.AccountID, change.RecyclableSGID); err != nil {
		return recyclingChange{}, apierr.FromSDK(err)
	}
	return change, nil
}
