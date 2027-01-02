package message

import (
	"context"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

type RemoteMutator interface {
	SetFlags(context.Context, int64, *bool, *bool) error
	SetSeenBulk(context.Context, []int64) ([]int64, error)
	Archive(context.Context, int64) error
	MarkJunk(context.Context, int64) error
	MoveToTrash(context.Context, int64) error
	MoveToMailbox(ctx context.Context, messageID, mailboxID int64) error
}

// Relocation says where a patched message goes on the provider. At most one
// destination may be named; the zero value leaves the message where it is.
type Relocation struct {
	Archive bool
	Junk    bool
	Trash   bool
	// MailboxID moves the message into another folder of the same account.
	MailboxID *int64
}

func (r Relocation) count() int {
	n := 0
	for _, set := range []bool{r.Archive, r.Junk, r.Trash, r.MailboxID != nil} {
		if set {
			n++
		}
	}
	return n
}

// Store is the slice of persistence this service uses. It is declared here rather
// than taking ports.Repository so a test can stand up a fake with five methods.
type Store interface {
	ListMessages(context.Context, ports.MessageFilter) (ports.MessagePage, error)
	GetMessage(context.Context, int64) (domain.Message, []domain.Attachment, error)
	UpdateMessage(context.Context, int64, ports.MessagePatch) (domain.Message, error)
	UpdateMessages(context.Context, []int64, ports.MessagePatch) error
	UnreadMessageIDs(context.Context, ports.MessageFilter, int) ([]int64, error)
}

type Service struct {
	repo   Store
	remote RemoteMutator
	events ports.Publisher
}

func New(repo Store, remote RemoteMutator, events ports.Publisher) *Service {
	return &Service{repo: repo, remote: remote, events: events}
}

func (s *Service) List(ctx context.Context, filter ports.MessageFilter) (ports.MessagePage, error) {
	return s.repo.ListMessages(ctx, filter)
}

func (s *Service) Get(ctx context.Context, id int64) (domain.Message, []domain.Attachment, error) {
	return s.repo.GetMessage(ctx, id)
}

func (s *Service) Patch(ctx context.Context, id int64, patch ports.MessagePatch, move Relocation) (domain.Message, error) {
	if err := validatePatch(patch, move); err != nil {
		return domain.Message{}, err
	}
	message, err := s.apply(ctx, id, patch, move)
	if err == nil {
		s.events.Publish(ports.Event{Type: "MESSAGE_UPDATED", Data: map[string]any{"message_id": id}})
	}
	return message, err
}

// BatchLimit bounds the messages one PatchMany takes.
const BatchLimit = 500

// BatchFailure is a message a batch left as it was, and why.
type BatchFailure struct {
	ID  int64
	Err error
}

// PatchMany does to each message what Patch does to one, one after the other: they share their account's connection, so
// side by side they would only wait for each other. A message the provider refuses does not stop the rest. done names
// those that were changed, in the order they were asked for.
func (s *Service) PatchMany(ctx context.Context, ids []int64, patch ports.MessagePatch, move Relocation) (done []int64, failed []BatchFailure, err error) {
	if err := validatePatch(patch, move); err != nil {
		return nil, nil, err
	}
	if len(ids) == 0 || len(ids) > BatchLimit {
		return nil, nil, ports.Invalidf("ids must name 1 to %d messages", BatchLimit)
	}
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		err := ctx.Err()
		if err == nil {
			_, err = s.apply(ctx, id, patch, move)
		}
		if err != nil {
			failed = append(failed, BatchFailure{ID: id, Err: err})
			continue
		}
		done = append(done, id)
	}
	if len(done) > 0 {
		// One event for all of them, for MarkRead's reason.
		s.events.Publish(ports.Event{Type: "MESSAGE_UPDATED", Data: map[string]any{"bulk": true, "count": len(done)}})
	}
	return done, failed, nil
}

func validatePatch(patch ports.MessagePatch, move Relocation) error {
	moves := move.count()
	if patch.IsRead == nil && patch.IsStarred == nil && moves == 0 {
		// Classified so the transport answers 400 with this text. An unclassified
		// error would be reported as a redacted 500, telling a client that sent
		// {} nothing about what was wrong with the request.
		return ports.Invalidf("empty message patch")
	}
	if moves > 1 {
		// Each destination is a MOVE on the provider. Running two would file the
		// message in the first and then fail to find it for the second.
		return ports.Invalidf("archive, junk, trash and mailbox_id are mutually exclusive")
	}
	if move.MailboxID != nil && *move.MailboxID <= 0 {
		return ports.Invalidf("mailbox_id must be positive")
	}
	return nil
}

// apply changes one message, on the provider first. The caller has validated the patch and announces the change.
func (s *Service) apply(ctx context.Context, id int64, patch ports.MessagePatch, move Relocation) (domain.Message, error) {
	existing, _, err := s.repo.GetMessage(ctx, id)
	if err != nil {
		return domain.Message{}, err
	}
	// An outgoing row is the local copy of a sent message and has no
	// mailbox_messages mapping by design, so every remote mutator resolves its
	// location to ports.ErrNotFound and the transport answered 404 for an id whose
	// GET returns 200 — starring your own sent mail failed. There is nothing on the
	// provider to mutate for this row (the Sent copy the server keeps is a separate
	// message with its own UID), so the patch is purely local.
	outgoing := existing.Direction == "outgoing"
	if outgoing && (move.Trash || move.MailboxID != nil) {
		// Archive stays a quiet local no-op for these rows, as it always was. Trash
		// and move cannot: the client takes the row out of the list, and with no
		// provider copy to move it would be back on the next load, which reads as
		// a delete that did not happen.
		return domain.Message{}, ports.Invalidf("a local sent copy cannot be moved; move the copy in the Sent folder instead")
	}
	if s.remote != nil && !outgoing {
		if patch.IsRead != nil || patch.IsStarred != nil {
			if err := s.remote.SetFlags(ctx, id, patch.IsRead, patch.IsStarred); err != nil {
				return domain.Message{}, err
			}
		}
		var moveErr error
		switch {
		case move.Archive:
			moveErr = s.remote.Archive(ctx, id)
		case move.Junk:
			moveErr = s.remote.MarkJunk(ctx, id)
		case move.Trash:
			moveErr = s.remote.MoveToTrash(ctx, id)
		case move.MailboxID != nil:
			moveErr = s.remote.MoveToMailbox(ctx, id, *move.MailboxID)
		}
		if moveErr != nil {
			return domain.Message{}, moveErr
		}
	}
	return s.repo.UpdateMessage(ctx, id, patch)
}

// MarkReadResult reports how much of the view was marked read. Capped is true
// when the view held more unread mail than one call is allowed to touch, so the
// caller can tell the user another pass is needed.
type MarkReadResult struct {
	Updated int  `json:"updated"`
	Capped  bool `json:"capped"`
}

// markReadLimit bounds one bulk mark-read. A view can hold years of unread mail,
// and every message becomes an IMAP STORE against the provider, so the operation
// is capped and the caller is told when the cap was reached.
const markReadLimit = 2000

// MarkRead flags every unread message in a view as read. The provider is updated
// first, exactly as Patch does, and only the messages the provider accepted are
// written locally — a row that silently diverged from the server would otherwise
// look read here and unread in every other client.
func (s *Service) MarkRead(ctx context.Context, filter ports.MessageFilter) (MarkReadResult, error) {
	ids, err := s.repo.UnreadMessageIDs(ctx, filter, markReadLimit)
	if err != nil {
		return MarkReadResult{}, err
	}
	if len(ids) == 0 {
		return MarkReadResult{}, nil
	}
	updated := ids
	var remoteErr error
	if s.remote != nil {
		if updated, remoteErr = s.remote.SetSeenBulk(ctx, ids); len(updated) == 0 {
			return MarkReadResult{}, remoteErr
		}
	}
	value := true
	if err := s.repo.UpdateMessages(ctx, updated, ports.MessagePatch{IsRead: &value}); err != nil {
		return MarkReadResult{}, err
	}
	// One aggregate event, never one per message: the realtime hub drops a client
	// whose buffer fills, so a per-message burst would disconnect the very UI
	// waiting for the result.
	s.events.Publish(ports.Event{Type: "MESSAGE_UPDATED", Data: map[string]any{"bulk": true, "count": len(updated)}})
	return MarkReadResult{Updated: len(updated), Capped: len(ids) >= markReadLimit}, remoteErr
}
