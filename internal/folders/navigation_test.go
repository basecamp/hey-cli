package folders

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"
)

func TestList(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/my/navigation.json" {
			t.Errorf("request = %s %s, want GET /my/navigation.json", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		// HEY serves navigation URLs absolute, on the origin it answered from.
		origin := "http://" + r.Host
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, strings.ReplaceAll(`{"items":[{"title":"Etiquetas","icon":{"name":"folders"},"menu_items":[{"title":"All Labels","app_url":"ORIGIN/folders"},{"title":"Receipts","app_url":"ORIGIN/folders/12"},{"title":"Travel","app_url":"ORIGIN/folders/34?from=navigation"},{"title":"Elsewhere","app_url":"https://app.hey.com.evil.example/folders/78"}]},{"title":"Collections","menu_items":[{"title":"Planning","app_url":"ORIGIN/collections/56"}]}]}`, "ORIGIN", origin))
	}))
	t.Cleanup(server.Close)

	client := hey.NewClient(&hey.Config{BaseURL: server.URL}, &hey.StaticTokenProvider{Token: "test-token"}, hey.WithMaxRetries(0))
	folders, err := List(context.Background(), client)
	if err != nil {
		t.Fatalf("list folders: %v", err)
	}
	if len(folders) != 2 {
		t.Fatalf("folders = %+v, want two", folders)
	}
	if folders[0].ID != 12 || folders[0].Name != "Receipts" || folders[0].AppURL != server.URL+"/folders/12" {
		t.Errorf("first folder = %+v", folders[0])
	}
	if folders[1].ID != 34 || folders[1].Name != "Travel" {
		t.Errorf("second folder = %+v", folders[1])
	}
}

func TestFromNavigationHandlesEmptyAndMalformedItems(t *testing.T) {
	client := hey.NewClient(&hey.Config{BaseURL: "https://app.hey.com"}, nil, hey.WithAuthStrategy(hey.NoCredentials{}))
	if folders := FromNavigation(client, nil); folders != nil {
		t.Errorf("nil navigation returned %+v", folders)
	}

	navigation := &generated.NavigationResponse{Items: []generated.NavigationItem{{
		Title: navigationTitle,
		MenuItems: []generated.NavigationItem{
			{Title: "All Labels", AppUrl: "https://app.hey.com/folders"},
			{Title: "Missing ID", AppUrl: "https://app.hey.com/folders/not-an-id"},
			{Title: "Relative", AppUrl: "/folders/12"},
			{Title: "A page of a label", AppUrl: "https://app.hey.com/folders/12/edit"},
		},
	}}}
	if folders := FromNavigation(client, navigation); len(folders) != 0 {
		t.Errorf("malformed navigation returned %+v", folders)
	}
}

func TestListReportsNavigationFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "navigation unavailable", http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)

	client := hey.NewClient(&hey.Config{BaseURL: server.URL}, &hey.StaticTokenProvider{Token: "test-token"}, hey.WithMaxRetries(0))
	if _, err := List(context.Background(), client); err == nil {
		t.Fatal("expected navigation failure")
	}
}
