package heybrain

import (
	"context"

	"github.com/basecamp/hey-sdk/go/pkg/generated"

	"github.com/basecamp/hey-cli/internal/apierr"
)

// ListSpam reads one page of Spam from HEY. Spam isn't synced into the store, so there is no
// offline copy to fall back on.
func (e *Engine) ListSpam(ctx context.Context, page string) (ThreadPageDTO, error) {
	client, err := e.APIClient()
	if err != nil {
		return ThreadPageDTO{}, err
	}
	listed, err := client.Topics().GetSpamPage(ctx, page)
	if err != nil {
		return ThreadPageDTO{}, apierr.FromSDK(err)
	}
	items := make([]PostingDTO, len(listed.Topics))
	for i, topic := range listed.Topics {
		items[i] = topicToPostingDTO(topic)
	}
	return ThreadPageDTO{TotalCount: listed.TotalCount, NextPage: listed.NextPage, Items: items}, nil
}

// MarkNotSpam takes a thread out of Spam and back to where it belongs.
func (e *Engine) MarkNotSpam(ctx context.Context, topicID int64) error {
	if topicID <= 0 {
		return apierr.ErrUsage("topic_id is required")
	}
	client, err := e.APIClient()
	if err != nil {
		return err
	}
	if err := client.Topics().MarkHam(ctx, topicID); err != nil {
		return apierr.FromSDK(err)
	}
	e.scheduleNotify(ChangeEvent{Kind: "mutation", TopicID: topicID, Reason: "not_spam"}, true)
	return nil
}

// EmptySpam permanently deletes everything in Spam.
func (e *Engine) EmptySpam(ctx context.Context) error {
	client, err := e.APIClient()
	if err != nil {
		return err
	}
	if err := client.Topics().EmptySpam(ctx); err != nil {
		return apierr.FromSDK(err)
	}
	return nil
}

func topicToPostingDTO(topic generated.Topic) PostingDTO {
	sender := topic.Creator
	return PostingDTO{
		ID:                topic.Id,
		AccountID:         topic.AccountId,
		TopicID:           topic.Id,
		Kind:              "topic",
		Subject:           topic.Name,
		Summary:           topic.LatestEntry.Summary,
		SenderName:        sender.Name,
		SenderEmail:       sender.EmailAddress,
		SenderContactID:   sender.Id,
		SenderAvatarColor: sender.AvatarBackgroundColor,
		SenderInitials:    sender.Initials,
		Seen:              true,
		ActiveAt:          formatRFC3339OrEmpty(topic.ActiveAt),
		CreatedAt:         formatRFC3339OrEmpty(topic.CreatedAt),
		EntryCount:        len(topic.Entries),
		AppURL:            topic.AppUrl,
	}
}
