package heybrain

import (
	"context"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
)

// SpamCorpsStatus says whether you're in the HEY Spam Corps. HEY gives its members a Spam
// button in the Screener and a way to mark everything waiting there as spam.
func (e *Engine) SpamCorpsStatus(ctx context.Context) (bool, error) {
	client, err := e.APIClient()
	if err != nil {
		return false, err
	}
	identity, err := client.Identity().GetIdentity(ctx)
	if err != nil {
		return false, apierr.FromSDK(err)
	}
	return identity.SpamSpotter, nil
}

// JoinSpamCorps enlists you in the HEY Spam Corps.
func (e *Engine) JoinSpamCorps(ctx context.Context) error {
	client, err := e.APIClient()
	if err != nil {
		return err
	}
	if err = client.Identity().JoinSpamCorps(ctx); err != nil {
		return apierr.FromSDK(err)
	}
	return nil
}

// LeaveSpamCorps takes you out of the HEY Spam Corps.
func (e *Engine) LeaveSpamCorps(ctx context.Context) error {
	client, err := e.APIClient()
	if err != nil {
		return err
	}
	if err = client.Identity().LeaveSpamCorps(ctx); err != nil {
		return apierr.FromSDK(err)
	}
	return nil
}

// ScreenAllAsSpam screens out every sender named and marks what they have waiting as spam,
// HEY's "Mark all as spam". Each account's senders go to HEY in one request.
func (e *Engine) ScreenAllAsSpam(ctx context.Context, clearanceIDs []int64) error {
	if len(clearanceIDs) == 0 {
		return apierr.ErrUsage("clearance_ids is required")
	}
	if _, err := e.APIClient(); err != nil {
		return err
	}
	byAccount := map[int64][]int64{}
	for _, id := range clearanceIDs {
		if id <= 0 {
			return apierr.ErrUsage("invalid clearance ID")
		}
		var accountID int64
		if e.readDB != nil {
			_ = e.readDB.QueryRowContext(ctx, `SELECT account_id FROM clearances WHERE id = ? LIMIT 1`, id).Scan(&accountID)
		}
		byAccount[accountID] = append(byAccount[accountID], id)
	}
	for accountID, ids := range byAccount {
		client, err := e.syncer.ClientForAccount(ctx, accountID)
		if err != nil {
			return err
		}
		if _, err = client.Clearances().ScreenMany(ctx, ids, hey.ClearanceDenied, true); err != nil {
			return apierr.FromSDK(err)
		}
		if err = e.store.DeleteClearances(ctx, ids); err != nil {
			return err
		}
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", Reason: "screener"}, true)
	return nil
}
