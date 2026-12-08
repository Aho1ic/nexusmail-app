package mail

import "testing"

func TestQuotedEncodedSenderNameIsDecoded(t *testing.T) {
	for raw, want := range map[string]string{
		`"=?utf-8?B?5YmN56iL5peg5b+n?=" <a@example.test>`:              "前程无忧",
		`=?utf-8?B?5YmN56iL5peg5b+n?= <a@example.test>`:                "前程无忧",
		`"=?utf-8?B?5YmN56iL?= =?utf-8?B?5peg5b+n?=" <a@example.test>`: "前程无忧",
		`"=?GB2312?B?x7CzzM7e08c=?=" <a@example.test>`:                 "前程无忧",
		`"Plain Name" <a@example.test>`:                                "Plain Name",
		`"1 =? 2" <a@example.test>`:                                    "1 =? 2",
	} {
		header := ParseHeader([]byte("From: " + raw + "\r\n\r\n"))
		if len(header.From) != 1 || header.From[0].Name != want || header.From[0].Address != "a@example.test" {
			t.Errorf("%s: got %+v", raw, header.From)
		}
	}
}
