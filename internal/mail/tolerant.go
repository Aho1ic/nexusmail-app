package mail

import (
	"bufio"
	"encoding/base64"
	"errors"
	"io"
	"strings"

	message "github.com/emersion/go-message"
	"github.com/emersion/go-message/textproto"
)

// go-message decodes base64 strictly: one byte outside the alphabet ends the body with an error. RFC 2045 §6.8
// says a decoder must ignore such bytes, and real servers send them — Tencent Exmail returned a text/plain body
// with one invisible byte past its padding, and the whole body read as empty. readEntity and multipartParts are
// go-message's Read and MultipartReader with that one difference: a base64 part is decoded leniently. Everything
// else (other encodings, charsets, unknown-charset errors) still goes through message.New.

// readEntity is message.Read with a lenient base64 body.
func readEntity(reader io.Reader) (*message.Entity, error) {
	buffered := bufio.NewReader(reader)
	header, err := textproto.ReadHeader(buffered)
	if err != nil {
		return nil, err
	}
	return newEntity(message.Header{Header: header}, buffered)
}

// isAdvisory is whether an entity came back readable with this error: its charset or transfer encoding has a label
// go-message does not know, and its body is then read as it stands.
func isAdvisory(err error) bool {
	return message.IsUnknownCharset(err) || message.IsUnknownEncoding(err)
}

// multipartParts is Entity.MultipartReader whose parts have lenient base64 bodies; nil when the entity is not
// multipart. A multipart entity's Body is its raw body (go-message applies no transfer encoding or charset to it).
func multipartParts(entity *message.Entity) message.MultipartReader {
	mediaType, params, err := entity.Header.ContentType()
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") || params["boundary"] == "" {
		return nil
	}
	return &lenientMultipart{reader: textproto.NewMultipartReader(entity.Body, params["boundary"])}
}

type lenientMultipart struct {
	reader *textproto.MultipartReader
}

func (m *lenientMultipart) NextPart() (*message.Entity, error) {
	part, err := m.reader.NextPart()
	if err != nil {
		return nil, err
	}
	return newEntity(message.Header{Header: part.Header}, unendedPart{part})
}

// unendedPart reads a part whose message ends inside it as a part that ends there. Programs leave out the closing
// boundary, and copies are cut short on the way: what did arrive is all there is to show. A message this package cut
// itself, at its size limit, is told apart by cappedReader.
type unendedPart struct {
	reader io.Reader
}

func (p unendedPart) Read(target []byte) (int, error) {
	read, err := p.reader.Read(target)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	return read, err
}

func (m *lenientMultipart) Close() error { return nil }

// newEntity is message.New, except that a non-multipart base64 body is decoded here with non-alphabet bytes
// skipped, and handed on with the transfer encoding removed so go-message does not decode it a second time.
func newEntity(header message.Header, body io.Reader) (*message.Entity, error) {
	mediaType, _, _ := header.ContentType()
	encoding := strings.ToLower(strings.TrimSpace(header.Get("Content-Transfer-Encoding")))
	if encoding != "base64" || strings.HasPrefix(mediaType, "multipart/") {
		return message.New(header, body)
	}
	decoded := header.Copy()
	decoded.Del("Content-Transfer-Encoding")
	return message.New(decoded, base64.NewDecoder(base64.StdEncoding, &base64Alphabet{reader: body}))
}

// base64Alphabet passes on only the base64 alphabet and padding, dropping line breaks and every other byte.
type base64Alphabet struct {
	reader io.Reader
}

func (r *base64Alphabet) Read(target []byte) (int, error) {
	for {
		read, err := r.reader.Read(target)
		kept := 0
		for _, b := range target[:read] {
			if isBase64Byte(b) {
				target[kept] = b
				kept++
			}
		}
		// A read that kept nothing but did not fail is not an end: read again rather than return 0, nil.
		if kept > 0 || err != nil {
			return kept, err
		}
	}
}

func isBase64Byte(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '+' || b == '/' || b == '='
}
