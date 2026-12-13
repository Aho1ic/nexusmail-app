package mail

import (
	"strings"
	"testing"
)

func TestParseUnsubscribe(t *testing.T) {
	cases := []struct {
		name       string
		list, post string
		want       Unsubscribe
	}{
		{
			name: "one-click https and mailto",
			list: "<mailto:leave@list.example.com?subject=unsubscribe>, <https://list.example.com/u/abc?x=1>",
			post: "List-Unsubscribe=One-Click",
			want: Unsubscribe{HTTPS: "https://list.example.com/u/abc?x=1", Mailto: "mailto:leave@list.example.com?subject=unsubscribe", OneClick: true},
		},
		{
			name: "https without the post header opens a page",
			list: "<https://list.example.com/u/abc>",
			want: Unsubscribe{HTTPS: "https://list.example.com/u/abc"},
		},
		{
			name: "one-click needs https",
			list: "<mailto:leave@list.example.com>",
			post: "List-Unsubscribe=One-Click",
			want: Unsubscribe{Mailto: "mailto:leave@list.example.com"},
		},
		{
			name: "plain http and other schemes are dropped",
			list: "<http://list.example.com/u>, <javascript:alert(1)>, <ftp://x.example.com>",
			post: "List-Unsubscribe=One-Click",
			want: Unsubscribe{},
		},
		{
			name: "comments outside brackets and folding inside are ignored",
			list: "(click) <https://list.example.com/u/\r\n abc> (or write) <mailto:leave@list.example.com>",
			want: Unsubscribe{HTTPS: "https://list.example.com/u/abc", Mailto: "mailto:leave@list.example.com"},
		},
		{
			name: "only the first of each kind",
			list: "<https://a.example.com/1>, <https://b.example.com/2>, <mailto:a@x.example.com>, <mailto:b@x.example.com>",
			want: Unsubscribe{HTTPS: "https://a.example.com/1", Mailto: "mailto:a@x.example.com"},
		},
		{
			name: "credentials in the URL and a mailto without an address are refused",
			list: "<https://user:pass@list.example.com/u>, <mailto:?subject=x>",
			want: Unsubscribe{},
		},
		{
			name: "post value is case-insensitive but must match",
			list: "<https://list.example.com/u>",
			post: " list-unsubscribe=one-click ",
			want: Unsubscribe{HTTPS: "https://list.example.com/u", OneClick: true},
		},
		{
			name: "unterminated bracket",
			list: "<https://list.example.com/u",
			want: Unsubscribe{},
		},
		{
			name: "overlong address",
			list: "<https://list.example.com/" + strings.Repeat("a", maxUnsubscribeURL) + ">",
			want: Unsubscribe{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseUnsubscribe(tc.list, tc.post); got != tc.want {
				t.Fatalf("ParseUnsubscribe = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestUnsubscribeFromMessage(t *testing.T) {
	raw := []byte("From: News <news@list.example.com>\r\n" +
		"Subject: Weekly\r\n" +
		"List-Unsubscribe: <https://list.example.com/u/abc>,\r\n <mailto:leave@list.example.com>\r\n" +
		"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n" +
		"\r\nbody\r\n")
	got := UnsubscribeFromMessage(raw)
	want := Unsubscribe{HTTPS: "https://list.example.com/u/abc", Mailto: "mailto:leave@list.example.com", OneClick: true}
	if got != want {
		t.Fatalf("UnsubscribeFromMessage = %+v, want %+v", got, want)
	}
	if got := UnsubscribeFromMessage([]byte("Subject: hi\r\n\r\nbody")); !got.Empty() {
		t.Fatalf("a message without the header gave %+v", got)
	}
	if got := UnsubscribeFromMessage(nil); !got.Empty() {
		t.Fatalf("an empty message gave %+v", got)
	}
}
