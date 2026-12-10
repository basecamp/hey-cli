package heybrain

import (
	"context"

	"github.com/basecamp/hey-sdk/go/pkg/generated"

	"github.com/basecamp/hey-cli/internal/apierr"
)

const catchAllNavigationIcon = "catchall"

// CatchAllEnabled says whether any account you own has Catch-all turned on. HEY's menu lists the
// Catch-all box only then, under the "catchall" icon, and that is what this reads.
func (e *Engine) CatchAllEnabled(ctx context.Context) (bool, error) {
	client, err := e.APIClient()
	if err != nil {
		return false, err
	}
	navigation, err := client.Identity().GetNavigation(ctx)
	if err != nil {
		return false, apierr.FromSDK(err)
	}
	return navigationHasIcon(navigation.Items, catchAllNavigationIcon), nil
}

// ListCatchAll reads one page of the Catch-all from HEY: threads sent to addresses on your own
// domain that nobody has. HEY doesn't count the Catch-all, so the page has no total.
func (e *Engine) ListCatchAll(ctx context.Context, page string) (ThreadPageDTO, error) {
	client, err := e.APIClient()
	if err != nil {
		return ThreadPageDTO{}, err
	}
	listed, err := client.Topics().GetNettingsPage(ctx, page)
	if err != nil {
		return ThreadPageDTO{}, apierr.FromSDK(err)
	}
	items := make([]PostingDTO, len(listed.Nettings))
	for i, netting := range listed.Nettings {
		items[i] = nettingToPostingDTO(netting)
	}
	return ThreadPageDTO{NextPage: listed.NextPage, Items: items}, nil
}

// RestoreThread moves a thread HEY set apart back to where it belongs: out of the Catch-all and
// into the Imbox, or out of the Trash.
func (e *Engine) RestoreThread(ctx context.Context, topicID int64) error {
	if topicID <= 0 {
		return apierr.ErrUsage("topic_id is required")
	}
	client, err := e.APIClient()
	if err != nil {
		return err
	}
	if err = client.Topics().Restore(ctx, topicID); err != nil {
		return apierr.FromSDK(err)
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", TopicID: topicID, Reason: "restore"}, true)
	return nil
}

func navigationHasIcon(items []generated.NavigationItem, icon string) bool {
	for _, item := range items {
		if item.Icon.Name == icon || navigationHasIcon(item.MenuItems, icon) {
			return true
		}
	}
	return false
}

func nettingToPostingDTO(netting generated.Netting) PostingDTO {
	return PostingDTO{
		ID:                netting.Topic.Id,
		AccountID:         netting.AccountId,
		TopicID:           netting.Topic.Id,
		Kind:              "topic",
		Subject:           netting.Topic.Name,
		Summary:           netting.Entry.Summary,
		SenderName:        netting.Sender.Name,
		SenderEmail:       netting.Sender.EmailAddress,
		SenderContactID:   netting.Sender.Id,
		SenderAvatarColor: netting.Sender.AvatarBackgroundColor,
		SenderInitials:    netting.Sender.Initials,
		Seen:              true,
		ActiveAt:          formatRFC3339OrEmpty(netting.Topic.ActiveAt),
		CreatedAt:         formatRFC3339OrEmpty(netting.Entry.CreatedAt),
		Recipient:         netting.Recipient,
	}
}
