package mobilebridge

import (
	"context"
	"sort"
	"strings"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// sentScanLimit bounds the fallback that reads envelopes when the server's header search finds nothing or fails: the
// newest UIDs of the Sent mailbox, where a message the app sent is.
const sentScanLimit = 200

// TrashSentCopy moves the copies of one sent message (by its Message-ID) from the account's Sent mailbox to its
// Trash, and returns how many it moved. Nothing is erased: the person can still take it back from the trash, as after
// deleting it in any other mail app. An account without a Sent mailbox, or with no copy there, moves nothing and
// succeeds. One without a Trash mailbox, or a server that cannot move by UID safely, fails, so the caller keeps its own
// record rather than believing the copy gone.
//
// Like the draft calls it dials its own connection and closes it, so the person's open session is not disturbed.
func TrashSentCopy(imapConfig *ConnectConfig, imapSecret string, messageID string, handle *CancelHandle) (int64, error) {
	if err := validateSubmissionConfig(imapConfig, imapSecret); err != nil {
		return 0, err
	}
	if !validSubmissionMessageID(messageID) {
		return 0, newError(CodeInvalidArgument, "invalid message id")
	}
	if _, err := submissionRoots(imapConfig.RootCAPEM); err != nil {
		return 0, err
	}
	ctx, cancel := draftContext(handle)
	defer cancel()
	moved, err := trashSentCopy(ctx, *imapConfig, imapSecret, messageID)
	if err != nil {
		return 0, draftError(err, ctx)
	}
	return int64(moved), nil
}

func trashSentCopy(ctx context.Context, config ConnectConfig, secret string, messageID string) (int, error) {
	config.StallSeconds = 30
	client, guard, err := dialIMAP(ctx, config, secret, nil)
	if err != nil {
		return 0, err
	}
	defer client.Close()
	guard.watch(ctx)
	defer guard.releaseWatch()
	listed, err := client.List("", "*", listAllOptions(client)).Collect()
	if err != nil {
		return 0, err
	}
	sent := roleMailbox(listed, goimap.MailboxAttrSent, "sent")
	if sent == "" {
		return 0, nil
	}
	trash := roleMailbox(listed, goimap.MailboxAttrTrash, "trash")
	if trash == "" {
		return 0, newError(CodeProtocol, "trash mailbox is not available")
	}
	if strings.EqualFold(trash, sent) {
		return 0, newError(CodeProtocol, "sent and trash are the same mailbox")
	}
	canMove := client.Caps().Has(goimap.CapMove)
	if !canMove && !client.Caps().Has(goimap.CapUIDPlus) {
		return 0, newError(CodeProtocol, "server does not support safe UID MOVE")
	}
	if _, err := client.Select(sent, nil).Wait(); err != nil {
		return 0, err
	}
	uids, err := sentCopies(client, messageID)
	if err != nil {
		return 0, err
	}
	if len(uids) == 0 {
		return 0, nil
	}
	if err := moveUIDs(ctx, client, goimap.UIDSetNum(uids...), trash, canMove); err != nil {
		return 0, err
	}
	return len(uids), nil
}

// sentCopies finds the messages in the selected mailbox whose Message-ID is exactly messageID. The server's header
// search narrows it down; every hit is confirmed against the envelope, because SEARCH HEADER matches substrings. A
// server whose search fails or finds nothing gets the newest sentScanLimit envelopes read instead: some providers
// answer HEADER searches poorly, and a message just sent is among the newest.
func sentCopies(client *imapclient.Client, messageID string) ([]goimap.UID, error) {
	var candidates []goimap.UID
	search, err := client.UIDSearch(&goimap.SearchCriteria{
		Header:  []goimap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: strings.Trim(messageID, "<>")}},
		NotFlag: []goimap.Flag{goimap.FlagDeleted},
	}, nil).Wait()
	if err == nil {
		candidates = search.AllUIDs()
	}
	if len(candidates) == 0 {
		all, err := client.UIDSearch(&goimap.SearchCriteria{NotFlag: []goimap.Flag{goimap.FlagDeleted}}, nil).Wait()
		if err != nil {
			return nil, err
		}
		candidates = all.AllUIDs()
		sort.Slice(candidates, func(i, j int) bool { return candidates[i] > candidates[j] })
		if len(candidates) > sentScanLimit {
			candidates = candidates[:sentScanLimit]
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	items, err := client.Fetch(goimap.UIDSetNum(candidates...), &goimap.FetchOptions{UID: true, Envelope: true}).Collect()
	if err != nil {
		return nil, err
	}
	var found []goimap.UID
	for _, item := range items {
		if item.Envelope != nil && item.UID != 0 && sameMessageID(item.Envelope.MessageID, messageID) {
			found = append(found, item.UID)
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i] < found[j] })
	return found, nil
}
