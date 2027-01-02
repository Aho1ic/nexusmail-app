package mail

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"strings"

	message "github.com/emersion/go-message"
	"nexusmail/internal/ports"
)

// AttachmentHeader holds metadata for one MIME attachment part.
type AttachmentHeader struct {
	Index       int    `json:"index"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	ContentID   string `json:"content_id,omitempty"`
}

// ListAttachments scans raw message bytes and returns metadata for all attachments.
// It respects maxParsedMessageBytes and maxParsedMIMEDepth limits.
//
// On a part it cannot read past it returns what it could list with the error.
func ListAttachments(reader io.Reader) ([]AttachmentHeader, error) {
	var attachments []AttachmentHeader
	err := walkAttachments(reader, nil, func(hdr AttachmentHeader, _ []byte) bool {
		attachments = append(attachments, hdr)
		return true
	})
	return attachments, err
}

// OpenAttachment finds and extracts the bytes of the attachment at targetIndex.
func OpenAttachment(reader io.Reader, targetIndex int) (AttachmentHeader, []byte, error) {
	if targetIndex < 0 {
		return AttachmentHeader{}, nil, ports.NotFoundf("attachment_not_found")
	}
	var (
		found AttachmentHeader
		body  []byte
		ok    bool
	)
	err := walkAttachments(reader, func(index int) bool { return index == targetIndex }, func(hdr AttachmentHeader, data []byte) bool {
		if hdr.Index != targetIndex {
			return true
		}
		found, body, ok = hdr, data, true
		return false
	})
	if ok {
		return found, body, nil
	}
	if err != nil {
		return AttachmentHeader{}, nil, err
	}
	return AttachmentHeader{}, nil, ports.NotFoundf("attachment_not_found")
}

// walkAttachments is the one traversal ListAttachments, OpenAttachment and
// AttachmentBodies share. A summary is listed once and downloaded later by index,
// so the three must number a message's attachments identically: when they did not
// — the list skipped a part it could not decode, the download counted it — every
// download behind that part served the file listed before it.
//
// An attachment is numbered only if its body decodes, which is the rule the stored
// summaries were always listed under; numbering a part that cannot be served would
// only move the error to whoever clicks it. Bodies are read whole: the attachment
// readers used to borrow maxParsedPartBytes, the ceiling on a text body part, and
// cut every attachment past 4 MiB without saying so. The message ceiling still
// bounds them, and a part the ceiling cuts short fails to decode rather than
// arriving truncated. A part the message itself ends in is served as far as it goes:
// most often only the closing boundary is missing, and there is nothing more to get.
//
// The numbers a message was listed under stay what they are: summaries are stored
// with the message, here and in the app's cache, and are not made again. A part that is
// an attachment only since names in any notation are read (listedBefore) is therefore
// numbered after all the others, wherever it stands. Counted in its place, it moved
// every number behind it, and a tap on the contract opened the picture before it.
//
// want reports whether the body of the attachment about to be numbered index is
// needed, and is nil when none is; found receives each numbered attachment, with its
// bytes when wanted, and returns false to stop the walk.
func walkAttachments(reader io.Reader, want func(index int) bool, found func(hdr AttachmentHeader, data []byte) bool) error {
	capped := &cappedReader{reader: reader, remaining: maxParsedMessageBytes + 1}
	entity, err := readEntity(capped)
	if err != nil && !isAdvisory(err) {
		return fmt.Errorf("create MIME reader: %w", err)
	}
	index := 0
	number := func(hdr AttachmentHeader, data []byte) bool {
		if hdr.Index = index; hdr.Filename == "" {
			hdr.Filename = fmt.Sprintf("attachment-%d", index+1)
		}
		index++
		return found(hdr, data)
	}
	type numberedLast struct {
		hdr  AttachmentHeader
		data []byte
	}
	var last []numberedLast
	visit := func(header message.Header, body io.Reader) bool {
		isAttachment, hdr := inspectAttachment(header)
		if !isAttachment {
			return true
		}
		inPlace := listedBefore(header)
		var data []byte
		var size int64
		var readErr error
		// One that is numbered last has no number yet to ask for.
		if want != nil && (!inPlace || want(index)) {
			data, readErr = io.ReadAll(body)
			size = int64(len(data))
		} else {
			size, readErr = io.Copy(io.Discard, body)
		}
		if readErr != nil || capped.capped {
			return true
		}
		hdr.SizeBytes = size
		if !inPlace {
			last = append(last, numberedLast{hdr, data})
			return true
		}
		return number(hdr, data)
	}

	root := multipartParts(entity)
	if root == nil {
		if visit(entity.Header, entity.Body) && len(last) > 0 {
			number(last[0].hdr, last[0].data)
		}
		return nil
	}
	readers := []message.MultipartReader{root}
	var walkErr error
	for len(readers) > 0 {
		part, err := readers[len(readers)-1].NextPart()
		if err != nil && !isAdvisory(err) {
			// The end of this multipart, or as far as it can be read; what stands around it goes on, as in parse.
			if walkErr == nil && !errors.Is(err, io.EOF) && !capped.capped {
				walkErr = fmt.Errorf("read MIME part: %w", err)
			}
			readers = readers[:len(readers)-1]
			continue
		}
		if inner := multipartParts(part); inner != nil {
			if len(readers) < maxParsedMIMEDepth {
				readers = append(readers, inner)
			}
			continue
		}
		if !visit(part.Header, part.Body) {
			return nil
		}
	}
	for _, one := range last {
		if !number(one.hdr, one.data) {
			return nil
		}
	}
	return walkErr
}

// listedBefore reports an attachment that was one already when only the standard
// library's reading of its headers counted. The rule never changes again: it is what
// the numbers in stored summaries go by.
func listedBefore(h message.Header) bool {
	disposition, params, _ := mime.ParseMediaType(h.Get("Content-Disposition"))
	_, typeParams, _ := mime.ParseMediaType(h.Get("Content-Type"))
	return disposition == "attachment" || params["filename"] != "" || typeParams["name"] != "" ||
		disposition == "inline" && strings.Trim(strings.TrimSpace(h.Get("Content-Id")), "<>") != ""
}

// inspectAttachment describes a part that is an attachment, without its number; the
// name is empty when it gives none.
func inspectAttachment(h message.Header) (bool, AttachmentHeader) {
	disposition, _, _ := mime.ParseMediaType(h.Get("Content-Disposition"))
	contentType, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
	filename := declaredFilename(h)

	isAttachment := disposition == "attachment" || filename != ""

	contentID := strings.Trim(strings.TrimSpace(h.Get("Content-Id")), "<>")
	if !isAttachment && contentID != "" && disposition == "inline" {
		isAttachment = true
	}

	if !isAttachment {
		return false, AttachmentHeader{}
	}

	if contentType == "" {
		contentType = "application/octet-stream"
	}

	return true, AttachmentHeader{
		Filename:    cleanFilename(filename),
		ContentType: contentType,
		ContentID:   contentID,
	}
}

// AttachmentBodies extracts the decoded body of every attachment, in the same order
// ListAttachments reports them: the nth body is the attachment ListAttachments
// numbers n.
//
// The order is the contract: the summary a client received came from
// ListAttachments, so the nth body here must be the nth header there, or a download
// would silently return a different file than the one the user clicked. Both run
// walkAttachments, and each call walks the message on its own rather than sharing
// state — a shared cursor would make two independent requests interfere.
//
// The total is bounded by maxParsedMessageBytes, so a message with many parts cannot
// make this allocate without limit.
func AttachmentBodies(reader io.Reader) ([][]byte, error) {
	var bodies [][]byte
	err := walkAttachments(reader, func(int) bool { return true }, func(_ AttachmentHeader, data []byte) bool {
		bodies = append(bodies, data)
		return true
	})
	return bodies, err
}
