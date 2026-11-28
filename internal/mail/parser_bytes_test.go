package mail

import (
	"strings"
	"testing"
)

// TestParsedDecodedBytesCountsDecodedContent pins the measurement the paid tier is priced on.
//
// §9.1 bounds a message's "解码内容总量" rather than its wire length, and the difference is not
// cosmetic: a base64 part is about 4/3 of its decoded size, and a quoted-printable one can be
// much larger again. A counter that measured the encoded length would overstate a small
// message and, worse, disagree with what the mailbox actually stores.
//
// The cases are written as exact decoded sizes so a counter that measured the wire form, or
// that counted a part twice, fails rather than being merely imprecise.
func TestParsedDecodedBytesCountsDecodedContent(t *testing.T) {
	// "hello world" is 11 bytes, and the body below is 11 bytes on the wire too, so this case
	// fails if the counter measures anything other than the body.
	plain := "Subject: t\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nhello world"
	parsed, err := Parse(strings.NewReader(plain))
	if err != nil {
		t.Fatalf("parse plain: %v", err)
	}
	if parsed.DecodedBytes != int64(len("hello world")) {
		t.Errorf("plain DecodedBytes = %d, want %d", parsed.DecodedBytes, len("hello world"))
	}

	// A base64 body whose encoding is longer than its content: "hello world" encodes to
	// "aGVsbG8gd29ybGQ=". Counting the encoded form would report 16 instead of 11, which is the
	// exact drift this test exists to catch.
	b64 := "Subject: t\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\naGVsbG8gd29ybGQ="
	parsedB64, err := Parse(strings.NewReader(b64))
	if err != nil {
		t.Fatalf("parse base64: %v", err)
	}
	if parsedB64.DecodedBytes != int64(len("hello world")) {
		t.Errorf("base64 DecodedBytes = %d, want the decoded %d (measuring the encoded form would report 16)",
			parsedB64.DecodedBytes, len("hello world"))
	}

	// A multipart message: the sizes of both leaf bodies add up, so a counter that only
	// measured the first part fails here.
	multipart := strings.Join([]string{
		"Subject: t",
		`Content-Type: multipart/alternative; boundary="b"`,
		"",
		"--b",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"plain part",
		"--b",
		"Content-Type: text/html; charset=utf-8",
		"",
		"<p>html part</p>",
		"--b--",
		"",
	}, "\r\n")
	parsedMulti, err := Parse(strings.NewReader(multipart))
	if err != nil {
		t.Fatalf("parse multipart: %v", err)
	}
	want := int64(len("plain part") + len("<p>html part</p>"))
	if parsedMulti.DecodedBytes != want {
		t.Errorf("multipart DecodedBytes = %d, want %d (both leaf bodies)", parsedMulti.DecodedBytes, want)
	}
	if parsedMulti.DecodedBytes <= int64(len("plain part")) {
		t.Error("a counter that stops at the first body would satisfy the earlier cases but not this one")
	}
}
