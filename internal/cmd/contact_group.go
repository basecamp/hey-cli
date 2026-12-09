package cmd

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-sdk/go/pkg/generated"
	hey "github.com/basecamp/hey-sdk/go/pkg/hey"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/terminal"
)

// contactGroupWithContacts is a contact group and the pages of its contacts read.
type contactGroupWithContacts struct {
	ContactGroup generated.ContactGroup `json:"contact_group"`
	Contacts     []generated.Contact    `json:"contacts"`
}

// contactGroupChange is what a change set: a name or contacts left out stay as they
// are, and an empty contacts list emptied the group.
type contactGroupChange struct {
	ID       int64     `json:"id"`
	Name     string    `json:"name,omitempty"`
	Contacts *[]string `json:"contacts,omitempty"`
}

func newContactGroupCommand() *cobra.Command {
	groupCommand := &cobra.Command{
		Use:   "group",
		Short: "Manage contact groups",
		Annotations: map[string]string{
			"agent_notes": "Contact groups belong to one linked account: the one --account selects, or the only linked account. A group addresses mail to all of its contacts at once. Group IDs come from hey contact group list; contacts are given by email address.",
		},
	}
	groupCommand.AddCommand(newContactGroupListCommand())
	groupCommand.AddCommand(newContactGroupShowCommand())
	groupCommand.AddCommand(newContactGroupCreateCommand())
	groupCommand.AddCommand(newContactGroupUpdateCommand())
	groupCommand.AddCommand(newContactGroupDeleteCommand())
	return groupCommand
}

func newContactGroupListCommand() *cobra.Command {
	var list pagedList
	command := &cobra.Command{
		Use:   "list",
		Short: "List contact groups",
		Args:  cobra.NoArgs,
		Annotations: map[string]string{
			"agent_notes": "By name, with each group's contacts_count. --page continues from the next_page cursor of an earlier listing.",
		},
		Example: "  hey contact group list\n  hey contact group list --all --json",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			read, err := contactGroupsReader(cmd.Context(), sdk, cfg.AccountID)
			if err != nil {
				return err
			}
			collected, err := readPagedList(cmd.Context(), list, read)
			if err != nil {
				return err
			}
			return writePagedList(cmd, collected, fmt.Sprintf("%d contact groups", len(collected.Items)),
				func(out io.Writer, groups []generated.ContactGroup) {
					if len(groups) == 0 {
						fmt.Fprintln(out, "No contact groups")
						return
					}
					table := newTable(out)
					table.addRow([]string{"ID", "Name", "Contacts"})
					for _, group := range groups {
						table.addRow([]string{strconv.FormatInt(group.Id, 10), group.Name, strconv.Itoa(int(group.ContactsCount))})
					}
					table.print()
				},
				output.WithBreadcrumbs(output.Breadcrumb{Action: "show", Command: "hey contact group show <id>", Description: "List a group's contacts"}))
		},
	}
	list.addFlags(command)
	return command
}

func contactGroupsReader(ctx context.Context, client *hey.Client, selection string) (pageReader[generated.ContactGroup], error) {
	user, err := selectedAccountUser(ctx, client, selection)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, cursor string) (pageResult[generated.ContactGroup], error) {
		page, err := client.Contacts().ListGroups(ctx, user.AccountId, cursor)
		if err != nil {
			return pageResult[generated.ContactGroup]{}, apierr.FromSDK(err)
		}
		return pageResult[generated.ContactGroup]{Items: page.ContactGroups, Cursor: page.NextPage}, nil
	}, nil
}

func newContactGroupShowCommand() *cobra.Command {
	var list pagedList
	command := &cobra.Command{
		Use:   "show <id>",
		Short: "Show a contact group and its contacts",
		Args:  usageExactOneArg(),
		Annotations: map[string]string{
			"agent_notes": "Answers contact_group and contacts, in the order they were added. --page and --all page the contacts; --page continues from the next_page cursor of an earlier read.",
		},
		Example: "  hey contact group show 123\n  hey contact group show 123 --all --json",
		RunE: func(cmd *cobra.Command, args []string) error {
			groupID, err := parsePositiveID(args[0], "contact group")
			if err != nil {
				return err
			}
			if err = requireAuth(); err != nil {
				return err
			}
			group, read, err := contactGroupAndContactsReader(cmd.Context(), sdk, cfg.AccountID, groupID)
			if err != nil {
				return err
			}
			collected, err := readPagedList(cmd.Context(), list, read)
			if err != nil {
				return err
			}
			shown := contactGroupWithContacts{ContactGroup: *group, Contacts: nonNil(collected.Items)}
			return writePaged(cmd, collected, shown, fmt.Sprintf("%s: %d contacts", terminal.SanitizeLine(group.Name), group.ContactsCount),
				func(out io.Writer) {
					fmt.Fprintf(out, "%s (%d contacts)\n", terminal.SanitizeLine(group.Name), group.ContactsCount)
					if len(shown.Contacts) == 0 {
						return
					}
					fmt.Fprintln(out)
					table := newTable(out)
					table.addRow([]string{"ID", "Name", "Email"})
					for _, contact := range shown.Contacts {
						table.addRow([]string{strconv.FormatInt(contact.Id, 10), contact.Name, contact.EmailAddress})
					}
					table.print()
				})
		},
	}
	list.addFlags(command)
	return command
}

// contactGroupAndContactsReader reads a contact group, and answers it with the reader
// of its contacts.
func contactGroupAndContactsReader(ctx context.Context, client *hey.Client, selection string, groupID int64) (*generated.ContactGroup, pageReader[generated.Contact], error) {
	user, err := selectedAccountUser(ctx, client, selection)
	if err != nil {
		return nil, nil, err
	}
	group, err := client.Contacts().GetGroup(ctx, user.AccountId, groupID)
	if err != nil {
		return nil, nil, apierr.FromSDK(err)
	}
	read := func(ctx context.Context, cursor string) (pageResult[generated.Contact], error) {
		page, err := client.Contacts().ListGroupContacts(ctx, user.AccountId, groupID, cursor)
		if err != nil {
			return pageResult[generated.Contact]{}, apierr.FromSDK(err)
		}
		return pageResult[generated.Contact]{Items: page.Contacts, Cursor: page.NextPage}, nil
	}
	return group, read, nil
}

func newContactGroupCreateCommand() *cobra.Command {
	var contacts []string
	command := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a contact group",
		Args:  usageExactOneArg(),
		Annotations: map[string]string{
			"agent_notes": "Repeat --contact for each email address, at most 1,000. Answers the group HEY created, with its id.",
		},
		Example: `  hey contact group create "Book club" --contact jason@example.com --contact david@example.com`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			group, err := createContactGroup(cmd.Context(), sdk, cfg.AccountID, args[0], contacts)
			if err != nil {
				return err
			}
			return writeMutationLine(cmd,
				fmt.Sprintf("Contact group %q created (%d).", terminal.SanitizeLine(group.Name), group.Id),
				"Contact group created",
				group,
				output.WithBreadcrumbs(output.Breadcrumb{Action: "show", Command: fmt.Sprintf("hey contact group show %d", group.Id), Description: "List its contacts"}))
		},
	}
	command.Flags().StringSliceVar(&contacts, "contact", nil, "Email address of a contact to add (repeatable)")
	return command
}

func createContactGroup(ctx context.Context, client *hey.Client, selection, name string, contacts []string) (*generated.ContactGroup, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, apierr.ErrUsage("contact group name cannot be empty")
	}
	user, err := selectedAccountUser(ctx, client, selection)
	if err != nil {
		return nil, err
	}
	params := generated.ContactGroupParams{Name: name}
	if contacts = cleanContactAliases(contacts); len(contacts) > 0 {
		params.Contacts = &contacts
	}
	group, err := client.Contacts().CreateGroup(ctx, user.AccountId, params)
	if err != nil {
		return nil, apierr.FromSDK(err)
	}
	return group, nil
}

func newContactGroupUpdateCommand() *cobra.Command {
	var name string
	var contacts []string
	command := &cobra.Command{
		Use:   "update <id>",
		Short: "Rename a contact group or replace its contacts",
		Args:  usageExactOneArg(),
		Annotations: map[string]string{
			"agent_notes": "At least one of --name or --contact. Repeating --contact replaces every contact in the group with the addresses given; --contact= empties the group. To add one contact, read the group with hey contact group show --all and give all of them.",
		},
		Example: `  hey contact group update 123 --name "Close family"
  hey contact group update 123 --contact jason@example.com --contact david@example.com
  hey contact group update 123 --contact=`,
		RunE: func(cmd *cobra.Command, args []string) error {
			groupID, err := parsePositiveID(args[0], "contact group")
			if err != nil {
				return err
			}
			var newName *string
			if cmd.Flags().Changed("name") {
				newName = &name
			}
			var newContacts *[]string
			if cmd.Flags().Changed("contact") {
				newContacts = &contacts
			}
			if err = requireAuth(); err != nil {
				return err
			}
			change, err := updateContactGroup(cmd.Context(), sdk, cfg.AccountID, groupID, newName, newContacts)
			if err != nil {
				return err
			}
			return writeMutation(cmd, "Contact group updated", change)
		},
	}
	command.Flags().StringVar(&name, "name", "", "New name")
	command.Flags().StringSliceVar(&contacts, "contact", nil, "Email address of a contact to keep in the group (repeatable; replaces them all)")
	return command
}

// updateContactGroup renames a group when name is not nil, and replaces its contacts
// when contacts is not nil, emptying it for an empty list.
func updateContactGroup(ctx context.Context, client *hey.Client, selection string, groupID int64, name *string, contacts *[]string) (contactGroupChange, error) {
	change := contactGroupChange{ID: groupID}
	if name != nil {
		if change.Name = strings.TrimSpace(*name); change.Name == "" {
			return contactGroupChange{}, apierr.ErrUsage("contact group name cannot be empty")
		}
	}
	if contacts != nil {
		cleaned := cleanContactAliases(*contacts)
		change.Contacts = &cleaned
	}
	if name == nil && contacts == nil {
		return contactGroupChange{}, apierr.ErrUsage("provide a name, contacts, or both")
	}
	user, err := selectedAccountUser(ctx, client, selection)
	if err != nil {
		return contactGroupChange{}, err
	}
	params := generated.ContactGroupParams{Name: change.Name, Contacts: change.Contacts}
	if err := client.Contacts().UpdateGroup(ctx, user.AccountId, groupID, params); err != nil {
		return contactGroupChange{}, apierr.FromSDK(err)
	}
	return change, nil
}

func newContactGroupDeleteCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "delete <id>",
		Short: "Delete a group of contacts",
		Args:  usageExactOneArg(),
		Annotations: map[string]string{
			"agent_notes": "Deletes the group for good. Its contacts stay.",
		},
		Example: "  hey contact group delete 123",
		RunE: func(cmd *cobra.Command, args []string) error {
			groupID, err := parsePositiveID(args[0], "contact group")
			if err != nil {
				return err
			}
			if err := requireAuth(); err != nil {
				return err
			}
			if err := deleteContactGroup(cmd.Context(), sdk, cfg.AccountID, groupID); err != nil {
				return err
			}
			return writeMutation(cmd, "Contact group deleted", map[string]int64{"id": groupID})
		},
	}
}

func deleteContactGroup(ctx context.Context, client *hey.Client, selection string, groupID int64) error {
	user, err := selectedAccountUser(ctx, client, selection)
	if err != nil {
		return err
	}
	return apierr.FromSDK(client.Contacts().DeleteGroup(ctx, user.AccountId, groupID))
}
