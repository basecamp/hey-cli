package cmd

import (
	"net/http"
	"net/http/httptest"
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

// newHEYServer is a test server whose every body is served from its own origin, as
// servedFrom serves one.
func newHEYServer(handler http.Handler) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(&servedFromWriter{ResponseWriter: w, request: r}, r)
	}))
}

type servedFromWriter struct {
	http.ResponseWriter
	request *http.Request
}

func (w *servedFromWriter) Write(body []byte) (int, error) {
	if _, err := w.ResponseWriter.Write([]byte(servedFrom(w.request, string(body)))); err != nil {
		return 0, err
	}
	return len(body), nil
}
