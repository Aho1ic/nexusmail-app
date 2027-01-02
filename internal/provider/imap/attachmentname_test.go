//go:build sqlite_fts5

package imap

import (
	"testing"

	"nexusmail/internal/domain"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// The self-hosted server knows an attachment's name only from BODYSTRUCTURE, where the provider repeats what the sender
// wrote. It is stored readable and without the characters that turn "exe" round into something harmless.
func TestIngestStoresReadableAttachmentNames(t *testing.T) {
	part := func(disposition, contentType map[string]string) *goimap.BodyStructureSinglePart {
		return &goimap.BodyStructureSinglePart{Type: "APPLICATION", Subtype: "OCTET-STREAM", Params: contentType,
			Extended: &goimap.BodyStructureSinglePartExt{Disposition: &goimap.BodyStructureDisposition{Value: "attachment", Params: disposition}}}
	}
	for _, tc := range []struct {
		body goimap.BodyStructure
		want string
	}{
		{part(map[string]string{"filename": "\xb1\xa8\xb1\xed.xls"}, nil), "报表.xls"},
		{part(map[string]string{"filename*": "GBK''%B1%A8%B1%ED.pdf"}, nil), "报表.pdf"},
		{part(nil, map[string]string{"name": "report.doc"}), "report.doc"},
		{part(map[string]string{"filename": "invoice \u202efdp.exe"}, nil), "invoice fdp.exe"},
		{part(nil, nil), ""},
	} {
		_, attachments := (&Supervisor{}).buildFetchedMessage(domain.Mailbox{}, &imapclient.FetchMessageBuffer{BodyStructure: tc.body})
		if len(attachments) != 1 || attachments[0].Filename != tc.want {
			t.Errorf("stored %+v, want the name %q", attachments, tc.want)
		}
	}
}
