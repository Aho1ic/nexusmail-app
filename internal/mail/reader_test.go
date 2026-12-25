package mail

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"strings"
	"testing"
)

func TestReaderHTMLRestoresOnlySanitizedImageMarkers(t *testing.T) {
	cleaned := sanitizeHTML(`<div style="background-image:url(https://images.example/bg.png)"><img src="https://images.example/photo.png"><script>alert(1)</script><iframe src="https://bad.example"></iframe></div>`)
	allowed := ReaderHTML(cleaned, true)
	if !strings.Contains(allowed, `src="https://images.example/photo.png"`) || !strings.Contains(allowed, `https://images.example/bg.png`) || !strings.Contains(allowed, `background-image:`) {
		t.Fatalf("missing opted-in images: %s", allowed)
	}
	if strings.Contains(allowed, "<script") || strings.Contains(allowed, "<iframe") {
		t.Fatal("active content restored")
	}
	if ReaderHTML(cleaned, false) != cleaned {
		t.Fatal("blocked presentation changed")
	}
	attack := ReaderHTML(`<img data-nexusmail-remote-src="javascript:alert(1)"><p data-nexusmail-remote-style-bg="https://example.test/');color:red;/*">x</p>`, true)
	if strings.Contains(attack, `src="javascript`) || strings.Contains(attack, `color:red`) {
		t.Fatalf("unsafe URL restored: %s", attack)
	}
}

// A background that is waiting for consent leaves no trace in the style: the dark page turned anything that named one
// back to its light colours, and its text was then dark on dark. Allowed, both ways to give one come back.
func TestReaderHTMLRestoresBackgroundPictures(t *testing.T) {
	for _, input := range []string{
		`<table style="color:#333;background-image:url(https://images.example/bg.png)"><tr><td>x</td></tr></table>`,
		`<table style="color:#333" background="https://images.example/bg.png"><tr><td>x</td></tr></table>`,
	} {
		cleaned := sanitizeHTML(input)
		if cleaned != `<table style="color: #333" data-nexusmail-remote-style-bg="https://images.example/bg.png"><tr><td>x</td></tr></table>` {
			t.Errorf("blocked = %s", cleaned)
		}
		if allowed := ReaderHTML(cleaned, true); allowed != `<table style="color: #333;background-image:url(&#34;https://images.example/bg.png&#34;);"><tr><td>x</td></tr></table>` {
			t.Errorf("allowed = %s", allowed)
		}
	}
	// The layer under a picture stays; the picture's own place goes with it.
	if got := sanitizeHTML(`<td style="background-image:url(https://images.example/a.png), linear-gradient(#111, #333)">x</td>`); got != `<td style="background-image: linear-gradient(#111, #333)" data-nexusmail-remote-style-bg="https://images.example/a.png">x</td>` {
		t.Errorf("layers = %s", got)
	}
	// A picture that a later declaration takes away stays away when pictures are allowed.
	for input, want := range map[string]string{
		`<style>.a{background:url(https://images.example/a.png)} .b{background:#C74634}</style><td class="a b">x</td>`:       `<td style="background: #C74634">x</td>`,
		`<td background="https://images.example/a.png" style="background:#fff">x</td>`:                                       `<td style="background: #fff">x</td>`,
		`<td style="background:url(https://images.example/a.png);background-image:url(https://images.example/b.png)">x</td>`: `<td style="background-image:url(&#34;https://images.example/b.png&#34;);">x</td>`,
		`<td background="https://images.example/a.png" style="background-color:#fff">x</td>`:                                 `<td style="background-color: #fff;background-image:url(&#34;https://images.example/a.png&#34;);">x</td>`,
	} {
		if got := ReaderHTML(sanitizeHTML(input), true); got != want {
			t.Errorf("%s\n got %s\nwant %s", input, got, want)
		}
	}
}

func TestReaderInlineImageLimits(t *testing.T) {
	pixel, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
	if err != nil {
		t.Fatal(err)
	}
	bomb := append([]byte(nil), pixel...)
	binary.BigEndian.PutUint32(bomb[16:20], 100_000)
	binary.BigEndian.PutUint32(bomb[20:24], 100_000)
	binary.BigEndian.PutUint32(bomb[29:33], crc32.ChecksumIEEE(bomb[12:29]))
	for _, tc := range []struct {
		name  string
		image []byte
		count int
		want  int
	}{
		{"oversized part", append(append([]byte(nil), pixel...), make([]byte, 2<<20)...), 1, 0},
		{"pixel bomb", bomb, 1, 0},
		{"count ceiling", pixel, 40, 32},
		{"aggregate ceiling", append(append([]byte(nil), pixel...), make([]byte, (2<<20)-len(pixel))...), 5, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var raw strings.Builder
			raw.WriteString("MIME-Version: 1.0\r\nContent-Type: multipart/related; boundary=x\r\n\r\n")
			for i := 0; i < tc.count; i++ {
				fmt.Fprintf(&raw, "--x\r\nContent-Type: image/png\r\nContent-ID: <part%d>\r\nContent-Transfer-Encoding: base64\r\n\r\n%s\r\n", i, base64.StdEncoding.EncodeToString(tc.image))
			}
			raw.WriteString("--x--\r\n")
			images, err := ReaderInlineImages(strings.NewReader(raw.String()))
			if err != nil {
				t.Fatal(err)
			}
			if len(images) != tc.want {
				t.Fatalf("got %d presentations, want %d", len(images), tc.want)
			}
		})
	}
}

func TestReaderInlineImagesAreBoundedRasterPresentations(t *testing.T) {
	raw := []byte("MIME-Version: 1.0\r\nContent-Type: multipart/related; boundary=x\r\n\r\n--x\r\nContent-Type: image/png\r\nContent-ID: <pixel>\r\nContent-Transfer-Encoding: base64\r\n\r\niVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==\r\n--x\r\nContent-Type: image/svg+xml\r\nContent-ID: <script>\r\n\r\n<svg onload='evil()'/>\r\n--x\r\nContent-Type: image/png\r\nContent-ID: <fake>\r\n\r\n<html>not raster</html>\r\n--x--\r\n")
	images, err := ReaderInlineImages(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(images) != 1 || images[0].ContentID != "pixel" || images[0].MIMEType != "image/png" || len(images[0].Data) == 0 {
		t.Fatalf("unexpected inline presentation: %#v", images)
	}
}
