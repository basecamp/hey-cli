package heybrain

import (
	"context"
	"errors"
	"strconv"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/terminal"
)

// The local store holds every linked account (see StoreAccounts); a read chooses which
// of them it returns. WithAccount sets that choice for one request, 0 being all of
// them; a request without it reads the account the engine is set to, which is all of
// them unless the CLI is set to one.

type readAccountKey struct{}

// WithAccount narrows the local reads made with ctx to one linked account; 0 reads
// every account, whatever the engine is set to.
func WithAccount(ctx context.Context, accountID int64) context.Context {
	return context.WithValue(ctx, readAccountKey{}, accountID)
}

// readAccount is the account a local read returns, 0 for all of them.
func (e *Engine) readAccount(ctx context.Context) int64 {
	if id, ok := ctx.Value(readAccountKey{}).(int64); ok {
		return id
	}
	if id, err := strconv.ParseInt(e.cfg.AccountID, 10, 64); err == nil && id > 0 {
		return id
	}
	return 0
}

// The SQL conditions limiting a read to its account, by the table's alias; each takes
// accountArgs.
const (
	matchAccount        = "(? = 0 OR account_id = ?)"
	matchPostingAccount = "(? = 0 OR p.account_id = ?)"
	matchEntryAccount   = "(? = 0 OR e.account_id = ?)"
)

func (e *Engine) accountArgs(ctx context.Context) []any {
	id := e.readAccount(ctx)
	return []any{id, id}
}

// AccountDTO is a linked account as the local store serves it.
type AccountDTO struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Purpose    string `json:"purpose,omitempty"`
	Status     string `json:"status,omitempty"`
	Selected   bool   `json:"selected"`
	LocalCount int    `json:"local_count"`
}

// ListAccounts lists the linked accounts the store syncs, each with how many of its
// postings the store holds and whether it is the account reads default to.
func (e *Engine) ListAccounts(ctx context.Context) ([]AccountDTO, error) {
	if !e.identityVerified.Load() {
		return nil, apierr.ErrAuth("verifying account identity")
	}
	sdk := e.sdk()
	if sdk == nil {
		return nil, errors.New("SDK client is not initialized")
	}
	identity, err := sdk.Identity().GetIdentity(ctx)
	if err != nil {
		return nil, apierr.FromSDK(err)
	}
	if identity == nil {
		return []AccountDTO{}, nil
	}

	counts := make(map[int64]int)
	if rows, qErr := e.readDB.QueryContext(ctx, `SELECT account_id, COUNT(*) FROM postings GROUP BY account_id`); qErr == nil {
		for rows.Next() {
			var id int64
			var n int
			if rows.Scan(&id, &n) == nil {
				counts[id] = n
			}
		}
		_ = rows.Close()
	}

	selected := e.readAccount(ctx)
	synced := make(map[int64]bool)
	for _, id := range StoreAccounts(identity) {
		synced[id] = true
	}
	out := make([]AccountDTO, 0, len(identity.Accounts))
	for _, a := range identity.Accounts {
		if !synced[a.Id] {
			continue
		}
		out = append(out, AccountDTO{
			ID:         a.Id,
			Name:       terminal.SanitizeLine(a.Name),
			Purpose:    a.Purpose,
			Status:     a.Status,
			Selected:   a.Id == selected,
			LocalCount: counts[a.Id],
		})
	}
	return out, nil
}
