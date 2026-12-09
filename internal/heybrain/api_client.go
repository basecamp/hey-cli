package heybrain

import (
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
)

// APIClient is the client hey rpc reaches HEY with directly, for what the mail store
// keeps none of, such as Accounts & Settings. It is refused until the identity is
// verified, so nothing is read or changed for an account the store is not bound to.
func (e *Engine) APIClient() (*hey.Client, error) {
	if !e.identityVerified.Load() {
		return nil, apierr.ErrAuth("verifying account identity")
	}
	if sdk := e.sdk(); sdk != nil {
		return sdk, nil
	}
	return nil, apierr.ErrAuth("not signed in")
}
