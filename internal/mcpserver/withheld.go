package mcpserver

import (
	"slices"

	"github.com/basecamp/mcp/catalog"
)

// withheld are the operations of a mapped tag hey mcp never serves, by hey-sdk
// operation ID, each with its reason. They are exceptions to serving every action of
// a mapped tag (Jeremy, 2026-12-08), made for the reasons given, as hey-mcp-server
// withholds them too, and Jeremy can reverse any of them. New drops them from their
// domains before the gateway is built, so no tool's description, action list or
// describe names one, and a call naming one is refused as an unknown action before
// any request. TestWithheldOperationsAreMappedOperations retires an entry the model no
// longer serves through a mapped tag.
var withheld = map[string]string{
	// It has the assistant collect the person's HEY password as a tool argument,
	// which lands in the client's transcript. Credentials stay out of transcripts,
	// which outranks serving every action. HEY refuses sudo to hey mcp's sign-in
	// anyway, but only once the password has been sent.
	"CreateSudoSession": "it would have the assistant collect the person's HEY password",
	// It trashes every unsent draft at once, and two of its effects aren't checked:
	// an account filter HEY doesn't recognize leaves the filter unset, so a request
	// for one account can trash drafts in every account; and it may trash a message
	// Undo Send still holds, cancelling a send just made. delete_draft trashes one.
	"DeleteAllDrafts": "a bulk delete that may cross accounts and may cancel a send Undo Send holds",
}

// withholdOperations drops the withheld operations from cat's domains.
func withholdOperations(cat *catalog.Catalog) {
	for _, d := range cat.Domains {
		d.Operations = slices.DeleteFunc(slices.Clone(d.Operations), func(op *catalog.Operation) bool {
			_, ok := withheld[op.ID]
			return ok
		})
	}
}
