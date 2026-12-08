package heybrain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/htmlutil"
	"github.com/basecamp/hey-cli/internal/store"
)

var worldPostURLTokenRe = regexp.MustCompile(`/world/posts/([0-9a-fA-F]+)`)

// WorldPostDTO is the JSON representation of a HEY World post over RPC.
type WorldPostDTO struct {
	Token       string `json:"token"`
	WorldPostID int64  `json:"world_post_id"`
	PostingID   int64  `json:"posting_id"`
	AccountID   int64  `json:"account_id"`
	ListEmail   string `json:"list_email"`
	Subject     string `json:"subject"`
	Summary     string `json:"summary"`
	BodyHTML    string `json:"body_html"`
	BodyText    string `json:"body_text"`
	PublicURL   string `json:"public_url"`
	AppURL      string `json:"app_url"`
	Delivered   bool   `json:"delivered"`
	Deliverable bool   `json:"deliverable"`
	PinnedAt    string `json:"pinned_at,omitempty"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	Hydrated    bool   `json:"hydrated"`
	SenderName  string `json:"sender_name,omitempty"`
	SenderEmail string `json:"sender_email,omitempty"`
	AvatarPath  string `json:"avatar_path,omitempty"`
	AvatarColor string `json:"avatar_color,omitempty"`
}

// WorldPostListDTO is returned by world.list RPC.
type WorldPostListDTO struct {
	Items []WorldPostDTO `json:"items"`
}

type worldPostShowEnvelope struct {
	Post struct {
		ID               int64   `json:"id"`
		Token            string  `json:"token"`
		Subject          string  `json:"subject"`
		Summary          string  `json:"summary"`
		Content          string  `json:"content"`
		ListEmailAddress string  `json:"list_email_address"`
		Delivered        bool    `json:"delivered"`
		Deliverable      bool    `json:"deliverable"`
		PinnedAt         *string `json:"pinned_at"`
		CreatedAt        string  `json:"created_at"`
		UpdatedAt        string  `json:"updated_at"`
		URL              string  `json:"url"`
	} `json:"post"`
}

// WorldPostTokenFromURL extracts the hex token from a HEY World post URL.
func WorldPostTokenFromURL(raw string) string {
	m := worldPostURLTokenRe.FindStringSubmatch(strings.TrimSpace(raw))
	if len(m) < 2 {
		return ""
	}
	return strings.ToLower(m[1])
}

// FetchWorldPost fetches a single HEY World post JSON payload from HEY and returns a store record.
func FetchWorldPost(ctx context.Context, client *hey.Client, token string, postingID, accountID int64, appURL string) (store.WorldPostRecord, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return store.WorldPostRecord{}, apierr.ErrUsage("missing world post token")
	}
	if client == nil {
		return store.WorldPostRecord{}, errors.New("SDK client is not initialized")
	}
	resp, err := client.Get(ctx, "/world/posts/"+url.PathEscape(token))
	if err != nil {
		return store.WorldPostRecord{}, apierr.FromSDK(err)
	}
	var env worldPostShowEnvelope
	if err := json.Unmarshal(resp.Data, &env); err != nil {
		return store.WorldPostRecord{}, fmt.Errorf("parse world post %s: %w", token, err)
	}
	p := env.Post
	if p.Token == "" {
		p.Token = token
	}
	if appURL == "" {
		appURL = "/world/posts/" + p.Token
	}
	pinnedAt := ""
	if p.PinnedAt != nil {
		pinnedAt = strings.TrimSpace(*p.PinnedAt)
	}
	bodyText := strings.TrimSpace(htmlutil.ToText(p.Content))
	return store.WorldPostRecord{
		Token:       strings.ToLower(strings.TrimSpace(p.Token)),
		WorldPostID: p.ID,
		PostingID:   postingID,
		AccountID:   accountID,
		ListEmail:   strings.TrimSpace(p.ListEmailAddress),
		Subject:     strings.TrimSpace(p.Subject),
		Summary:     strings.TrimSpace(p.Summary),
		BodyHTML:    p.Content,
		BodyText:    bodyText,
		PublicURL:   strings.TrimSpace(p.URL),
		AppURL:      strings.TrimSpace(appURL),
		Delivered:   p.Delivered,
		Deliverable: p.Deliverable,
		PinnedAt:    pinnedAt,
		CreatedAt:   strings.TrimSpace(p.CreatedAt),
		UpdatedAt:   strings.TrimSpace(p.UpdatedAt),
		Hydrated:    true,
	}, nil
}

// HydrateWorldPostsBatch hydrates one concurrent batch of unhydrated HEY World posts.
func (s *Syncer) HydrateWorldPostsBatch(ctx context.Context, accounts []int64, skipTopics map[int64]bool) (didWork bool, hydrated int, err error) {
	var scopeAcc int64
	if len(accounts) == 1 && accounts[0] > 0 {
		scopeAcc = accounts[0]
	}
	candidates, qErr := s.Store.NextUnhydratedWorldPosts(ctx, scopeAcc, SyncHydrateBatchSize+len(skipTopics))
	if qErr != nil || len(candidates) == 0 {
		return false, 0, qErr
	}

	type worldJob struct {
		cand   store.UnhydratedWorldPostCandidate
		token  string
		client *hey.Client
	}
	jobs := make([]worldJob, 0, SyncHydrateBatchSize)
	for _, c := range candidates {
		if ctx.Err() != nil {
			return false, 0, ctx.Err()
		}
		if len(jobs) >= SyncHydrateBatchSize {
			break
		}
		skipKey := -c.PostingID
		if skipTopics[skipKey] {
			continue
		}
		token := WorldPostTokenFromURL(c.AppURL)
		if token == "" {
			skipTopics[skipKey] = true
			continue
		}
		accID := c.AccountID
		if accID <= 0 {
			accID = scopeAcc
		}
		client, cErr := s.ClientForAccount(ctx, accID)
		if cErr != nil {
			return false, 0, cErr
		}
		jobs = append(jobs, worldJob{cand: c, token: token, client: client})
	}
	if len(jobs) == 0 {
		return false, 0, nil
	}

	type worldOutcome struct {
		rec store.WorldPostRecord
		err error
	}
	outcomes := make([]worldOutcome, len(jobs))
	if len(jobs) == 1 {
		j := jobs[0]
		outcomes[0].rec, outcomes[0].err = FetchWorldPost(ctx, j.client, j.token, j.cand.PostingID, j.cand.AccountID, j.cand.AppURL)
	} else {
		var wg sync.WaitGroup
		for i, job := range jobs {
			wg.Add(1)
			go func(idx int, j worldJob) {
				defer wg.Done()
				rec, ferr := FetchWorldPost(ctx, j.client, j.token, j.cand.PostingID, j.cand.AccountID, j.cand.AppURL)
				outcomes[idx] = worldOutcome{rec: rec, err: ferr}
			}(i, job)
		}
		wg.Wait()
	}

	for i, res := range outcomes {
		skipKey := -jobs[i].cand.PostingID
		if res.err != nil {
			if ctx.Err() == nil && !errors.Is(res.err, context.Canceled) {
				skipTopics[skipKey] = true
			}
			continue
		}
		if saveErr := s.Store.SaveWorldPost(ctx, res.rec); saveErr != nil {
			skipTopics[skipKey] = true
			continue
		}
		hydrated++
	}
	if hydrated > 0 {
		s.notifyCommitted(ChangeEvent{Kind: "hydrate"})
	}
	if ctx.Err() != nil {
		return true, hydrated, ctx.Err()
	}
	return true, hydrated, nil
}

func worldPostRecordToDTO(r store.WorldPostRecord, p *store.PostingRecord) WorldPostDTO {
	dto := WorldPostDTO{
		Token:       r.Token,
		WorldPostID: r.WorldPostID,
		PostingID:   r.PostingID,
		AccountID:   r.AccountID,
		ListEmail:   r.ListEmail,
		Subject:     r.Subject,
		Summary:     r.Summary,
		BodyHTML:    r.BodyHTML,
		BodyText:    r.BodyText,
		PublicURL:   r.PublicURL,
		AppURL:      r.AppURL,
		Delivered:   r.Delivered,
		Deliverable: r.Deliverable,
		PinnedAt:    r.PinnedAt,
		CreatedAt:   r.CreatedAt,
		UpdatedAt:   r.UpdatedAt,
		Hydrated:    r.Hydrated,
	}
	if p != nil {
		if dto.PostingID <= 0 {
			dto.PostingID = p.ID
		}
		if dto.AccountID <= 0 {
			dto.AccountID = p.AccountID
		}
		if dto.Subject == "" {
			dto.Subject = p.Subject
		}
		if dto.Summary == "" {
			dto.Summary = p.Summary
		}
		if dto.AppURL == "" {
			dto.AppURL = p.AppURL
		}
		if dto.CreatedAt == "" {
			dto.CreatedAt = p.ActiveAt
		}
		dto.SenderName = p.SenderName
		dto.SenderEmail = p.SenderEmail
		dto.AvatarPath = p.SenderAvatarPath
		dto.AvatarColor = p.SenderAvatarColor
		if dto.ListEmail == "" {
			dto.ListEmail = p.SenderEmail
		}
	}
	return dto
}

// GetWorldPost returns a HEY World post by token or posting ID, hydrating on-demand if needed.
func (e *Engine) GetWorldPost(ctx context.Context, token string, postingID int64) (WorldPostDTO, error) {
	if !e.identityVerified.Load() {
		return WorldPostDTO{}, apierr.ErrAuth("verifying account identity")
	}
	token = strings.ToLower(strings.TrimSpace(token))

	var posting *store.PostingRecord
	if postingID > 0 {
		if p, ok, err := e.store.PostingByID(ctx, postingID); err == nil && ok {
			posting = &p
			if token == "" {
				token = WorldPostTokenFromURL(p.AppURL)
			}
		}
	}
	if token == "" && postingID > 0 {
		if rec, ok, err := e.store.WorldPostByPostingID(ctx, postingID); err == nil && ok {
			token = rec.Token
		}
	}
	if token == "" {
		return WorldPostDTO{}, apierr.ErrUsage("world post token or posting_id is required")
	}

	rec, found, err := e.store.WorldPostByToken(ctx, token)
	if err != nil {
		return WorldPostDTO{}, err
	}
	if found && rec.Hydrated && (rec.BodyHTML != "" || rec.BodyText != "") {
		if posting == nil && rec.PostingID > 0 {
			if p, ok, pErr := e.store.PostingByID(ctx, rec.PostingID); pErr == nil && ok {
				posting = &p
			}
		}
		return worldPostRecordToDTO(rec, posting), nil
	}

	accID := int64(0)
	appURL := rec.AppURL
	if posting != nil {
		accID = posting.AccountID
		if appURL == "" {
			appURL = posting.AppURL
		}
		if postingID <= 0 {
			postingID = posting.ID
		}
	} else if rec.AccountID > 0 {
		accID = rec.AccountID
	}
	if accID <= 0 {
		accID = e.readAccount(ctx)
	}
	client, cErr := e.syncer.ClientForAccount(ctx, accID)
	if cErr != nil {
		return WorldPostDTO{}, cErr
	}
	fetched, fErr := FetchWorldPost(ctx, client, token, postingID, accID, appURL)
	if fErr != nil {
		if found {
			return worldPostRecordToDTO(rec, posting), nil
		}
		return WorldPostDTO{}, fErr
	}
	if saveErr := e.store.SaveWorldPost(ctx, fetched); saveErr != nil {
		return WorldPostDTO{}, saveErr
	}
	e.syncer.notifyCommitted(ChangeEvent{Kind: "hydrate"})
	if posting == nil && fetched.PostingID > 0 {
		if p, ok, pErr := e.store.PostingByID(ctx, fetched.PostingID); pErr == nil && ok {
			posting = &p
		}
	}
	return worldPostRecordToDTO(fetched, posting), nil
}

// ListWorldPosts returns all locally known HEY World posts (merging hydrated world_posts
// with any not-yet-hydrated world/post postings) newest-first.
func (e *Engine) ListWorldPosts(ctx context.Context, listEmail string, limit int) (WorldPostListDTO, error) {
	if !e.identityVerified.Load() {
		return WorldPostListDTO{}, apierr.ErrAuth("verifying account identity")
	}
	if limit <= 0 {
		limit = 1000
	}
	accID := e.readAccount(ctx)
	cached, err := e.store.ListWorldPosts(ctx, accID, listEmail, limit)
	if err != nil {
		return WorldPostListDTO{}, err
	}
	byToken := make(map[string]store.WorldPostRecord, len(cached))
	for _, rec := range cached {
		byToken[rec.Token] = rec
	}

	// Merge world/post postings from postings table so unhydrated posts appear immediately too.
	postings, err := e.queryPostings(ctx, `
		SELECT `+postingSelectCols+`
		FROM postings
		WHERE kind = 'world/post' AND `+matchAccount+`
		ORDER BY active_at DESC, id DESC
		LIMIT ?
	`, append(e.accountArgs(ctx), limit)...)
	if err != nil {
		return WorldPostListDTO{}, err
	}

	filterEmail := strings.ToLower(strings.TrimSpace(listEmail))
	seenTokens := make(map[string]bool, len(postings))
	items := make([]WorldPostDTO, 0, len(postings))
	for _, p := range postings {
		tok := WorldPostTokenFromURL(p.AppURL)
		if tok != "" {
			seenTokens[tok] = true
		}
		rec, hasCached := byToken[tok]
		if !hasCached {
			rec = store.WorldPostRecord{
				Token:     tok,
				PostingID: p.ID,
				AccountID: p.AccountID,
				ListEmail: p.SenderEmail,
				Subject:   p.Subject,
				Summary:   p.Summary,
				AppURL:    p.AppURL,
				CreatedAt: p.ActiveAt,
				Hydrated:  p.Hydrated,
			}
		}
		if filterEmail != "" && strings.ToLower(strings.TrimSpace(rec.ListEmail)) != filterEmail && strings.ToLower(strings.TrimSpace(p.SenderEmail)) != filterEmail {
			continue
		}
		sp := store.PostingRecord{
			ID:                p.ID,
			AccountID:         p.AccountID,
			Subject:           p.Subject,
			Summary:           p.Summary,
			SenderName:        p.SenderName,
			SenderEmail:       p.SenderEmail,
			SenderAvatarPath:  p.SenderAvatarPath,
			SenderAvatarColor: p.SenderAvatarColor,
			AppURL:            p.AppURL,
			ActiveAt:          p.ActiveAt,
			Hydrated:          p.Hydrated,
		}
		items = append(items, worldPostRecordToDTO(rec, &sp))
	}

	// Also include any hydrated world_posts not matched in postings.
	for _, rec := range cached {
		if seenTokens[rec.Token] {
			continue
		}
		items = append(items, worldPostRecordToDTO(rec, nil))
	}
	return WorldPostListDTO{Items: items}, nil
}
