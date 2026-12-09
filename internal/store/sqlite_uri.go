package store

import (
	"net/url"
	"path/filepath"
	"strings"
)

// SQLiteURI encodes a local filename without turning a Windows drive letter or
// a relative filename into a URI authority. Query parameters remain separate
// from literal filename characters such as %, # and &.
func SQLiteURI(path, query string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	absolute = filepath.ToSlash(absolute)
	if !strings.HasPrefix(absolute, "/") {
		absolute = "/" + absolute
	}
	u := url.URL{Scheme: "file", Path: absolute, RawQuery: query}
	return u.String(), nil
}
