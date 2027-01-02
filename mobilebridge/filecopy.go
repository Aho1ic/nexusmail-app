package mobilebridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	goimap "github.com/emersion/go-imap/v2"

	"nexusmail/internal/mail"
)

// copiedFlags are the marks a mail takes along into another mailbox.
var copiedFlags = []goimap.Flag{goimap.FlagSeen, goimap.FlagFlagged, goimap.FlagAnswered, goimap.FlagMDNSent}

// copyMark is the line on top of a mail that was put into this mailbox from another one of the person's. Every device that reads the
// mailbox sees it with the header, and so does not take the copy for the mail it was made from (mail.Header.Copied).
const copyMark = mail.CopyHeader + ": 1\r\n"

// slowestUpload is how many bytes a second a large mail is given time for, beside the time every command has. A line that stands still is
// given up much sooner (stallGuard).
const slowestUpload = 50_000

// largestTransfer is the time the largest mail there can be is given when its original is saved: nobody waits for a page to open, and how
// large it is is not known before it comes.
const largestTransfer = time.Duration(maxFetchBytes/slowestUpload) * time.Second

// The ends of AppendMessage.
const (
	copyTaken    = "ok"
	copyFull     = "full"
	copyTooBig   = "too_big"
	copyNoFolder = "no_folder"
	copyBusy     = "busy"
	copyRefused  = "refused"
	copyLost     = "lost"
)

// AppendMessage writes the mail in the file at path into a mailbox of this account that is there already, with its marks and the time it
// was received; 0 for a time nobody knows, and the mail's own then. The caller uses a session on which nothing was opened: some servers
// take nothing into a connection that has a mailbox open (see appendSubmissionSent).
//
// The answer is a fixed word, never the server's text: ok; full, too_big, no_folder and refused, which the same mail would meet again;
// busy, which passes; and lost when the line broke, after which the mail may be there or not.
func (s *Session) AppendMessage(mailbox, path, flagsJSON string, receivedMs int64, handle *CancelHandle) (string, error) {
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return "", newError(CodeInvalidArgument, "the source must be a clean absolute path")
	}
	if mailbox == "" || receivedMs < 0 || receivedMs > math.MaxInt64/int64(time.Millisecond) {
		return "", newError(CodeInvalidArgument, "a mailbox and a time of receipt are required")
	}
	var names []string
	if err := json.Unmarshal([]byte(flagsJSON), &names); err != nil {
		return "", newError(CodeInvalidArgument, "flags must be a JSON array")
	}
	flags := make([]goimap.Flag, 0, len(names))
	for _, name := range names {
		if !slices.Contains(copiedFlags, goimap.Flag(name)) {
			return "", newError(CodeInvalidArgument, "this mark is not copied")
		}
		flags = append(flags, goimap.Flag(name))
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return "", newError(CodeInvalidArgument, "the source cannot be read")
	}
	if info.Size() > maxFetchBytes {
		return copyTooBig, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", newError(CodeInternal, "the source cannot be read")
	}
	header := mail.ParseHeader(headerOf(raw))
	if !header.Copied {
		raw = append([]byte(copyMark), raw...)
	}
	received := time.UnixMilli(receivedMs)
	if receivedMs == 0 {
		// The zero time, if there is none at all: the server then files it under now.
		received = header.Date
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return "", err
	}
	ctx, cancel := s.operationContextFor(handle, time.Duration(len(raw)/slowestUpload)*time.Second)
	defer cancel()
	if limit, ok := s.client.Caps().AppendLimit(); ok && limit != nil && uint64(len(raw)) > uint64(*limit) {
		return copyTooBig, nil
	}
	if !s.takesCopies[mailbox] {
		listed, err := s.client.List("", "*", listAllOptions(s.client)).Collect()
		if err != nil {
			return "", classify(err, ctx)
		}
		if !listsSelectable(listed, mailbox) {
			return copyNoFolder, nil
		}
		if s.takesCopies == nil {
			s.takesCopies = map[string]bool{}
		}
		s.takesCopies[mailbox] = true
	}
	end := s.appendCopy(mailbox, raw, flags, received)
	if end == copyRefused && slices.Contains(flags, goimap.FlagMDNSent) {
		// Some servers take no mark but their own, and say so in no way that could be told from another refusal.
		end = s.appendCopy(mailbox, raw, slices.DeleteFunc(slices.Clone(flags), func(flag goimap.Flag) bool { return flag == goimap.FlagMDNSent }), received)
	}
	if end == copyNoFolder {
		delete(s.takesCopies, mailbox)
	}
	return end, nil
}

// appendCopy is one APPEND. The caller holds s.mu.
func (s *Session) appendCopy(mailbox string, raw []byte, flags []goimap.Flag, received time.Time) string {
	command := s.client.Append(mailbox, int64(len(raw)), &goimap.AppendOptions{Flags: flags, Time: received})
	_, writeErr := command.Write(raw)
	closeErr := command.Close()
	// Asked for also when nothing could be written: a server may refuse before it has taken the mail.
	_, err := command.Wait()
	if refusalToken(err) != "" {
		return copyRefusal(err)
	}
	if writeErr != nil || closeErr != nil || err != nil {
		return copyLost
	}
	return copyTaken
}

// copyRefusal is what a NO or a BAD to an APPEND means for the mail and for those after it.
func copyRefusal(err error) string {
	var status *goimap.Error
	if !errors.As(err, &status) {
		return copyRefused
	}
	text := strings.ToLower(status.Text)
	switch {
	case status.Code == goimap.ResponseCodeOverQuota, strings.Contains(text, "over quota"), strings.Contains(text, "quota exceeded"):
		return copyFull
	case status.Code == goimap.ResponseCodeTooBig:
		return copyTooBig
	case status.Code == goimap.ResponseCodeTryCreate, status.Code == goimap.ResponseCodeNonExistent:
		return copyNoFolder
	case !isRefusedCommand(err):
		return copyBusy
	}
	return copyRefused
}

// headerOf is the mail up to its first empty line.
func headerOf(raw []byte) []byte {
	for _, end := range []string{"\r\n\r\n", "\n\n"} {
		if at := bytes.Index(raw, []byte(end)); at >= 0 {
			return raw[:at+len(end)]
		}
	}
	return raw
}
