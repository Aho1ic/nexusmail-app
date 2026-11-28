package mobilebridge

import (
	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// listAllOptions asks for every mailbox's special-use flags (RFC 6154) when the server can return them. A plain LIST
// may leave \Sent, \Trash and the rest out, and then a folder named in the account's language ("Gesendet",
// "Corbeille") is recognized neither by the app nor by the role lookups here. RETURN (SPECIAL-USE) is LIST-EXTENDED
// syntax, so both capabilities are required; any other server gets the plain LIST it always got.
func listAllOptions(client *imapclient.Client) *goimap.ListOptions {
	caps := client.Caps()
	if caps.Has(goimap.CapSpecialUse) && caps.Has(goimap.CapListExtended) {
		return &goimap.ListOptions{ReturnSpecialUse: true}
	}
	return nil
}
