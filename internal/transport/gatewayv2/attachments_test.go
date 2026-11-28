package gatewayv2

import (
	"strings"
	"testing"
)

// TestSafeAttachmentNameStripsPathsAndDelimiters is the header-injection guard: the
// filename comes from the sender's MIME, so it must not be able to add a header, break
// the quoted string, or write outside the download directory.
func TestSafeAttachmentNameStripsPathsAndDelimiters(t *testing.T) {
	cases := map[string]string{
		`../../etc/passwd`:          "passwd",
		`..\\..\\windows\\system32`: "system32",
		`re"port.pdf`:               "report.pdf",
		"a\r\nX-Injected: 1.txt":    "aX-Injected: 1.txt",
		`  spaced.txt  `:            "spaced.txt",
		"/absolute/path.txt":        "path.txt",
		"":                          "attachment",
		"...":                       "attachment",
	}
	for in, want := range cases {
		if got := safeAttachmentName(in); got != want {
			t.Errorf("safeAttachmentName(%q) = %q, want %q", in, got, want)
		}
	}
	// A filename can never carry a CR/LF into the header, whatever it contains.
	for _, in := range []string{"a\rb.txt", "a\nb.txt", "a\r\nb.txt"} {
		got := safeAttachmentName(in)
		if strings.ContainsAny(got, "\r\n") {
			t.Errorf("safeAttachmentName(%q) = %q, still contains a line break", in, got)
		}
	}
}

// TestAttachmentContentTypeRefusesScriptableTypes pins that a sender cannot choose a
// media type the browser would execute in the API's origin: a text/html attachment
// served inline is stored XSS against a same-origin reader.
func TestAttachmentContentTypeRefusesScriptableTypes(t *testing.T) {
	for _, declared := range []string{
		"text/html",
		"text/html; charset=utf-8",
		"image/svg+xml",
		"application/xhtml+xml",
		"application/xml",
		"text/xml",
	} {
		if got := attachmentContentType(declared); got != "application/octet-stream" {
			t.Errorf("attachmentContentType(%q) = %q, want octet-stream", declared, got)
		}
	}
	if got := attachmentContentType("image/png"); got != "image/png" {
		t.Errorf("a harmless type was rewritten to %q", got)
	}
	if got := attachmentContentType("not a media type;;;"); got != "application/octet-stream" {
		t.Errorf("a malformed type was accepted as %q", got)
	}
	if got := attachmentContentType(""); got != "application/octet-stream" {
		t.Errorf("an empty type was accepted as %q", got)
	}
}
