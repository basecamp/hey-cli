package heybrain

import (
	"bytes"
	"net/http"
	"net/http/httptest"
)

// newHEYServer serves handler as HEY would from the test server's own origin: every
// https://app.hey.com in a body it writes names the test server instead. The SDK reads a
// posting's thread only out of a URL on the origin its client talks to, so fixtures written
// against app.hey.com would otherwise name no thread.
func newHEYServer(handler http.Handler) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(&servedFromWriter{ResponseWriter: w, origin: []byte("http://" + r.Host)}, r)
	}))
}

type servedFromWriter struct {
	http.ResponseWriter
	origin []byte
}

func (w *servedFromWriter) Write(body []byte) (int, error) {
	if _, err := w.ResponseWriter.Write(bytes.ReplaceAll(body, []byte("https://app.hey.com"), w.origin)); err != nil {
		return 0, err
	}
	return len(body), nil
}
