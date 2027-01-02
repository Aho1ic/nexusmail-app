package mail

import (
	"strings"
	"testing"
)

func attachmentWith(headers ...string) string {
	return raw(
		"From: a@example.cn", "Subject: s", "MIME-Version: 1.0", "Content-Type: multipart/mixed; boundary=XX", "",
		"--XX", "Content-Type: text/plain", "", "see attached",
		"--XX", strings.Join(headers, "\r\n"), "", "data",
		"--XX--", "",
	)
}

// Every way a file name is written in real mail, right and wrong. A name that is lost becomes attachment-1, which has no
// ending and opens in no program.
func TestAttachmentNamesInEveryNotation(t *testing.T) {
	for _, tc := range []struct{ name, header, want string }{
		{"plain", `Content-Disposition: attachment; filename="report.pdf"`, "report.pdf"},
		{"raw utf-8", `Content-Disposition: attachment; filename="报表.xls"`, "报表.xls"},
		{"encoded word", `Content-Disposition: attachment; filename="=?GBK?B?saix7S54bHM=?="`, "报表.xls"},
		{"encoded word without quotes", "Content-Disposition: attachment; filename==?utf-8?B?5oql6KGoLnhscw==?=", "报表.xls"},
		{"extended utf-8", "Content-Disposition: attachment; filename*=UTF-8''%E6%8A%A5%E8%A1%A8.xls", "报表.xls"},
		{"extended gbk", "Content-Disposition: attachment; filename*=GBK''%B1%A8%B1%ED.xls", "报表.xls"},
		{"extended gb18030 with a language", "Content-Disposition: attachment; filename*=\"gb18030'zh-cn'%B1%A8%B1%ED.xls\"", "报表.xls"},
		{"extended goes before the stand-in", "Content-Disposition: attachment; filename=\"____.xls\"; filename*=GBK''%B1%A8%B1%ED.xls", "报表.xls"},
		{"extended without a charset", "Content-Disposition: attachment; filename*=%E6%8A%A5%E8%A1%A8.xls", "报表.xls"},
		{"pieces", "Content-Disposition: attachment; filename*0*=GBK''%B1%A8%B1;\r\n filename*1*=%ED;\r\n filename*2=\".xls\"", "报表.xls"},
		{"plain pieces", "Content-Disposition: attachment; filename*0=\"quarterly \"; filename*1=\"report.xls\"", "quarterly report.xls"},
		{"raw gbk", `Content-Disposition: attachment; filename="` + gbkFile + `"`, "报表.xls"},
		{"raw gbk without quotes", "Content-Disposition: attachment; filename=\xb2\xe2\xca\xd4 " + gbkFile, "测试 报表.xls"},
		{"raw gbk with a backslash in a character", "Content-Disposition: attachment; filename=\"\x81\\\"; size=4", "乗"},
		{"raw traditional gbk", "Content-Disposition: attachment; filename=\"\x88\xf3\x83r\x86\xce 2024.xls\"", "報價單 2024.xls"},
		{"chinese without quotes", "Content-Disposition: attachment; filename=年度 报表.xls; size=4", "年度 报表.xls"},
		{"quote nobody closed", `Content-Disposition: attachment; filename="报表.xls`, "报表.xls"},
		{"named twice", `Content-Disposition: attachment; filename="a.xls"; filename="b.xls"`, "a.xls"},
		{"escaped quote", `Content-Disposition: attachment; filename="a \"b\".xls"`, `a "b".xls`},
		{"only in the type", "Content-Type: application/vnd.ms-excel; name=" + gbkFile, "报表.xls"},
		{"no name", "Content-Disposition: attachment", "attachment-1"},
		{"hidden characters", "Content-Disposition: attachment; filename=\"invoice \u202efdp.exe\"", "invoice fdp.exe"},
		{"a path", `Content-Disposition: attachment; filename="../../etc/passwd"`, "passwd"},
	} {
		listed, err := ListAttachments(strings.NewReader(attachmentWith(tc.header)))
		if err != nil || len(listed) != 1 || listed[0].Filename != tc.want {
			t.Errorf("%s: %+v %v, want %q", tc.name, listed, err, tc.want)
		}
	}
}

// A text file is an attachment whichever way its name is written, never the letter itself.
func TestANamedTextFileIsNotTheBody(t *testing.T) {
	message := attachmentWith("Content-Type: text/plain; name=" + gbkFile)
	parsed, err := Parse(strings.NewReader(message))
	if err != nil || parsed.Text != "see attached" {
		t.Errorf("text = %q %v", parsed.Text, err)
	}
	if listed, _ := ListAttachments(strings.NewReader(message)); len(listed) != 1 {
		t.Errorf("listed %+v", listed)
	}
}

func TestAttachmentFilenameFromAServersParameters(t *testing.T) {
	for _, tc := range []struct {
		name              string
		disposition, kind map[string]string
		want              string
	}{
		{"decoded by the server", map[string]string{"filename": "报表.xls"}, nil, "报表.xls"},
		{"raw gbk", map[string]string{"filename": gbkFile}, nil, "报表.xls"},
		{"still encoded", nil, map[string]string{"name": "=?GBK?B?saix7S54bHM=?="}, "报表.xls"},
		{"extended", map[string]string{"filename*": "GBK''%B1%A8%B1%ED.xls"}, map[string]string{"name": "x.xls"}, "报表.xls"},
		{"none", nil, map[string]string{"charset": "utf-8"}, ""},
	} {
		if got := AttachmentFilename(tc.disposition, tc.kind); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Lists of attachments are stored with the mail, and a file is asked for by its number in them. A part whose name nobody
// could read was in no list; counted in its place once it could be read, it gave every file behind it the number of the
// one before: a tap on the contract opened the picture.
func TestNumbersInStoredAttachmentListsStayRight(t *testing.T) {
	const picture = "Content-Disposition: inline; filename=现场 1.png"
	part := func(header, body string) string { return "--XX\r\n" + header + "\r\n\r\n" + body + "\r\n" }
	message := raw(
		"From: a@example.cn", "Subject: s", "MIME-Version: 1.0", "Content-Type: multipart/mixed; boundary=XX", "",
	) + "\r\n" + part("Content-Type: text/plain", "see attached") + part(picture, "the picture") +
		part("Content-Disposition: attachment; filename=contract.pdf", "the contract") +
		part("Content-Disposition: inline\r\nContent-ID: <logo@example.cn>", "the logo") +
		part("Content-Disposition: attachment", "no name") + "--XX--\r\n"
	want := []struct{ name, body string }{
		{"contract.pdf", "the contract"}, {"attachment-2", "the logo"}, {"attachment-3", "no name"}, {"现场 1.png", "the picture"},
	}
	listed, err := ListAttachments(strings.NewReader(message))
	if err != nil || len(listed) != len(want) {
		t.Fatalf("listed %+v %v", listed, err)
	}
	bodies, err := AttachmentBodies(strings.NewReader(message))
	if err != nil || len(bodies) != len(want) {
		t.Fatalf("%d bodies %v", len(bodies), err)
	}
	for i, one := range want {
		opened, data, err := OpenAttachment(strings.NewReader(message), i)
		if err != nil || opened != listed[i] || opened.Index != i || opened.Filename != one.name || string(data) != one.body || string(bodies[i]) != one.body {
			t.Errorf("%d: opened %+v %q %v, listed %+v, body %q, want %+v", i, opened, data, err, listed[i], bodies[i], one)
		}
	}
	// A letter that is nothing but such a file.
	alone := raw("From: a@example.cn", "MIME-Version: 1.0", picture, "", "the picture")
	if opened, data, err := OpenAttachment(strings.NewReader(alone), 0); err != nil || opened.Filename != "现场 1.png" || !strings.HasPrefix(string(data), "the picture") {
		t.Errorf("alone: %+v %q %v", opened, data, err)
	}
}
