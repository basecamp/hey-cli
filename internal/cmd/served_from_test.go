package cmd

import (
	"net/http"
	"strings"
	"testing"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"
)

// resolvingAt gives a test that describes postings without reading them through the
// command the client a command would have read them with, on origin, and puts the one
// before it back afterwards.
func resolvingAt(t *testing.T, origin string) {
	t.Helper()
	previous := rootSDK
	rootSDK = hey.NewClient(&hey.Config{BaseURL: origin}, nil, hey.WithAuthStrategy(hey.NoCredentials{}))
	t.Cleanup(func() { rootSDK = previous })
}

// servedFrom is a fixture as HEY serves it: its URLs absolute, on the origin the request
// reached. The fixtures write that origin as https://app.hey.com; a test server answers
// on its own, and a URL off the client's origin names no thread or label to the SDK's
// resolver, as it wouldn't from HEY.
func servedFrom(r *http.Request, body string) string {
	return strings.ReplaceAll(body, "https://app.hey.com", "http://"+r.Host)
}
