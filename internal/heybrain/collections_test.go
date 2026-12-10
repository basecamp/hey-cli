package heybrain

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/basecamp/hey-cli/internal/apierr"
)

func TestViewCollectionReadsOnePageAtATime(t *testing.T) {
	var srv = newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.TrimSuffix(r.URL.Path, ".json") != "/collections/55" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Total-Count", "3")
		switch r.URL.Query().Get("page") {
		case "":
			w.Header().Set("Link", fmt.Sprintf(`<http://%s/collections/55.json?page=2>; rel="next"`, r.Host))
			_, _ = w.Write([]byte(`{"id":55,"name":"Kitchen remodel","postings":[` +
				`{"id":1001,"account_id":1,"box_id":11,"kind":"topic","name":"Cabinet quote","app_url":"https://app.hey.com/topics/5001","active_at":"2026-12-03T10:00:00Z","created_at":"2026-12-01T10:00:00Z","visible_entry_count":2},` +
				`{"id":1002,"account_id":2,"box_id":12,"kind":"topic","name":"Tile samples","app_url":"https://app.hey.com/topics/5002","active_at":"2026-12-02T10:00:00Z","created_at":"2026-12-01T10:00:00Z","visible_entry_count":1}]}`))
		case "2":
			_, _ = w.Write([]byte(`{"id":55,"name":"Kitchen remodel","postings":[` +
				`{"id":1003,"account_id":1,"box_id":11,"kind":"topic","name":"Permit approved","app_url":"https://app.hey.com/topics/5003","active_at":"2026-12-01T10:00:00Z","created_at":"2026-12-01T10:00:00Z","visible_entry_count":1}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(true)

	first, err := eng.ViewCollection(t.Context(), 55, "")
	if err != nil {
		t.Fatalf("ViewCollection: %v", err)
	}
	if first.ID != 55 || first.Name != "Kitchen remodel" || first.TotalCount != 3 || first.NextPage != "2" {
		t.Fatalf("first page = %+v", first)
	}
	if got := subjectsAndTopics(first.Items); got != "Cabinet quote/5001/1 Tile samples/5002/2" {
		t.Fatalf("first page items = %s", got)
	}

	second, err := eng.ViewCollection(t.Context(), 55, first.NextPage)
	if err != nil {
		t.Fatalf("ViewCollection page 2: %v", err)
	}
	if second.NextPage != "" || subjectsAndTopics(second.Items) != "Permit approved/5003/1" {
		t.Fatalf("second page = %+v", second)
	}

	_, err = eng.ViewCollection(t.Context(), 0, "")
	var usage *apierr.Error
	if !errors.As(err, &usage) || usage.Code != apierr.CodeUsage {
		t.Fatalf("collection 0 error = %v, want a usage error", err)
	}
}

func subjectsAndTopics(items []PostingDTO) string {
	parts := make([]string, len(items))
	for i, p := range items {
		parts[i] = fmt.Sprintf("%s/%d/%d", p.Subject, p.TopicID, p.AccountID)
	}
	return strings.Join(parts, " ")
}

func TestCreateCollectionReturnsTheNewCollection(t *testing.T) {
	var posted string
	var srv = newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/collections":
			_ = r.ParseForm()
			posted = r.PostForm.Get("collection[name]")
			w.Header().Set("Location", "/collections")
			w.WriteHeader(http.StatusFound)
		case r.Method == http.MethodGet && r.URL.Path == "/collections.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":12,"name":"Kitchen remodel"},{"id":90,"name":"Kitchen remodel"},{"id":34,"name":"Project Apollo"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(true)

	created, err := eng.CreateCollection(t.Context(), "  Kitchen remodel ")
	if err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	if posted != "Kitchen remodel" || created != (CollectionDTO{ID: 90, Name: "Kitchen remodel"}) {
		t.Fatalf("posted %q, created %+v", posted, created)
	}

	_, err = eng.CreateCollection(t.Context(), " ")
	var usage *apierr.Error
	if !errors.As(err, &usage) || usage.Code != apierr.CodeUsage {
		t.Fatalf("blank name error = %v", err)
	}
}

func TestUpdateAndDeleteCollection(t *testing.T) {
	var requests []string
	var srv = newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		requests = append(requests, r.Method+" "+r.URL.Path+" "+string(raw))
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/collections/55.json":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/collections/55":
			w.Header().Set("Location", "/collections")
			w.WriteHeader(http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(true)

	if err := eng.UpdateCollection(t.Context(), 55, " Kitchen renovation ", ""); err != nil {
		t.Fatalf("UpdateCollection name: %v", err)
	}
	if err := eng.UpdateCollection(t.Context(), 55, "", "Contractor decisions"); err != nil {
		t.Fatalf("UpdateCollection summary: %v", err)
	}
	if err := eng.DeleteCollection(t.Context(), 55); err != nil {
		t.Fatalf("DeleteCollection: %v", err)
	}
	want := []string{
		`PATCH /collections/55.json {"collection":{"name":"Kitchen renovation"}}`,
		`PATCH /collections/55.json {"collection":{"summary":"Contractor decisions"}}`,
		`DELETE /collections/55 `,
	}
	if strings.Join(requests, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests =\n%s", strings.Join(requests, "\n"))
	}

	for name, err := range map[string]error{
		"blank update": eng.UpdateCollection(t.Context(), 55, " ", " "),
		"update id 0":  eng.UpdateCollection(t.Context(), 0, "Kitchen", ""),
		"delete id 0":  eng.DeleteCollection(t.Context(), 0),
	} {
		var usage *apierr.Error
		if !errors.As(err, &usage) || usage.Code != apierr.CodeUsage {
			t.Errorf("%s error = %v, want a usage error", name, err)
		}
	}
	if len(requests) != 3 {
		t.Errorf("usage errors sent requests: %v", requests[3:])
	}
}

func TestThreadCollectionsReadsTheTopicFromHEY(t *testing.T) {
	var srv = newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || strings.TrimSuffix(r.URL.Path, ".json") != "/topics/5001" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":5001,"name":"Cabinet quote","collections":[{"id":55,"name":"Kitchen remodel"},{"id":34,"name":"Project Apollo"}]}`))
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(true)

	got, err := eng.ThreadCollections(t.Context(), 5001)
	if err != nil {
		t.Fatalf("ThreadCollections: %v", err)
	}
	want := []CollectionDTO{{ID: 55, Name: "Kitchen remodel"}, {ID: 34, Name: "Project Apollo"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("collections = %v, want %v", got, want)
	}

	_, err = eng.ThreadCollections(t.Context(), 0)
	var usage *apierr.Error
	if !errors.As(err, &usage) || usage.Code != apierr.CodeUsage {
		t.Fatalf("topic 0 error = %v, want a usage error", err)
	}
}

func TestCreateCollectionFailsWhenTheReadBackFails(t *testing.T) {
	var srv = newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/collections":
			w.Header().Set("Location", "/collections")
			w.WriteHeader(http.StatusFound)
		case r.Method == http.MethodGet && r.URL.Path == "/collections.json":
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(true)
	if err := eng.store.SetMeta(t.Context(), "cached_collections", `[{"id":12,"name":"Kitchen remodel"}]`); err != nil {
		t.Fatal(err)
	}

	created, err := eng.CreateCollection(t.Context(), "Kitchen remodel")
	if err == nil {
		t.Fatalf("CreateCollection = %+v, want the read-back error instead of the cached collection", created)
	}
}

func TestCollectionWritesWaitForAVerifiedIdentity(t *testing.T) {
	var requests int
	var srv = newHEYServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.NotFound(w, r)
	}))
	defer srv.Close()

	eng := openTestEngine(t, srv.URL, nil)
	defer func() { _ = eng.Close() }()
	_ = eng.LoginWithToken("tok")
	eng.identityVerified.Store(false)
	before := requests

	_, createErr := eng.CreateCollection(t.Context(), "Kitchen remodel")
	_, threadErr := eng.ThreadCollections(t.Context(), 5001)
	for name, err := range map[string]error{
		"create":  createErr,
		"update":  eng.UpdateCollection(t.Context(), 55, "Kitchen renovation", ""),
		"delete":  eng.DeleteCollection(t.Context(), 55),
		"threads": threadErr,
	} {
		var authErr *apierr.Error
		if !errors.As(err, &authErr) || authErr.Code != apierr.CodeAuth {
			t.Errorf("%s error = %v, want an auth error", name, err)
		}
	}
	if requests != before {
		t.Errorf("unverified writes sent %d requests", requests-before)
	}
}
