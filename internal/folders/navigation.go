package folders

import (
	"context"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"
)

// Label identifies a user-visible HEY label discovered through navigation.
type Label struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	AppURL string `json:"app_url,omitempty"`
}

// List returns the labels carried by HEY's typed navigation payload.
func List(ctx context.Context, client *hey.Client) ([]Label, error) {
	navigation, err := client.Identity().GetNavigation(ctx)
	if err != nil {
		return nil, err
	}
	return FromNavigation(client, navigation), nil
}

// FromNavigation returns each concrete label entry from HEY's Labels navigation group:
// an entry whose app_url the client resolves to a label (GetFolder) on its own origin.
func FromNavigation(client *hey.Client, navigation *generated.NavigationResponse) []Label {
	if navigation == nil {
		return nil
	}

	var result []Label
	for _, item := range navigation.Items {
		if item.Icon.Name != navigationIcon && item.Title != navigationTitle {
			continue
		}
		for _, entry := range item.MenuItems {
			if id, ok := folderIDOf(client, entry.AppUrl); ok {
				result = append(result, Label{ID: id, Name: entry.Title, AppURL: entry.AppUrl})
			}
		}
	}
	return result
}

// folderIDOf is the label a navigation entry's app_url addresses, when it addresses one.
func folderIDOf(client *hey.Client, appURL string) (int64, bool) {
	resolved, err := client.ResolveURL(appURL)
	if err != nil || resolved.Outcome != hey.ResolvedResource || resolved.Resource.Kind != hey.ResourceKindFolder {
		return 0, false
	}
	return resolved.Resource.ID("folderId")
}

const (
	navigationIcon  = "folders"
	navigationTitle = "Labels"
)
