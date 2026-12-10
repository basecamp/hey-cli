package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/store"
)

// rpcDirect is a hey rpc method that goes to HEY directly, as the CLI command it is named
// after does, rather than through the mail store and its outbox: it needs HEY reachable,
// and answers what the command answers in its JSON data.
type rpcDirect func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error)

// rpcCall is what a direct method works with: the engine's client, the linked account
// hey rpc was started with (--account or the configured default), and the mail store.
type rpcCall struct {
	client  *hey.Client
	account string
	store   *store.Store
}

// rpcListPage is one page of a list and the cursor the next call passes as page.
type rpcListPage[T any] struct {
	Items    []T    `json:"items"`
	NextPage string `json:"next_page,omitempty"`
}

// rpcAccount is the account_id a method on one linked account takes in place of
// --account.
type rpcAccount struct {
	AccountID int64 `json:"account_id"`
}

type rpcPage struct {
	Page string `json:"page"`
}

func (s *rpcServer) callDirect(ctx context.Context, direct rpcDirect, params json.RawMessage) (any, error) {
	client, err := s.eng.APIClient()
	if err != nil {
		return nil, err
	}
	return direct(ctx, rpcCall{client: client, account: s.account, store: s.eng.Store()}, params)
}

// selection is the account a method acts on: account_id when it is given, and the one
// hey rpc was started with otherwise.
func (c rpcCall) selection(account rpcAccount) string {
	if account.AccountID != 0 {
		return strconv.FormatInt(account.AccountID, 10)
	}
	return c.account
}

var rpcDirectMethods = map[string]rpcDirect{
	"account.list": func(ctx context.Context, call rpcCall, _ json.RawMessage) (any, error) {
		identity, err := readIdentity(ctx, call.client)
		if err != nil {
			return nil, err
		}
		return linkedAccountList(identity, call.account), nil
	},

	"account.senders": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p rpcAccount
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		identity, err := readIdentity(ctx, call.client)
		if err != nil {
			return nil, err
		}
		client, err := clientForAccountSelection(ctx, call.client, call.selection(p))
		if err != nil {
			return nil, err
		}
		accountID, _ := client.AccountID()
		return accountSenderItems(identity, accountID), nil
	},

	"account.settings": func(ctx context.Context, call rpcCall, _ json.RawMessage) (any, error) {
		return readAccountSettings(ctx, call.client)
	},

	"account.time_zone": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			TimeZone string `json:"time_zone"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return setTimeZone(ctx, call.client, p.TimeZone)
	},

	"account.time_format": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			TimeFormat string `json:"time_format"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		format, err := setTimeFormat(ctx, call.client, p.TimeFormat)
		if err != nil {
			return nil, err
		}
		return map[string]string{"time_format": format}, nil
	},

	"account.week_start": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			WeekStart string `json:"week_start"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		day, err := setWeekStart(ctx, call.client, p.WeekStart)
		if err != nil {
			return nil, err
		}
		rememberWeekStart(ctx, call.store, day)
		return map[string]string{"week_start": weekdayWord(day)}, nil
	},

	"account.undo_send": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			On *bool `json:"on"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if p.On == nil {
			return nil, apierr.ErrUsage("on is required")
		}
		if err := setUndoSend(ctx, call.client, *p.On); err != nil {
			return nil, err
		}
		return map[string]bool{"undo_send": *p.On}, nil
	},

	"account.senders.default": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			Sender   string `json:"sender"`
			LastUsed bool   `json:"last_used"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if p.LastUsed == (p.Sender != "") {
			return nil, apierr.ErrUsage("give a sender address or ID, or last_used")
		}
		sender, err := setDefaultSender(ctx, call.client, p.Sender)
		if err != nil {
			return nil, err
		}
		return map[string]*defaultSender{"default_sender": sender}, nil
	},

	"account.name": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			rpcAccount
			Name string `json:"name"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return setAccountName(ctx, call.client, call.selection(p.rpcAccount), p.Name)
	},

	"account.profile": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p rpcAccount
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return readAccountProfile(ctx, call.client, call.selection(p))
	},

	"account.avatar": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			rpcAccount
			Path   string `json:"path"`
			Remove bool   `json:"remove"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if p.Remove == (p.Path != "") {
			return nil, apierr.ErrUsage("give an image path, or remove")
		}
		return setAccountAvatar(ctx, call.client, call.selection(p.rpcAccount), p.Path, p.Remove)
	},

	"account.name_tag": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			rpcAccount
			Text       string `json:"text"`
			TextIsHTML bool   `json:"text_is_html"`
			Off        bool   `json:"off"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if p.Off == (p.Text != "") {
			return nil, apierr.ErrUsage("give the name tag text, or off")
		}
		return setAccountNameTag(ctx, call.client, call.selection(p.rpcAccount), p.Text, p.TextIsHTML)
	},

	"account.autoresponder": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			rpcAccount
			On            *bool  `json:"on"`
			Message       string `json:"message"`
			MessageIsHTML bool   `json:"message_is_html"`
			Audience      string `json:"audience"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if p.On == nil {
			if p.Message != "" || p.MessageIsHTML || p.Audience != "" {
				return nil, apierr.ErrUsage("message and audience go with on")
			}
			return readAutoresponder(ctx, call.client, call.selection(p.rpcAccount))
		}
		return setAutoresponder(ctx, call.client, call.selection(p.rpcAccount), *p.On, p.Message, p.MessageIsHTML, p.Audience)
	},

	"account.autoresponders": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		return rpcList(ctx, params, autorespondersReader(call.client))
	},

	"contact.groups": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p rpcAccount
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		read, err := contactGroupsReader(ctx, call.client, call.selection(p))
		if err != nil {
			return nil, err
		}
		return rpcList(ctx, params, read)
	},

	"contact.group.show": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			rpcAccount
			rpcPage
			ID int64 `json:"id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if err := rpcPositiveID(p.ID, "contact group"); err != nil {
			return nil, err
		}
		group, read, err := contactGroupAndContactsReader(ctx, call.client, call.selection(p.rpcAccount), p.ID)
		if err != nil {
			return nil, err
		}
		page, err := read(ctx, p.Page)
		if err != nil {
			return nil, err
		}
		return struct {
			contactGroupWithContacts
			NextPage string `json:"next_page,omitempty"`
		}{contactGroupWithContacts{ContactGroup: *group, Contacts: nonNil(page.Items)}, page.Cursor}, nil
	},

	"contact.group.create": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			rpcAccount
			Name     string   `json:"name"`
			Contacts []string `json:"contacts"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return createContactGroup(ctx, call.client, call.selection(p.rpcAccount), p.Name, p.Contacts)
	},

	"contact.group.update": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			rpcAccount
			ID       int64     `json:"id"`
			Name     *string   `json:"name"`
			Contacts *[]string `json:"contacts"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if err := rpcPositiveID(p.ID, "contact group"); err != nil {
			return nil, err
		}
		return updateContactGroup(ctx, call.client, call.selection(p.rpcAccount), p.ID, p.Name, p.Contacts)
	},

	"contact.group.delete": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			rpcAccount
			ID int64 `json:"id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if err := rpcPositiveID(p.ID, "contact group"); err != nil {
			return nil, err
		}
		if err := deleteContactGroup(ctx, call.client, call.selection(p.rpcAccount), p.ID); err != nil {
			return nil, err
		}
		return map[string]int64{"id": p.ID}, nil
	},

	"notifications.list": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		return rpcList(ctx, params, notificationsReader(call.client))
	},

	"notifications.on": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			NotifiableSGID string `json:"notifiable_sgid"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return switchNotifications(ctx, call.client, p.NotifiableSGID, true)
	},

	"notifications.off": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			NotifiableSGID string `json:"notifiable_sgid"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return switchNotifications(ctx, call.client, p.NotifiableSGID, false)
	},

	"notifications.imbox": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			On *bool `json:"on"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if p.On == nil {
			return nil, apierr.ErrUsage("on is required")
		}
		return setImboxNotifications(ctx, call.client, *p.On)
	},

	"recycling.list": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p rpcAccount
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		read, err := recyclablesReader(ctx, call.client, call.selection(p))
		if err != nil {
			return nil, err
		}
		return rpcList(ctx, params, read)
	},

	"recycling.set": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			rpcAccount
			Recyclable string `json:"recyclable"`
			Period     string `json:"period"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return setRecycling(ctx, call.client, call.selection(p.rpcAccount), p.Recyclable, p.Period)
	},

	"recycling.stop": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			rpcAccount
			Recyclable string `json:"recyclable"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return stopRecycling(ctx, call.client, call.selection(p.rpcAccount), p.Recyclable)
	},

	"redelivery.list": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		return rpcList(ctx, params, redeliveriesReader(call.client))
	},

	"redelivery.stop": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			ID int64 `json:"id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if err := rpcPositiveID(p.ID, "redelivery"); err != nil {
			return nil, err
		}
		if err := stopRedelivery(ctx, call.client, p.ID); err != nil {
			return nil, err
		}
		return map[string]int64{"id": p.ID}, nil
	},

	"share.list": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p rpcAccount
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		read, err := publicationsReader(ctx, call.client, call.selection(p))
		if err != nil {
			return nil, err
		}
		return rpcList(ctx, params, read)
	},

	"unshare": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			ThreadID int64 `json:"thread_id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if err := rpcPositiveID(p.ThreadID, "thread"); err != nil {
			return nil, err
		}
		if err := call.client.Publications().Delete(ctx, p.ThreadID); err != nil {
			return nil, apierr.FromSDK(err)
		}
		return map[string]int64{"thread_id": p.ThreadID}, nil
	},

	"snippet.list": func(ctx context.Context, call rpcCall, _ json.RawMessage) (any, error) {
		return listSnippets(ctx, call.client)
	},

	"snippet.create": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			Name        string  `json:"name"`
			Content     *string `json:"content"`
			ContentHTML *string `json:"content_html"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		var content string
		switch {
		case p.Content != nil && p.ContentHTML != nil:
			return nil, apierr.ErrUsage("give content or content_html, not both")
		case p.Content != nil:
			content = snippetContent(*p.Content, "")
		case p.ContentHTML != nil:
			content = snippetContent("", *p.ContentHTML)
		}
		if err := createSnippet(ctx, call.client, p.Name, content); err != nil {
			return nil, err
		}
		return listSnippets(ctx, call.client)
	},

	"snippet.update": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			ID          int64   `json:"id"`
			Name        *string `json:"name"`
			Content     *string `json:"content"`
			ContentHTML *string `json:"content_html"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if err := rpcPositiveID(p.ID, "snippet"); err != nil {
			return nil, err
		}
		var content *string
		switch {
		case p.Content != nil && p.ContentHTML != nil:
			return nil, apierr.ErrUsage("give content or content_html, not both")
		case p.Content != nil:
			fromMarkdown := snippetContent(*p.Content, "")
			content = &fromMarkdown
		case p.ContentHTML != nil:
			unwrapped := snippetContent("", *p.ContentHTML)
			content = &unwrapped
		}
		if err := updateSnippet(ctx, call.client, p.ID, p.Name, content); err != nil {
			return nil, err
		}
		return listSnippets(ctx, call.client)
	},

	"snippet.delete": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			ID int64 `json:"id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if err := rpcPositiveID(p.ID, "snippet"); err != nil {
			return nil, err
		}
		if err := call.client.Snippets().Delete(ctx, p.ID); err != nil {
			return nil, apierr.FromSDK(err)
		}
		return listSnippets(ctx, call.client)
	},

	"clip.list": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p rpcAccount
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		client, err := clientForAccountSelection(ctx, call.client, call.selection(p))
		if err != nil {
			return nil, err
		}
		return rpcList(ctx, params, clipsReader(client))
	},

	"clip.create": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			rpcAccount
			EntryID int64  `json:"entry_id"`
			Content string `json:"content"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if err := rpcPositiveID(p.EntryID, "entry"); err != nil {
			return nil, err
		}
		if strings.TrimSpace(p.Content) == "" {
			return nil, apierr.ErrUsage("content is required")
		}
		if len(p.Content) > maxClipContentBytes {
			return nil, apierr.ErrUsage(fmt.Sprintf("content exceeds the %d KiB clip limit", maxClipContentBytes>>10))
		}
		if err := call.client.Clips().Create(ctx, p.EntryID, p.Content); err != nil {
			return nil, apierr.FromSDK(err)
		}
		client, err := clientForAccountSelection(ctx, call.client, call.selection(p.rpcAccount))
		if err != nil {
			return nil, err
		}
		return rpcList(ctx, nil, clipsReader(client))
	},

	"clip.delete": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			ID int64 `json:"id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if err := rpcPositiveID(p.ID, "clip"); err != nil {
			return nil, err
		}
		if err := call.client.Clips().Delete(ctx, p.ID); err != nil {
			return nil, apierr.FromSDK(err)
		}
		return map[string]int64{"id": p.ID}, nil
	},

	"screener.history": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		return rpcList(ctx, params, screenedClearancesReader(call.client))
	},

	"screener.approve": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			ClearanceIDs []int64 `json:"clearance_ids"`
			BoxID        int64   `json:"box_id"`
			Seen         bool    `json:"seen"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if len(p.ClearanceIDs) > 1 && (p.BoxID != 0 || p.Seen) {
			return nil, apierr.ErrUsage("box_id and seen approve one sender at a time")
		}
		return rpcScreen(ctx, call, p.ClearanceIDs, hey.ClearanceApproved, hey.ScreenOptions{DesignationBoxID: p.BoxID, MarkTopicsAsSeen: p.Seen})
	},

	"screener.deny": func(ctx context.Context, call rpcCall, params json.RawMessage) (any, error) {
		var p struct {
			ClearanceIDs []int64 `json:"clearance_ids"`
			Spam         bool    `json:"spam"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return rpcScreen(ctx, call, p.ClearanceIDs, hey.ClearanceDenied, hey.ScreenOptions{Spam: p.Spam})
	},
}

// listSnippets answers every snippet, as HEY lists them in one page. The writes answer it
// too, because HEY answers them with a redirect that doesn't say which snippet changed.
func listSnippets(ctx context.Context, client *hey.Client) (any, error) {
	snippets, err := client.Snippets().List(ctx)
	if err != nil {
		return nil, apierr.FromSDK(err)
	}
	return rpcListPage[generated.Snippet]{Items: nonNil(snippets)}, nil
}

// clipsReader reads the clips, newest first, a page at a time.
func clipsReader(client *hey.Client) pageReader[generated.Clip] {
	return func(ctx context.Context, cursor string) (pageResult[generated.Clip], error) {
		page, err := client.Clips().ListPage(ctx, cursor)
		if err != nil {
			return pageResult[generated.Clip]{}, apierr.FromSDK(err)
		}
		return pageResult[generated.Clip]{Items: page.Clips, Cursor: page.NextPage}, nil
	}
}

// rpcList answers the page params names, and the cursor for the one after it.
func rpcList[T any](ctx context.Context, params json.RawMessage, read pageReader[T]) (any, error) {
	var p rpcPage
	if err := decodeRPCParams(params, &p); err != nil {
		return nil, err
	}
	page, err := read(ctx, p.Page)
	if err != nil {
		return nil, err
	}
	return rpcListPage[T]{Items: nonNil(page.Items), NextPage: page.Cursor}, nil
}

// rpcScreen decides on senders waiting or already screened, as hey screener approve and
// deny do, and drops them from the store's queue.
func rpcScreen(ctx context.Context, call rpcCall, ids []int64, status generated.ClearanceStatus, opts hey.ScreenOptions) (any, error) {
	if len(ids) == 0 {
		return nil, apierr.ErrUsage("clearance_ids is required")
	}
	for _, id := range ids {
		if err := rpcPositiveID(id, "clearance"); err != nil {
			return nil, err
		}
	}
	clearances, err := screenClearances(ctx, call.client, ids, status, opts)
	if err != nil {
		return nil, err
	}
	_ = call.store.DeleteClearances(ctx, ids)
	results := make([]screenedResult, 0, len(clearances))
	for _, clearance := range clearances {
		results = append(results, screenedResultFor(clearance))
	}
	return map[string][]screenedResult{"items": results}, nil
}

func rpcPositiveID(id int64, kind string) error {
	if id <= 0 {
		return apierr.ErrUsage(fmt.Sprintf("invalid %s ID: %d", kind, id))
	}
	return nil
}

func readIdentity(ctx context.Context, client *hey.Client) (*generated.Identity, error) {
	identity, err := client.Identity().GetIdentity(ctx)
	if err != nil {
		return nil, apierr.FromSDK(err)
	}
	if identity == nil {
		return nil, apierr.ErrAPI(0, "HEY returned no identity data")
	}
	return identity, nil
}
