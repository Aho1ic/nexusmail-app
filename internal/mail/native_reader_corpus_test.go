package mail

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

// The corpus is the security regression baseline for the native reader: the
// same bytes the iOS client will render are pushed through the real parser here,
// so a sanitizer regression fails in this repository rather than on a device.
//
// Every fixture is generated and synthetic. No real message, address or
// credential is stored.
const corpusDir = "../../tests/fixtures/mail/native-reader"

type corpusCase struct {
	File   string `json:"file"`
	Expect struct {
		OTP                    string   `json:"otp"`
		Charset                string   `json:"charset"`
		HasHTML                bool     `json:"has_html"`
		RemoteResources        bool     `json:"remote_resources"`
		MustRemove             []string `json:"must_remove"`
		MustNotContain         []string `json:"must_not_contain"`
		MustDefer              []string `json:"must_defer"`
		MustKeep               []string `json:"must_keep"`
		AttachmentCount        int      `json:"attachment_count"`
		CIDPresent             bool     `json:"cid_present"`
		DuplicateCIDCount      int      `json:"duplicate_cid_count"`
		ParseMustNotPanic      bool     `json:"parse_must_not_panic"`
		DepthLimit             int      `json:"depth_limit"`
		FilenameMustNotContain []string `json:"filename_must_not_contain"`
	} `json:"expect"`
}

type corpusManifest struct {
	Cases []corpusCase `json:"cases"`
}

func loadCorpus(t *testing.T) corpusManifest {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(corpusDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var manifest corpusManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("parse manifest: %v", err)
	}
	if len(manifest.Cases) == 0 {
		t.Fatal("manifest lists no cases")
	}
	return manifest
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(corpusDir, name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return raw
}

// TestNativeReaderCorpusParsesWithoutPanic proves every fixture survives parsing.
// A panic here would be a remote crash in the client, since the bytes come from
// whoever sends the mail.
func TestNativeReaderCorpusParsesWithoutPanic(t *testing.T) {
	for _, testCase := range loadCorpus(t).Cases {
		t.Run(testCase.File, func(t *testing.T) {
			raw := readFixture(t, testCase.File)
			parsed, err := Parse(strings.NewReader(string(raw)))
			if err != nil {
				// A parse error is acceptable for hostile input; a panic is not.
				t.Logf("parse returned error (acceptable): %v", err)
				return
			}
			if testCase.Expect.HasHTML && parsed.HTML == "" {
				t.Errorf("expected HTML body, got none (text=%d bytes)", len(parsed.Text))
			}
		})
	}
}

// TestNativeReaderCorpusExtractsExpectedOTP keeps the OTP expectations honest:
// the corpus says which fixtures contain a code and what it is.
func TestNativeReaderCorpusExtractsExpectedOTP(t *testing.T) {
	for _, testCase := range loadCorpus(t).Cases {
		if testCase.Expect.OTP == "" {
			continue
		}
		t.Run(testCase.File, func(t *testing.T) {
			raw := readFixture(t, testCase.File)
			parsed, err := Parse(strings.NewReader(string(raw)))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			code, ok := DetectOTP(parsed.Subject, parsed.Text, parsed.HTML)
			if !ok {
				t.Fatalf("no OTP detected; want %s", testCase.Expect.OTP)
			}
			if code != testCase.Expect.OTP {
				t.Fatalf("OTP = %q, want %q", code, testCase.Expect.OTP)
			}
		})
	}
}

// TestNativeReaderCorpusStripsActiveContent is the security assertion: script,
// iframe, object and form must be gone from the sanitized HTML, and no
// javascript: URL or event handler may survive.
func TestNativeReaderCorpusStripsActiveContent(t *testing.T) {
	for _, testCase := range loadCorpus(t).Cases {
		if len(testCase.Expect.MustRemove) == 0 && len(testCase.Expect.MustNotContain) == 0 {
			continue
		}
		t.Run(testCase.File, func(t *testing.T) {
			raw := readFixture(t, testCase.File)
			parsed, err := Parse(strings.NewReader(string(raw)))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			lowered := strings.ToLower(parsed.HTML)
			for _, tag := range testCase.Expect.MustRemove {
				if strings.Contains(lowered, "<"+tag) {
					t.Errorf("sanitized HTML still contains <%s>", tag)
				}
			}
			for _, needle := range testCase.Expect.MustNotContain {
				if strings.Contains(lowered, strings.ToLower(needle)) {
					t.Errorf("sanitized HTML still contains %q", needle)
				}
			}
		})
	}
}

// TestNativeReaderCorpusDefersRemoteResources proves remote fetches are parked
// rather than performed: the URL survives (so the user can opt in) but not as a
// live src, which is what stops the tracking pixel firing on open.
func TestNativeReaderCorpusDefersRemoteResources(t *testing.T) {
	for _, testCase := range loadCorpus(t).Cases {
		if len(testCase.Expect.MustDefer) == 0 {
			continue
		}
		t.Run(testCase.File, func(t *testing.T) {
			raw := readFixture(t, testCase.File)
			parsed, err := Parse(strings.NewReader(string(raw)))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			for _, url := range testCase.Expect.MustDefer {
				if !strings.Contains(parsed.HTML, url) {
					t.Errorf("expected the deferred URL %q to remain recoverable", url)
				}
			}
			// Attribute-level check, not a substring one: the deferred URL lives in
			// `data-nexusmail-remote-src`, which *contains* the text `src="https://…`,
			// so a naive Contains would report a false positive. Only an attribute
			// actually named src/srcset may not carry a remote URL.
			tokenizer := html.NewTokenizer(strings.NewReader(parsed.HTML))
			for {
				switch tokenizer.Next() {
				case html.ErrorToken:
					goto done
				case html.StartTagToken, html.SelfClosingTagToken:
					token := tokenizer.Token()
					for _, attr := range token.Attr {
						if attr.Key != "src" && attr.Key != "srcset" {
							continue
						}
						if strings.Contains(attr.Val, "track.invalid") {
							t.Errorf("<%s %s=%q> is a live remote load", token.Data, attr.Key, attr.Val)
						}
					}
				}
			}
		done:
			if strings.Contains(parsed.HTML, "<link") {
				t.Error("<link> survived; a remote stylesheet must not be loadable")
			}
		})
	}
}

// TestNativeReaderCorpusKeepsSafeLayout guards the other half of the contract:
// sanitizing must not destroy legitimate presentation.
func TestNativeReaderCorpusKeepsSafeLayout(t *testing.T) {
	for _, testCase := range loadCorpus(t).Cases {
		if len(testCase.Expect.MustKeep) == 0 {
			continue
		}
		t.Run(testCase.File, func(t *testing.T) {
			raw := readFixture(t, testCase.File)
			parsed, err := Parse(strings.NewReader(string(raw)))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			lowered := strings.ToLower(parsed.HTML)
			for _, needle := range testCase.Expect.MustKeep {
				if !strings.Contains(lowered, strings.ToLower(needle)) {
					t.Errorf("sanitized HTML lost %q, which is safe layout", needle)
				}
			}
		})
	}
}

// TestNativeReaderCorpusNormalizesAttachmentFilenames proves a traversal name
// cannot escape: the parser must not hand the client a path.
func TestNativeReaderCorpusNormalizesAttachmentFilenames(t *testing.T) {
	for _, testCase := range loadCorpus(t).Cases {
		if len(testCase.Expect.FilenameMustNotContain) == 0 {
			continue
		}
		t.Run(testCase.File, func(t *testing.T) {
			raw := readFixture(t, testCase.File)
			headers, err := ListAttachments(strings.NewReader(string(raw)))
			if err != nil {
				t.Fatalf("ListAttachments: %v", err)
			}
			if len(headers) != testCase.Expect.AttachmentCount {
				t.Errorf("found %d attachments, want %d", len(headers), testCase.Expect.AttachmentCount)
			}
			for _, header := range headers {
				for _, forbidden := range testCase.Expect.FilenameMustNotContain {
					if strings.Contains(header.Filename, forbidden) {
						t.Errorf("filename %q still contains %q", header.Filename, forbidden)
					}
				}
				if filepath.IsAbs(header.Filename) {
					t.Errorf("filename %q is an absolute path", header.Filename)
				}
			}
		})
	}
}

// TestNativeReaderCorpusReportsCIDSeparately covers inline images: the reader
// must be able to resolve a cid: reference without treating it as a remote load,
// and duplicate CIDs must not collapse into one entry.
func TestNativeReaderCorpusReportsCIDSeparately(t *testing.T) {
	for _, testCase := range loadCorpus(t).Cases {
		if !testCase.Expect.CIDPresent && testCase.Expect.DuplicateCIDCount == 0 {
			continue
		}
		t.Run(testCase.File, func(t *testing.T) {
			raw := readFixture(t, testCase.File)
			headers, err := ListAttachments(strings.NewReader(string(raw)))
			if err != nil {
				t.Fatalf("ListAttachments: %v", err)
			}
			withCID := 0
			for _, header := range headers {
				if header.ContentID != "" {
					withCID++
				}
			}
			if testCase.Expect.CIDPresent && withCID == 0 {
				t.Error("expected an inline part carrying a Content-ID")
			}
			if testCase.Expect.DuplicateCIDCount > 0 && withCID != testCase.Expect.DuplicateCIDCount {
				t.Errorf("found %d CID parts, want %d (duplicates must not collapse)",
					withCID, testCase.Expect.DuplicateCIDCount)
			}
		})
	}
}
