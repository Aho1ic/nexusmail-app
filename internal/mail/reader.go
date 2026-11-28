package mail

import (
	"bytes"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/url"
	"strings"

	message "github.com/emersion/go-message"
	"golang.org/x/net/html"
)

// ReaderHTML restores only image markers emitted by the MIME sanitizer. The
// caller supplies sanitized HTML, never raw input. Other resource types remain
// blocked by the native reader's CSP and content rules.
func ReaderHTML(sanitized string, allowRemoteImages bool) string {
	if !allowRemoteImages {
		return sanitized
	}
	tokenizer := html.NewTokenizer(strings.NewReader(sanitized))
	var output strings.Builder
	for {
		kind := tokenizer.Next()
		if kind == html.ErrorToken {
			return output.String()
		}
		token := tokenizer.Token()
		if kind == html.StartTagToken || kind == html.SelfClosingTagToken {
			var backgrounds []string
			for i, attr := range token.Attr {
				if token.Data == "img" && attr.Key == "data-nexusmail-remote-src" {
					if target := readerImageURL(attr.Val); target != "" {
						token.Attr[i] = html.Attribute{Key: "src", Val: target}
					}
				}
				if attr.Key == "data-nexusmail-remote-style-bg" {
					for _, candidate := range strings.Split(attr.Val, "|||") {
						if target := readerImageURL(candidate); target != "" {
							backgrounds = append(backgrounds, `url("`+target+`")`)
						}
					}
				}
			}
			if len(backgrounds) > 0 {
				style := "background-image:" + strings.Join(backgrounds, ",") + ";"
				found := false
				for i := range token.Attr {
					if token.Attr[i].Key == "style" {
						token.Attr[i].Val += ";" + style
						found = true
						break
					}
				}
				if !found {
					token.Attr = append(token.Attr, html.Attribute{Key: "style", Val: style})
				}
			}
			attrs := token.Attr[:0]
			for _, attr := range token.Attr {
				if attr.Key != "data-nexusmail-remote-src" && attr.Key != "data-nexusmail-remote-style-bg" {
					attrs = append(attrs, attr)
				}
			}
			token.Attr = attrs
		}
		output.WriteString(token.String())
	}
}

func readerImageURL(value string) string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "//") {
		value = "https:" + value
	}
	// Quotes, controls and backslashes cannot escape a CSS url() or HTML attribute.
	if strings.ContainsAny(value, "\"'\\()<>\r\n\t") {
		return ""
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" || parsed.User != nil {
		return ""
	}
	return parsed.String()
}

// ReaderInlineImage is a validated, bounded image presentation, never an
// arbitrary attachment download. JSON encodes Data as base64 for the DTO.
type ReaderInlineImage struct {
	ContentID string `json:"contentId"`
	MIMEType  string `json:"mimeType"`
	Data      []byte `json:"data"`
}

// ReaderInlineImages includes CID parts even when a sender omits disposition.
// Unknown formats (including SVG/HTML) and oversized/decompression-bomb images
// remain placeholders. Limits also bound the JSON crossing the mobile bridge.
func ReaderInlineImages(reader io.Reader) ([]ReaderInlineImage, error) {
	capped := &cappedReader{reader: reader, remaining: maxParsedMessageBytes + 1}
	root, err := message.Read(capped)
	if err != nil && !message.IsUnknownCharset(err) {
		return nil, err
	}
	images := []ReaderInlineImage{}
	total := 0
	seen := map[string]bool{}
	visit := func(part *message.Entity) {
		cid := strings.Trim(strings.TrimSpace(part.Header.Get("Content-Id")), "<>")
		mimeType, _, _ := part.Header.ContentType()
		if cid == "" || len(cid) > 512 || seen[cid] || (mimeType != "image/png" && mimeType != "image/jpeg" && mimeType != "image/gif") || len(images) >= 32 {
			return
		}
		const partLimit = 2 << 20
		data, readErr := io.ReadAll(io.LimitReader(part.Body, partLimit+1))
		if readErr != nil || len(data) > partLimit || total+len(data) > 8<<20 {
			return
		}
		config, format, decodeErr := image.DecodeConfig(bytes.NewReader(data))
		if decodeErr != nil || "image/"+format != mimeType || config.Width <= 0 || config.Height <= 0 || int64(config.Width)*int64(config.Height) > 16_000_000 {
			return
		}
		total += len(data)
		seen[cid] = true
		images = append(images, ReaderInlineImage{ContentID: cid, MIMEType: mimeType, Data: data})
	}
	if multipart := root.MultipartReader(); multipart != nil {
		readers := []message.MultipartReader{multipart}
		for len(readers) > 0 {
			part, partErr := readers[len(readers)-1].NextPart()
			if errors.Is(partErr, io.EOF) {
				readers = readers[:len(readers)-1]
				continue
			}
			if partErr != nil && !message.IsUnknownCharset(partErr) {
				return images, partErr
			}
			if nested := part.MultipartReader(); nested != nil {
				if len(readers) < maxParsedMIMEDepth {
					readers = append(readers, nested)
				}
			} else {
				visit(part)
			}
		}
	} else {
		visit(root)
	}
	return images, nil
}
