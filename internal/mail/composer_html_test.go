package mail

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"strings"
	"testing"
)

// mimeNode is a parsed part: its media type, a few headers, its decoded-enough
// body and its children, so a test can assert the whole tree at once.
type mimeNode struct {
	mediaType   string
	params      map[string]string
	contentID   string
	disposition string
	body        string
	children    []mimeNode
}

func parseNode(t *testing.T, contentType, contentID, disposition string, body io.Reader) mimeNode {
	t.Helper()
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		t.Fatalf("Content-Type %q: %v", contentType, err)
	}
	node := mimeNode{mediaType: mediaType, params: params, contentID: contentID, disposition: disposition}
	if !strings.HasPrefix(mediaType, "multipart/") {
		data, err := io.ReadAll(body)
		if err != nil {
			t.Fatal(err)
		}
		node.body = string(data)
		return node
	}
	reader := multipart.NewReader(body, params["boundary"])
	for {
		part, err := reader.NextRawPart()
		if errors.Is(err, io.EOF) {
			return node
		}
		if err != nil {
			t.Fatal(err)
		}
		node.children = append(node.children, parseNode(t, part.Header.Get("Content-Type"), part.Header.Get("Content-ID"), part.Header.Get("Content-Disposition"), part))
	}
}

func composeTree(t *testing.T, input Outgoing) mimeNode {
	t.Helper()
	raw, err := Compose(input)
	if err != nil {
		t.Fatal(err)
	}
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("the composed message does not parse: %v", err)
	}
	return parseNode(t, message.Header.Get("Content-Type"), "", "", message.Body)
}

func htmlFixture() Outgoing {
	return Outgoing{
		MessageID: "<id@example.test>", From: mail.Address{Address: "me@example.test"},
		To: []mail.Address{{Address: "to@example.test"}}, Subject: "Rich",
		BodyText: "Hello", BodyHTML: `<p><b>Hello</b><img src="cid:img1@nexusmail.local"></p>`,
	}
}

func TestComposeHTMLWithoutImagesIsAlternative(t *testing.T) {
	tree := composeTree(t, htmlFixture())
	if tree.mediaType != "multipart/alternative" || len(tree.children) != 2 ||
		tree.children[0].mediaType != "text/plain" || tree.children[1].mediaType != "text/html" {
		t.Fatalf("unexpected shape: %+v", tree)
	}
	if !strings.Contains(tree.children[1].body, "<b>Hello</b>") {
		t.Fatalf("the HTML body is missing: %q", tree.children[1].body)
	}
}

func TestComposeInlineImagesGoInsideRelatedAndFilesInsideMixed(t *testing.T) {
	input := htmlFixture()
	input.Attachments = []OutgoingAttachment{
		{Filename: "photo.jpg", ContentType: "image/jpeg", Data: strings.NewReader("jpeg-bytes"), ContentID: "img1@nexusmail.local"},
		{Filename: "report.pdf", ContentType: "application/pdf", Data: strings.NewReader("%PDF")},
	}
	tree := composeTree(t, input)
	if tree.mediaType != "multipart/mixed" || len(tree.children) != 2 {
		t.Fatalf("top level: %+v", tree)
	}
	alternative, file := tree.children[0], tree.children[1]
	if alternative.mediaType != "multipart/alternative" || len(alternative.children) != 2 {
		t.Fatalf("body: %+v", alternative)
	}
	related := alternative.children[1]
	if related.mediaType != "multipart/related" || related.params["type"] != "text/html" || len(related.children) != 2 {
		t.Fatalf("related: %+v", related)
	}
	image := related.children[1]
	if related.children[0].mediaType != "text/html" || image.mediaType != "image/jpeg" ||
		image.contentID != "<img1@nexusmail.local>" || !strings.HasPrefix(image.disposition, "inline") {
		t.Fatalf("inline image: %+v", image)
	}
	if file.mediaType != "application/pdf" || !strings.HasPrefix(file.disposition, "attachment") || file.contentID != "" {
		t.Fatalf("file: %+v", file)
	}
}

func TestComposeTreatsAContentIDWithoutHTMLAsAnOrdinaryAttachment(t *testing.T) {
	input := htmlFixture()
	input.BodyHTML = ""
	input.Attachments = []OutgoingAttachment{{Filename: "photo.jpg", ContentType: "image/jpeg", Data: strings.NewReader("x"), ContentID: "img1@nexusmail.local"}}
	tree := composeTree(t, input)
	if tree.mediaType != "multipart/mixed" || len(tree.children) != 2 || tree.children[0].mediaType != "text/plain" {
		t.Fatalf("unexpected shape: %+v", tree)
	}
	if image := tree.children[1]; image.contentID != "" || !strings.HasPrefix(image.disposition, "attachment") {
		t.Fatalf("image: %+v", image)
	}
}

func TestComposePlainTextStaysASinglePart(t *testing.T) {
	input := htmlFixture()
	input.BodyHTML = ""
	raw, err := Compose(input)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("Content-Type: text/plain; charset=\"UTF-8\"\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\nHello")) {
		t.Fatalf("plain text changed shape:\n%s", raw)
	}
}
