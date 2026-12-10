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
	e.rememberSpamTopics(items)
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

// EmptySpam permanently deletes everything in Spam, and the copies of spam threads opened
// here: they no longer exist on HEY, so their cached messages go too, and a load still in
// flight can't write them back.
func (e *Engine) EmptySpam(ctx context.Context) error {
	client, err := e.APIClient()
	if err != nil {
		return err
	}
	if err = client.Topics().EmptySpam(ctx); err != nil {
		return apierr.FromSDK(err)
	}
	unboxed, err := e.store.UnboxedTopicIDs(ctx)
	if err != nil {
		return err
	}
	e.bumpTopicGens(append(e.listedSpamTopicIDs(), unboxed...))
	return e.store.ForgetTopics(ctx, unboxed)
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
		AppURL:            topic.AppUrl,
	}
}

func (e *Engine) rememberSpamTopics(items []PostingDTO) {
	e.hydrateMu.Lock()
	defer e.hydrateMu.Unlock()
	for _, item := range items {
		e.spamTopicIDs[item.TopicID] = struct{}{}
	}
}

func (e *Engine) listedSpamTopicIDs() []int64 {
	e.hydrateMu.Lock()
	defer e.hydrateMu.Unlock()
	ids := make([]int64, 0, len(e.spamTopicIDs))
	for id := range e.spamTopicIDs {
		ids = append(ids, id)
	}
	return ids
}
