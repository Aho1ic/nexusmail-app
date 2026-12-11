package mail

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/png"
	"strings"
	"testing"
)

const strayBody = "5oiR5piv5rWL6K+V5YaF5a65CuaIkeaYr+a1i+ivleWGheWuuQrmiJHmmK/mtYvor5Xl\r\nhoXlrrk="
const strayText = "我是测试内容\n我是测试内容\n我是测试内容"

// RFC 2045 §6.8: bytes outside the base64 alphabet are ignored. Tencent Exmail sent a body with one invisible byte
// after its padding, and the strict decoder read the whole body as empty.
func TestBase64BodiesIgnoreBytesOutsideTheAlphabet(t *testing.T) {
	for _, stray := range []string{"", "\x00", "\x1a", " ", "!", " ", "\t"} {
		single := "MIME-Version: 1.0\r\nFrom: a@example.test\r\nSubject: x\r\nContent-Type: text/plain; charset=utf-8\r\n" +
			"Content-Transfer-Encoding: base64\r\n\r\n" + strayBody + stray + "\r\n"
		parsed, err := Parse(strings.NewReader(single))
		if err != nil || parsed.Text != strayText {
			t.Errorf("single part, stray %q: text %q err %v", stray, parsed.Text, err)
		}
		multi := "MIME-Version: 1.0\r\nFrom: a@example.test\r\nContent-Type: multipart/alternative; boundary=B\r\n\r\n" +
			"--B\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: BASE64\r\n\r\n" + strayBody + stray + "\r\n" +
			"--B\r\nContent-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
			base64.StdEncoding.EncodeToString([]byte("<p>你好</p>")) + stray + "\r\n--B--\r\n"
		parsed, err = Parse(strings.NewReader(multi))
		if err != nil || parsed.Text != strayText || !strings.Contains(parsed.HTML, "你好") {
			t.Errorf("multipart, stray %q: text %q html %q err %v", stray, parsed.Text, parsed.HTML, err)
		}
	}
	// Charsets still apply to a leniently decoded text part.
	gbk := "MIME-Version: 1.0\r\nContent-Type: text/plain; charset=gb2312\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
		base64.StdEncoding.EncodeToString([]byte{0xc4, 0xe3, 0xba, 0xc3}) + "\x00\r\n"
	if parsed, err := Parse(strings.NewReader(gbk)); err != nil || parsed.Text != "你好" {
		t.Errorf("gb2312 body: %q %v", parsed.Text, err)
	}
}

func tinyPNG(t *testing.T) string {
	t.Helper()
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buffer.Bytes())
}

// Alimail and others label inline pictures application/octet-stream; the picture is what its bytes are. A label
// that is not an image and bytes that are not a raster image stay out.
func TestInlineImagesAreKnownByTheirBytes(t *testing.T) {
	picture := tinyPNG(t)
	part := func(contentType, cid, body string) string {
		return "--B\r\nContent-Type: " + contentType + "\r\nContent-ID: <" + cid + ">\r\nContent-Transfer-Encoding: base64\r\n\r\n" + body + "\r\n"
	}
	raw := "MIME-Version: 1.0\r\nContent-Type: multipart/related; boundary=B\r\n\r\n" +
		"--B\r\nContent-Type: text/html\r\n\r\n<img src=\"cid:a\"><img src=\"cid:b\"><img src=\"cid:c\"><img src=\"cid:d\">\r\n" +
		part("application/octet-stream; name=\"a.png\"", "a", picture) +
		part("application/png", "b", picture+"\x00") +
		part("image/svg+xml", "c", base64.StdEncoding.EncodeToString([]byte("<svg xmlns=\"http://www.w3.org/2000/svg\"/>"))) +
		part("text/html", "d", picture) +
		"--B--\r\n"
	images, err := ReaderInlineImages(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, img := range images {
		got[img.ContentID] = img.MIMEType
	}
	if len(got) != 2 || got["a"] != "image/png" || got["b"] != "image/png" {
		t.Errorf("inline images: %v", got)
	}
}
