package cmd

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/htmlutil"
)

type accountNameChange struct {
	AccountID int64  `json:"account_id"`
	ContactID int64  `json:"contact_id"`
	Name      string `json:"name"`
}

type accountNameTagChange struct {
	AccountID int64  `json:"account_id"`
	ContactID int64  `json:"contact_id"`
	Enabled   bool   `json:"enabled"`
	Content   string `json:"content,omitempty"`
}

func newAccountNameCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "name <name>",
		Short: "Change your name in the selected linked account",
		Args:  usageExactOneArg(),
		Annotations: map[string]string{
			"agent_notes": "Changes the name people see on mail from the account --account selects, or the only linked account. With All Accounts selected and several linked accounts it is a usage error. HEY refuses a name change it blocks, and then changes nothing.",
		},
		Example: `  hey account name "Ada Lovelace"
  hey account name "Ada" --account 12345`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			change, err := setAccountName(cmd.Context(), rootSDK, cfg.AccountID, args[0])
			if err != nil {
				return err
			}
			return writeMutation(cmd, "Name changed to "+change.Name, change)
		},
	}
}

func setAccountName(ctx context.Context, client *hey.Client, selection, name string) (accountNameChange, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return accountNameChange{}, apierr.ErrUsage("name cannot be empty")
	}
	user, err := selectedAccountUser(ctx, client, selection)
	if err != nil {
		return accountNameChange{}, err
	}
	params := generated.ContactUserParams{ContactAttributes: &generated.ContactUserNameParams{Name: name}}
	if err := client.Contacts().UpdateUser(ctx, user.Contact.Id, params); err != nil {
		return accountNameChange{}, apierr.FromSDK(err)
	}
	return accountNameChange{AccountID: user.AccountId, ContactID: user.Contact.Id, Name: name}, nil
}

func newAccountNameTagCommand() *cobra.Command {
	var off bool
	command := &cobra.Command{
		Use:   "name-tag <text | --off>",
		Short: "Set or turn off your name tag in the selected linked account",
		Annotations: map[string]string{
			"agent_notes": "The name tag is the line HEY adds under your name on mail you send from the account --account selects, or the only linked account. The text is Markdown. --off hides the name tag and keeps its text.",
		},
		Example: `  hey account name-tag "Founder, Example Co."
  hey account name-tag --off`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var content string
			switch {
			case off && len(args) == 0:
			case !off && len(args) == 1:
				content = args[0]
			default:
				return apierr.ErrUsage("give the name tag text, or --off")
			}
			if err := requireAuth(); err != nil {
				return err
			}
			change, err := setAccountNameTag(cmd.Context(), rootSDK, cfg.AccountID, content, false)
			if err != nil {
				return err
			}
			summary := "Name tag turned off"
			if change.Enabled {
				summary = "Name tag set"
			}
			return writeMutation(cmd, summary, change)
		},
	}
	command.Flags().BoolVar(&off, "off", false, "Hide the name tag")
	return command
}

// setAccountNameTag shows text, as Markdown or as HTML when textIsHTML, as the name tag,
// or hides the name tag when text is empty.
func setAccountNameTag(ctx context.Context, client *hey.Client, selection, text string, textIsHTML bool) (accountNameTagChange, error) {
	user, err := selectedAccountUser(ctx, client, selection)
	if err != nil {
		return accountNameTagChange{}, err
	}
	change := accountNameTagChange{AccountID: user.AccountId, ContactID: user.Contact.Id}
	if text = strings.TrimSpace(text); text != "" && !blankHTML(text, textIsHTML) {
		change.Enabled = true
		change.Content = text
		if !textIsHTML {
			change.Content = htmlutil.FromMarkdown(text)
		}
	}
	params := generated.ContactUserParams{NameTagAttributes: &generated.NameTagParams{Enabled: &change.Enabled}}
	if change.Enabled {
		params.NameTagAttributes.Content = &change.Content
	}
	if err := client.Contacts().UpdateUser(ctx, user.Contact.Id, params); err != nil {
		return accountNameTagChange{}, apierr.FromSDK(err)
	}
	return change, nil
}

type accountProfile struct {
	AccountID    int64          `json:"account_id"`
	ContactID    int64          `json:"contact_id"`
	Name         string         `json:"name"`
	EmailAddress string         `json:"email_address"`
	AvatarURL    string         `json:"avatar_url,omitempty"`
	NameTag      accountNameTag `json:"name_tag"`
}

type accountNameTag struct {
	Enabled bool `json:"enabled"`
	// Text is the name tag as plain text; Content is its HTML.
	Text    string `json:"text"`
	Content string `json:"content,omitempty"`
	Limit   int32  `json:"limit,omitempty"`
}

func newAccountProfileCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "profile",
		Short: "Show your name, avatar and name tag in the selected linked account",
		Args:  cobra.NoArgs,
		Annotations: map[string]string{
			"agent_notes": "Shows how the account --account selects, or the only linked account, presents you: your name, email address, avatar and name tag. Change them with hey account name, hey account name-tag and hey account avatar.",
		},
		Example: "  hey account profile --account 12345",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			profile, err := readAccountProfile(cmd.Context(), rootSDK, cfg.AccountID)
			if err != nil {
				return err
			}
			return writeOK(profile)
		},
	}
}

func readAccountProfile(ctx context.Context, client *hey.Client, selection string) (accountProfile, error) {
	user, err := selectedAccountUser(ctx, client, selection)
	if err != nil {
		return accountProfile{}, err
	}
	answer, err := client.Contacts().GetUser(ctx, user.Contact.Id)
	if err != nil {
		return accountProfile{}, apierr.FromSDK(err)
	}
	if answer == nil {
		return accountProfile{}, apierr.ErrAPI(0, "HEY returned no profile")
	}
	return accountProfile{
		AccountID:    user.AccountId,
		ContactID:    answer.Contact.Id,
		Name:         answer.Contact.Name,
		EmailAddress: answer.Contact.EmailAddress,
		AvatarURL:    answer.Contact.AvatarUrl,
		NameTag: accountNameTag{
			Enabled: answer.NameTag.Enabled,
			Text:    strings.TrimSpace(htmlutil.ToText(answer.NameTag.Content)),
			Content: answer.NameTag.Content,
			Limit:   answer.NameTag.Limit,
		},
	}, nil
}

type accountAvatarChange struct {
	AccountID int64  `json:"account_id"`
	ContactID int64  `json:"contact_id"`
	AvatarURL string `json:"avatar_url,omitempty"`
}

func newAccountAvatarCommand() *cobra.Command {
	var remove bool
	command := &cobra.Command{
		Use:   "avatar <image | --remove>",
		Short: "Upload or remove your photo in the selected linked account",
		Annotations: map[string]string{
			"agent_notes": "Sets the photo people see on mail from the account --account selects, or the only linked account. Takes a PNG or JPEG, checked before anything is sent, as hey contact photo set does; square images without transparency work best. --remove goes back to the default avatar.",
		},
		Example: `  hey account avatar ~/Pictures/me.jpg
  hey account avatar --remove`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var path string
			switch {
			case remove && len(args) == 0:
			case !remove && len(args) == 1 && strings.TrimSpace(args[0]) != "":
				path = args[0]
			default:
				return apierr.ErrUsage("give an image, or --remove")
			}
			if err := requireAuth(); err != nil {
				return err
			}
			change, err := setAccountAvatar(cmd.Context(), rootSDK, cfg.AccountID, path, remove)
			if err != nil {
				return err
			}
			summary := "Photo uploaded"
			if remove {
				summary = "Photo removed"
			}
			return writeMutation(cmd, summary, change)
		},
	}
	command.Flags().BoolVar(&remove, "remove", false, "Go back to the default avatar")
	return command
}

// setAccountAvatar removes your photo, or uploads the image at path as it.
func setAccountAvatar(ctx context.Context, client *hey.Client, selection, path string, remove bool) (accountAvatarChange, error) {
	user, err := selectedAccountUser(ctx, client, selection)
	if err != nil {
		return accountAvatarChange{}, err
	}
	change := accountAvatarChange{AccountID: user.AccountId, ContactID: user.Contact.Id}
	if remove {
		if err = client.Contacts().DeleteAvatar(ctx, user.Contact.Id); err != nil {
			return accountAvatarChange{}, apierr.FromSDK(err)
		}
		return change, nil
	}
	photo, err := openContactPhoto(path)
	if err != nil {
		return accountAvatarChange{}, err
	}
	defer closePreparedAttachments([]preparedAttachment{photo})
	upload, err := client.Attachments().Upload(ctx, photo.filename, photo.contentType, photo.file)
	if err != nil {
		return accountAvatarChange{}, apierr.FromSDK(err)
	}
	if upload == nil || upload.SignedId == "" {
		return accountAvatarChange{}, fmt.Errorf("HEY returned an empty upload reference for %q", path)
	}
	contact, err := client.Contacts().UpdateAvatar(ctx, user.Contact.Id, upload.SignedId)
	if err != nil {
		return accountAvatarChange{}, apierr.FromSDK(err)
	}
	if contact != nil {
		change.AvatarURL = contact.AvatarUrl
	}
	return change, nil
}

// blankHTML is HTML with nothing to read in it, like an emptied editor's <div><br></div>.
func blankHTML(text string, isHTML bool) bool {
	return isHTML && strings.TrimSpace(htmlutil.ToText(text)) == ""
}
