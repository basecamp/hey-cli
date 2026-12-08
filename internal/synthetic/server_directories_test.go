package synthetic

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestProtocolServerBundleAndContactThreads(t *testing.T) {
	ds, err := Generate(Config{Count: 200, Seed: DefaultSeed})
	if err != nil {
		t.Fatal(err)
	}
	var bundleID, contactID, threadPostingID int64
	for _, posting := range ds.Postings {
		if posting.Kind == "bundle" {
			bundleID, contactID = posting.ID, posting.SenderContactID
		} else {
			threadPostingID = posting.ID
		}
	}
	if bundleID == 0 || threadPostingID == 0 {
		t.Fatal("fixture needs a bundle and a thread")
	}
	all, unseen := make(map[int64]bool), make(map[int64]bool)
	for _, posting := range ds.Postings {
		if posting.Kind != "bundle" && posting.TopicID > 0 && posting.SenderContactID == contactID {
			all[posting.ID] = true
			if !posting.Seen {
				unseen[posting.ID] = true
			}
		}
	}
	if len(unseen) == 0 {
		t.Fatal("fixture needs unseen threads from the bundled contact")
	}
	srv := NewProtocolServer(ds)
	defer srv.Close()
	client := &http.Client{Timeout: 3 * time.Second}
	for _, tc := range []struct {
		name, path string
		want       map[int64]bool
	}{
		{"bundle", fmt.Sprintf("/postings/%d/bundles/unseen.json", bundleID), unseen},
		{"contact", fmt.Sprintf("/contacts/%d.json", contactID), all},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL()+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = response.Body.Close() }()
			if response.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", response.StatusCode)
			}
			var result struct {
				ID      int64 `json:"id"`
				Contact struct {
					ID int64 `json:"id"`
				} `json:"contact"`
				Postings []struct {
					ID   int64 `json:"id"`
					Seen bool  `json:"seen"`
				} `json:"postings"`
			}
			if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
				t.Fatal(err)
			}
			if tc.name == "bundle" && result.Contact.ID != contactID || tc.name == "contact" && result.ID != contactID {
				t.Fatal("wrong contact identity")
			}
			if len(result.Postings) != len(tc.want) {
				t.Fatalf("got %d threads, want %d", len(result.Postings), len(tc.want))
			}
			seen := make(map[int64]bool)
			for _, posting := range result.Postings {
				if !tc.want[posting.ID] || seen[posting.ID] || tc.name == "bundle" && posting.Seen {
					t.Fatalf("unexpected or duplicated posting %d", posting.ID)
				}
				seen[posting.ID] = true
			}
		})
	}
	for _, id := range []int64{threadPostingID, 99999999} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("%s/postings/%d/bundles/unseen.json", srv.URL(), id), nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusNotFound {
			t.Fatalf("non-bundle %d: status = %d, want 404", id, response.StatusCode)
		}
	}
}
