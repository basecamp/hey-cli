package cmd

import (
	"net/http"
	"strings"
)

// servedFrom is a fixture as HEY serves it: its URLs absolute, on the origin the request
// reached. The fixtures write that origin as https://app.hey.com; a test server answers
// on its own, and a URL off the client's origin names no thread or label to the SDK's
// resolver, as it wouldn't from HEY.
func servedFrom(r *http.Request, body string) string {
	return strings.ReplaceAll(body, "https://app.hey.com", "http://"+r.Host)
}
