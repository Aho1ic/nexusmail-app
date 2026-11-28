package mail

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"path/filepath"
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
// On a part it cannot read past it returns what it listed so far with the error.
func ListAttachments(reader io.Reader) ([]AttachmentHeader, error) {
	var attachments []AttachmentHeader
	err := walkAttachments(reader, func(int) bool { return false }, func(hdr AttachmentHeader, _ []byte) bool {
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
// arriving truncated.
//
// want reports whether the body of the attachment about to be numbered index is
// needed; found receives each numbered attachment, with its bytes when wanted, and
// returns false to stop the walk.
func walkAttachments(reader io.Reader, want func(index int) bool, found func(hdr AttachmentHeader, data []byte) bool) error {
	capped := &cappedReader{reader: reader, remaining: maxParsedMessageBytes + 1}
	entity, err := message.Read(capped)
	if err != nil && !message.IsUnknownCharset(err) {
		return fmt.Errorf("create MIME reader: %w", err)
	}
	index := 0
	visit := func(header message.Header, body io.Reader) bool {
		isAttachment, hdr := inspectAttachment(header, index)
		if !isAttachment {
			return true
		}
		var data []byte
		var size int64
		var readErr error
		if want(index) {
			data, readErr = io.ReadAll(body)
			size = int64(len(data))
		} else {
			size, readErr = io.Copy(io.Discard, body)
		}
		if readErr != nil {
			return true
		}
		hdr.SizeBytes = size
		index++
		return found(hdr, data)
	}

	root := entity.MultipartReader()
	if root == nil {
		visit(entity.Header, entity.Body)
		return nil
	}
	readers := []message.MultipartReader{root}
	for len(readers) > 0 {
		part, err := readers[len(readers)-1].NextPart()
		if errors.Is(err, io.EOF) {
			readers = readers[:len(readers)-1]
			continue
		}
		if err != nil && !message.IsUnknownCharset(err) {
			if capped.capped {
				return nil
			}
			return fmt.Errorf("read MIME part: %w", err)
		}
		if inner := part.MultipartReader(); inner != nil {
			if len(readers) < maxParsedMIMEDepth {
				readers = append(readers, inner)
			}
			continue
		}
		if !visit(part.Header, part.Body) {
			return nil
		}
	}
	return nil
}

func inspectAttachment(h message.Header, index int) (bool, AttachmentHeader) {
	dispHeader := h.Get("Content-Disposition")
	typeHeader := h.Get("Content-Type")

	disposition, dispParams, _ := mime.ParseMediaType(dispHeader)
	contentType, typeParams, _ := mime.ParseMediaType(typeHeader)

	filename := ""
	if dispParams["filename"] != "" {
		filename = dispParams["filename"]
	} else if typeParams["name"] != "" {
		filename = typeParams["name"]
	}

	isAttachment := disposition == "attachment" || filename != ""

	contentID := strings.Trim(strings.TrimSpace(h.Get("Content-Id")), "<>")
	if !isAttachment && contentID != "" && disposition == "inline" {
		isAttachment = true
	}

	if !isAttachment {
		return false, AttachmentHeader{}
	}

	if filename != "" {
		filename = decodeHeader(filename)
		filename = filepath.Base(filename)
	} else {
		filename = fmt.Sprintf("attachment-%d", index+1)
	}

	if contentType == "" {
		contentType = "application/octet-stream"
	}

	return true, AttachmentHeader{
		Index:       index,
		Filename:    filename,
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
