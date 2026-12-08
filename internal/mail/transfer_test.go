package mail

import (
	"bytes"
	"testing"
)

func TestDecodeTransferEncoding(t *testing.T) {
	pdf := []byte("%PDF-1.7\n\x00\x01binary")
	cases := []struct {
		name     string
		encoding string
		body     string
		want     []byte
	}{
		{"base64 with line breaks", "base64", "JVBERi0xLjcK\r\nAAFiaW5hcnk=\r\n", pdf},
		{"base64 with trailing spaces", "BASE64", "JVBERi0xLjcK \r\nAAFiaW5hcnk= \r\n", pdf},
		{"quoted-printable", "quoted-printable", "caf=C3=A9 =\r\nsoft break", []byte("café soft break")},
		{"7bit passes through", "7bit", "plain text", []byte("plain text")},
		{"absent passes through", "", "raw", []byte("raw")},
		{"binary passes through", "binary", "\x00\x01", []byte("\x00\x01")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeTransferEncoding(tc.encoding, []byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
	for _, bad := range []struct{ encoding, body string }{{"base64", "not base64!!"}, {"x-uuencode", "begin 644 a"}} {
		if _, err := DecodeTransferEncoding(bad.encoding, []byte(bad.body)); err == nil {
			t.Fatalf("%s %q decoded without error", bad.encoding, bad.body)
		}
	}
}
