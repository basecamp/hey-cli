package cmd

import (
	"net/http"
	"regexp"
)

// heyFormAnswer answers a form write as HEY answers it when the write succeeds, read from
// haystack's controllers: a redirect to the page the browser shows next for the writes that
// redirect, and no content for the ones that answer a Turbo Stream or JSON. The SDK takes
// only that answer as success (hey-sdk's formSuccess), so a test server that answered every
// write with a 204 would have each of these refused.
func heyFormAnswer(w http.ResponseWriter, r *http.Request) {
	for _, write := range formWriteRedirects {
		if write.method == r.Method && write.path.MatchString(r.URL.Path) {
			w.Header().Set("Location", write.path.ReplaceAllString(r.URL.Path, write.to))
			w.WriteHeader(http.StatusFound)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

var formWriteRedirects = []struct {
	method string
	path   *regexp.Regexp
	to     string
}{
	{http.MethodPost, regexp.MustCompile(`^/collections$`), "/collections"},
	{http.MethodDelete, regexp.MustCompile(`^/collections/\d+$`), "/collections"},
	{http.MethodPost, regexp.MustCompile(`^/topics/(\d+)/collecting$`), "/topics/$1"},
	{http.MethodDelete, regexp.MustCompile(`^/topics/(\d+)/collecting$`), "/topics/$1"},
	{http.MethodPost, regexp.MustCompile(`^/workflows$`), "/workflows"},
	{http.MethodPatch, regexp.MustCompile(`^/workflows/(\d+)$`), "/workflows/$1"},
	{http.MethodDelete, regexp.MustCompile(`^/workflows/\d+$`), "/workflows"},
	{http.MethodPatch, regexp.MustCompile(`^/workflows/(\d+)/stages/(\d+)$`), "/workflows/$1/stages/$2"},
	{http.MethodPost, regexp.MustCompile(`^/topics/(\d+)/workflows/\d+/stagings$`), "/topics/$1/workflows"},
	{http.MethodPatch, regexp.MustCompile(`^/topics/(\d+)/workflows/\d+/stagings$`), "/topics/$1/workflows"},
	{http.MethodDelete, regexp.MustCompile(`^/topics/(\d+)/workflows/\d+/stagings$`), "/topics/$1/workflows"},
	{http.MethodPost, regexp.MustCompile(`^/calendar/time_tracks/categories$`), "/calendar/time_tracks/categories"},
	{http.MethodPatch, regexp.MustCompile(`^/calendar/time_tracks/categories/(\d+)$`), "/calendar/time_tracks/categories/$1"},
	{http.MethodDelete, regexp.MustCompile(`^/calendar/time_tracks/categories/\d+$`), "/calendar/time_tracks/categories"},
}
