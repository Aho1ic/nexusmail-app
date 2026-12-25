package imap

import (
	"context"
	"fmt"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// Reconciliation repairs what the append-only sync cannot see: flags changed in
// another client, and messages deleted or expunged elsewhere.

// reconcileMailbox brings local rows back in line with the provider for changes
// the append-only pass cannot observe: \Seen and \Flagged set in another client,
// and messages deleted or expunged elsewhere.
//
// The mailbox must already be selected by the caller, which also holds the
// command lock, so everything this does is charged to new-mail latency. It is
// driven from the UIDs stored locally: one chunked UID FETCH of flags over that
// list answers both questions at once, because a UID the provider no longer has
// is simply absent from the response. An absence is only a candidate, though: see
// confirmGone.
//
// The earlier shape asked the provider instead — UID SEARCH ALL plus a flag FETCH
// over everything it returned — which made the cost scale with the remote mailbox
// rather than with what the app holds. On a Gmail "All Mail" or a long-lived QQ
// inbox that is a six-figure UID list and a multi-megabyte flag response pulled
// under the foreground lock every five minutes, and new mail waited behind it.
func (s *Supervisor) reconcileMailbox(ctx context.Context, client *imapclient.Client, mailbox domain.Mailbox, selected *goimap.SelectData) error {
	if mailbox.Role == "drafts" {
		return s.reconcileDrafts(ctx, client, mailbox, selected)
	}
	if value, ok := s.lastReconcile.Load(mailbox.ID); ok {
		if last, valid := value.(time.Time); valid && time.Since(last) < reconcileIntervalFor(mailbox.Role) {
			return nil
		}
	}
	// A UIDVALIDITY change is handled inside syncMailbox (ResetMailbox + the
	// local mailbox.UIDValidity update on the same value-typed struct that
	// flows into this call), so by the time we reach here the validity has
	// already been equalised and there is nothing for an extra check to do.
	stored, err := s.repo.ListMailboxUIDs(ctx, mailbox.ID)
	if err != nil {
		return fmt.Errorf("list local uids: %w", err)
	}
	return s.reconcileMailboxWithUIDs(ctx, client, mailbox, selected, stored)
}

// reconcileMailboxWithUIDs is reconcileMailbox over an explicit snapshot of the
// local UIDs. Splitting it out keeps the snapshot visible as an input, because
// which UIDs were asked about is exactly what decides which ones may be deleted.
func (s *Supervisor) reconcileMailboxWithUIDs(ctx context.Context, client *imapclient.Client, mailbox domain.Mailbox, selected *goimap.SelectData, stored []uint32) error {
	if len(stored) == 0 {
		s.lastReconcile.Store(mailbox.ID, time.Now())
		return nil
	}
	defer observe("reconcile", mailbox.AccountID, "mailbox", mailbox.RemoteName, "local_uids", len(stored))()
	present, changed, err := s.reconcileFlags(ctx, client, mailbox, stored)
	if err != nil {
		return err
	}
	removed := 0
	gone, err := confirmGone(client, staleUIDs(stored, present))
	if err == nil {
		if removed, err = s.repo.DeleteMailboxUIDs(ctx, mailbox.ID, gone); err != nil {
			err = fmt.Errorf("drop expunged: %w", err)
		}
	}
	if err == nil {
		// Left alone after a failure, so the next pass asks again.
		s.lastReconcile.Store(mailbox.ID, time.Now())
	}
	if removed == 0 && changed == 0 {
		return err
	}
	// One aggregate event: a per-message burst would overrun the realtime hub's
	// buffer and disconnect the very client waiting for the correction.
	s.events.Publish(ports.Event{Type: "MESSAGE_UPDATED", Data: map[string]any{
		"bulk": true, "reconciled": changed, "removed": removed, "mailbox_id": mailbox.ID,
	}})
	return err
}

// confirmGone asks the server a second time about UIDs missing from its first answer
// and returns the ones missing from both. Servers do leave messages out of a FETCH
// that ends in OK, and removing one of those here is for good: the cursor is past it,
// so no later sync brings it back.
//
// The second question is a different command, so that whatever cut the first answer
// short is not simply repeated. A message carrying one of the
// ignored flags counts as missing.
func confirmGone(client *imapclient.Client, candidates []uint32, ignored ...goimap.Flag) ([]uint32, error) {
	var present []uint32
	for start := 0; start < len(candidates); start += reconcileFlagChunk {
		chunk := candidates[start:min(start+reconcileFlagChunk, len(candidates))]
		result, err := client.UIDSearch(&goimap.SearchCriteria{UID: []goimap.UIDSet{uidSetOf(chunk)}, NotFlag: ignored}, nil).Wait()
		if err != nil {
			return nil, fmt.Errorf("confirm expunged: %w", err)
		}
		for _, uid := range result.AllUIDs() {
			present = append(present, uint32(uid))
		}
	}
	return staleUIDs(candidates, present), nil
}

func uidSetOf(uids []uint32) goimap.UIDSet {
	var set goimap.UIDSet
	for _, uid := range uids {
		set.AddNum(goimap.UID(uid))
	}
	return set
}

// reconcileDrafts removes drafts whose copy in the provider's Drafts folder is gone:
// another device sent or deleted them, and a row left here could be sent once more.
//
// Only an untouched draft goes. One edited here since its last push, or one the
// outbox holds or has given up on, is the only copy of what the user wrote or of what
// became of it. DeleteSyncedDraft tests that again in the deleting statement.
//
// It runs after the import, so a copy another client replaced has already moved the
// row to the new UID. lastReconcile is not stored: a full pass then looks at this
// folder every time rather than every half hour, which costs one FETCH of the flags of
// a few drafts and keeps short the time in which a draft sent elsewhere can be sent
// again.
func (s *Supervisor) reconcileDrafts(ctx context.Context, client *imapclient.Client, mailbox domain.Mailbox, selected *goimap.SelectData) error {
	drafts, err := s.repo.ListDrafts(ctx, "draft")
	if err != nil {
		return fmt.Errorf("list local drafts: %w", err)
	}
	byUID := make(map[uint32]int64)
	var stored []uint32
	for _, draft := range drafts {
		if draft.RemoteSyncState != "synced" || draft.RemoteMailboxID == nil || *draft.RemoteMailboxID != mailbox.ID ||
			draft.RemoteUID == nil || draft.RemoteUIDValidity == nil || *draft.RemoteUIDValidity != mailbox.UIDValidity {
			continue
		}
		if selected.UIDNext != 0 && *draft.RemoteUID >= uint32(selected.UIDNext) {
			// The folder as this connection sees it does not reach the copy yet. QQ
			// serves such a view on a connection that has been open for long.
			continue
		}
		byUID[*draft.RemoteUID] = draft.ID
		stored = append(stored, *draft.RemoteUID)
	}
	if len(stored) == 0 {
		return nil
	}
	fetched, err := client.Fetch(uidSetOf(stored), &goimap.FetchOptions{UID: true, Flags: true}).Collect()
	if err != nil {
		return fmt.Errorf("fetch draft flags: %w", err)
	}
	present := make([]uint32, 0, len(fetched))
	for _, item := range fetched {
		// Without UIDPLUS a client can only flag the copy it sent or replaced.
		if !hasFlag(item.Flags, goimap.FlagDeleted) {
			present = append(present, uint32(item.UID))
		}
	}
	gone, err := confirmGone(client, staleUIDs(stored, present), goimap.FlagDeleted)
	if err != nil {
		return err
	}
	removed := 0
	for _, uid := range gone {
		deleted, err := s.repo.DeleteSyncedDraft(ctx, byUID[uid], mailbox.ID, mailbox.UIDValidity, uid)
		if err != nil {
			return fmt.Errorf("drop vanished draft: %w", err)
		}
		if deleted {
			removed++
		}
	}
	if removed > 0 {
		s.events.Publish(ports.Event{Type: "DRAFT_UPDATED", Data: map[string]any{
			"account_id": mailbox.AccountID, "remote": true, "removed": removed,
		}})
	}
	return nil
}

// staleUIDs returns the UIDs that were asked about and did not come back, which
// is the only safe definition of "expunged" here: anything that arrived after the
// caller's snapshot is simply not part of the pass and must be left alone.
//
// The result is deliberately not pre-sized from len(stored)-len(present). A
// provider is free to echo UIDs that were never in the request — some servers
// answer a chunked UID FETCH with the whole mailbox — which makes that difference
// negative and panics the calling body worker with "makeslice: cap out of range".
func staleUIDs(stored, present []uint32) []uint32 {
	seen := make(map[uint32]struct{}, len(present))
	for _, uid := range present {
		seen[uid] = struct{}{}
	}
	stale := make([]uint32, 0, len(stored))
	for _, uid := range stored {
		if _, ok := seen[uid]; !ok {
			stale = append(stale, uid)
		}
	}
	return stale
}

// reconcileFlags fetches the provider's flags for the UIDs held locally and
// writes back the ones that differ. It returns the UIDs the provider still has,
// which is what the caller uses to find the expunged ones.
//
// CHANGEDSINCE is deliberately not used. It would shrink the response, but a UID
// omitted because its flags did not change is indistinguishable from one that was
// expunged, and treating the first as the second deletes mail that still exists.
// The request is already bounded by the local row count, so the full answer is
// affordable.
func (s *Supervisor) reconcileFlags(ctx context.Context, client *imapclient.Client, mailbox domain.Mailbox, stored []uint32) ([]uint32, int, error) {
	present := make([]uint32, 0, len(stored))
	total := 0
	options := &goimap.FetchOptions{UID: true, Flags: true}
	for start := 0; start < len(stored); start += reconcileFlagChunk {
		end := min(start+reconcileFlagChunk, len(stored))
		chunk := stored[start:end]
		set := make([]goimap.UID, len(chunk))
		for index, uid := range chunk {
			set[index] = goimap.UID(uid)
		}
		fetched, err := client.Fetch(goimap.UIDSetNum(set...), options).Collect()
		if err != nil {
			return nil, total, fmt.Errorf("fetch flags: %w", err)
		}
		states := make([]ports.RemoteFlagState, 0, len(fetched))
		for _, item := range fetched {
			values := make([]string, len(item.Flags))
			for index, flag := range item.Flags {
				values[index] = string(flag)
			}
			present = append(present, uint32(item.UID))
			states = append(states, ports.RemoteFlagState{
				UID:       uint32(item.UID),
				IsRead:    hasFlag(item.Flags, goimap.FlagSeen),
				IsStarred: hasFlag(item.Flags, goimap.FlagFlagged),
				Flags:     values,
			})
		}
		changed, err := s.repo.ReconcileMailboxFlags(ctx, mailbox.ID, states)
		if err != nil {
			return nil, total, fmt.Errorf("apply flags: %w", err)
		}
		total += changed
	}
	return present, total, nil
}
