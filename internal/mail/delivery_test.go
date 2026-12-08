package mail

import (
	"errors"
	"net/http"
	"testing"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"
)

// A send's error names the draft HEY kept only when the SDK read one off the redirect; any
// other error, a redirect naming no draft included, is left as it is.
func TestNotDelivered(t *testing.T) {
	kept := hey.ErrAPI(http.StatusFound, "HEY did not send the message")
	kept.KeptDraftID = 2201
	var refused *NotDeliveredError
	if err := NotDelivered(kept); !errors.As(err, &refused) || refused.DraftID != 2201 {
		t.Errorf("kept draft: err = %v, want a refusal naming draft 2201", err)
	}

	for _, err := range []error{
		nil,
		hey.ErrAPI(http.StatusSeeOther, "HEY did not send entry 2201"),
		hey.ErrAPI(http.StatusUnprocessableEntity, "Subject can't be blank"),
		errors.New("connection reset"),
	} {
		if got := NotDelivered(err); got != err {
			t.Errorf("NotDelivered(%v) = %v, want it unchanged", err, got)
		}
	}
}
