package heybrain

import (
	"context"

	"github.com/basecamp/hey-cli/internal/apierr"
)

// testImboxState is what the tests read back from the local store: how many postings
// and Screener clearances it holds, and the Imbox's unseen postings.
type testImboxState struct {
	LocalCount           int
	ScreenerPendingCount int
	NewForYou            []PostingDTO
}

// testImbox reads testImboxState behind the same identity gate as the engine's reads.
func (e *Engine) testImbox(ctx context.Context) (testImboxState, error) {
	if !e.identityVerified.Load() {
		return testImboxState{}, apierr.ErrAuth("verifying account identity")
	}
	var out testImboxState
	_ = e.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM postings`).Scan(&out.LocalCount)
	_ = e.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM clearances`).Scan(&out.ScreenerPendingCount)
	items, err := e.queryPostings(ctx, `SELECT `+postingSelectCols+` FROM postings WHERE box_kind = 'imbox' AND bubbled_up = 0 AND seen = 0 ORDER BY active_at DESC, id DESC`)
	out.NewForYou = items
	return out, err
}
