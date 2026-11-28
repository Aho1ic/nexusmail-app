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
