package mail

import (
	"errors"
	"fmt"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"
)

// NotDeliveredError is a send HEY refused: it kept the message as a draft instead, and
// DraftID names that draft.
type NotDeliveredError struct {
	DraftID int64
}

func (e *NotDeliveredError) Error() string {
	return fmt.Sprintf("HEY kept this message as draft %d instead of sending it, usually because the account has reached its sending limit", e.DraftID)
}

// NotDelivered reads a send's error. HEY answers a delivery it refuses — the account at
// its sending limit, nobody it could deliver to, a delivery it could not queue — by keeping
// the message as a draft and redirecting to it. The SDK follows no redirect from a send: it
// reports the redirect as an API error, naming the draft in KeptDraftID when the redirect
// names one. That is a NotDeliveredError naming the draft; any other error, a redirect
// that names no draft included, is returned as it is.
func NotDelivered(err error) error {
	var sdkErr *hey.Error
	if errors.As(err, &sdkErr) && sdkErr.KeptDraftID != 0 {
		return &NotDeliveredError{DraftID: sdkErr.KeptDraftID}
	}
	return err
}
