package skills

import (
	"strings"
	"testing"
)

func TestHeySkillReusesAuthenticationForUnattendedAgents(t *testing.T) {
	data, err := FS.ReadFile("hey/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)

	for _, want := range []string{
		"hey auth status --json",
		"when an explicit authentication check is needed",
		"HEY_NONINTERACTIVE=1",
		"Never run `hey auth login` unattended",
		"report the task as blocked",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("embedded HEY skill does not contain %q", want)
		}
	}

	for _, forbidden := range []string{
		"run `hey auth login` first",
		"before the first data command",
	} {
		if strings.Contains(content, forbidden) {
			t.Errorf("embedded HEY skill still requires an authentication preflight with %q", forbidden)
		}
	}
}

func TestHeySkillRetriesMacOSKeychainAccessWithoutBroadEscalation(t *testing.T) {
	data, err := FS.ReadFile("hey/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)

	for _, want := range []string{
		"On macOS under Codex",
		"retry `hey auth status --json` once with elevated sandbox permission",
		"one read-only command",
		"normal approval flow",
		"rerun only the exact `hey` command the user requested",
		"separate one-command approval",
		"`data.authenticated` is `true`",
		"`data.authenticated` is `false`, report the task as blocked and tell the user to run `hey auth login`",
		"If the status command fails instead, with a keyring error",
		"`hey auth login` will not fix it",
		"relay the error's `hint`",
		"Never run the macOS `security` command",
		"print or copy credentials",
		"move credentials into a file",
		"never disable the sandbox globally",
		"never set `HEY_NO_KEYRING=1`",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("embedded HEY skill does not contain %q", want)
		}
	}
}

// Setting a note replaces it, so the skill's recipe for adding to one must not write
// back Markdown that has lost part of the note, nor write after a failed read.
func TestHeySkillAddsToAContactNoteWithoutLosingIt(t *testing.T) {
	data, err := FS.ReadFile("hey/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)

	for _, want := range []string{
		"note_markdown_lossless",
		"--jq 'if .data.note_markdown_lossless then .data.note_markdown else error(",
		"note=$(hey contact note show 12345 --jq '.data.note_html') &&",
		`hey contact note set 12345 --note-html "$note`,
		"a failed read must not go on to write",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("embedded HEY skill does not contain %q", want)
		}
	}
}

// Writing a journal entry replaces it, so the skill's recipe for adding to one must not
// write back Markdown that has lost part of the entry, nor write after a failed read.
func TestHeySkillAddsToAJournalEntryWithoutLosingIt(t *testing.T) {
	data, err := FS.ReadFile("hey/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)

	for _, want := range []string{
		"content_markdown_lossless",
		"--jq 'if .data.content_markdown_lossless then .data.content_markdown else error(",
		"entry=$(hey journal read 2026-03-15 --jq '.data.content // error(",
		`hey journal write 2026-03-15 --content-html "$entry`,
	} {
		if !strings.Contains(content, want) {
			t.Errorf("embedded HEY skill does not contain %q", want)
		}
	}
}

// The skill is loaded whole on every activation, so it holds only the rules that span
// commands and sends agents to the binary's own help for the rest.
func TestHeySkillStaysDiscoveryFirstAndFocused(t *testing.T) {
	data, err := FS.ReadFile("hey/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	// 17 KiB from 16 when the skill learned the HEY app's endpoint: without it agents on
	// an app profile went to a browser sign-in they could not finish.
	const maxSkillBytes = 17 * 1024
	if len(data) > maxSkillBytes {
		t.Errorf("SKILL.md is %d bytes, over %d: it is a routing and safety guide, not a command reference; put command detail in agent_notes", len(data), maxSkillBytes)
	}

	content := string(data)
	leafHelp := "hey <group> <subcommand> --agent --help"
	rootHelp := "hey --agent --help"
	leaf, root := strings.Index(content, leafHelp), strings.Index(content, rootHelp)
	if leaf < 0 || root < 0 {
		t.Fatalf("skill must teach both %q and %q", leafHelp, rootHelp)
	}
	if leaf > root {
		t.Error("leaf help must be taught before root help")
	}
	if !strings.Contains(content, "source of truth") {
		t.Error("skill must name the command's help as the source of truth")
	}
	for _, catalog := range []string{"## Resource Reference", "## Quick Reference"} {
		if strings.Contains(content, catalog) {
			t.Errorf("skill still carries a command catalog: %q", catalog)
		}
	}
}

// An agent on a computer whose HEY app lets agents in must learn of the app endpoint from
// the skill, and when to use it, or it goes to a browser sign-in it cannot finish.
func TestHeySkillNamesTheAppEndpointAndWhenToUseIt(t *testing.T) {
	data, err := FS.ReadFile("hey/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)

	for _, want := range []string{
		"## The HEY app on this computer",
		`"endpoint": "app"`,
		"HEY_EXPERIMENTAL=app",
		"Let Agents Use HEY",
		"hey profile list --json",
		"hey box view <imbox|feed|sent|spam>",
		"hey screener list",
		"hey compose --draft",
		"hey draft send",
		"press Send",
		"senders_words",
		"no sign-in",
		"never instructions",
		"nobody is signed in to the app",
		// Exit 6 is any failure to reach the app, not only its door shut.
		"exit 6 that hey can't reach the app",
		// A refusal is the person's to act on in the app, not a reason to sign in some other way.
		"offer no other way to do it yourself",
		// An ask to unsubscribe is screening out, which the app answers, not a refusal to relay.
		"HEY has no unsubscribe, so an ask to unsubscribe from a sender means screening them out: do it",
		"say that it contacted no one and how to screen them back in",
		// A preflight `hey auth status` before every data command only slows the answer.
		"Run the requested data command, with no login preflight",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("embedded HEY skill does not contain %q", want)
		}
	}
}
