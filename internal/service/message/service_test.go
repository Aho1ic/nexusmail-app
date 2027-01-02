package message

import (
	"context"
	"errors"
	"slices"
	"testing"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

type fakeStore struct {
	page        ports.MessagePage
	listErr     error
	message     domain.Message
	attachments []domain.Attachment
	getErr      error

	patched    ports.MessagePatch
	patchedID  int64
	patchErr   error
	bulkIDs    []int64
	bulkErr    error
	unread     []int64
	unreadErr  error
	unreadArgs struct {
		filter ports.MessageFilter
		limit  int
	}
}

func (f *fakeStore) ListMessages(_ context.Context, filter ports.MessageFilter) (ports.MessagePage, error) {
	f.unreadArgs.filter = filter
	return f.page, f.listErr
}
func (f *fakeStore) GetMessage(context.Context, int64) (domain.Message, []domain.Attachment, error) {
	return f.message, f.attachments, f.getErr
}
func (f *fakeStore) UpdateMessage(_ context.Context, id int64, patch ports.MessagePatch) (domain.Message, error) {
	f.patchedID, f.patched = id, patch
	return f.message, f.patchErr
}
func (f *fakeStore) UpdateMessages(_ context.Context, ids []int64, _ ports.MessagePatch) error {
	f.bulkIDs = ids
	return f.bulkErr
}
func (f *fakeStore) UnreadMessageIDs(_ context.Context, filter ports.MessageFilter, limit int) ([]int64, error) {
	f.unreadArgs.filter, f.unreadArgs.limit = filter, limit
	return f.unread, f.unreadErr
}

type fakeRemote struct {
	flagCalls   int
	flagID      int64
	flagRead    *bool
	flagStarred *bool
	flagErr     error

	archiveCalls int
	archiveErr   error
	trashCalls   []int64
	moveCalls    [][2]int64

	bulkIn   []int64
	bulkOut  []int64
	bulkErr  error
	bulkSeen bool
}

func (f *fakeRemote) SetFlags(_ context.Context, id int64, read, starred *bool) error {
	f.flagCalls++
	f.flagID, f.flagRead, f.flagStarred = id, read, starred
	return f.flagErr
}
func (f *fakeRemote) SetSeenBulk(_ context.Context, ids []int64) ([]int64, error) {
	f.bulkSeen = true
	f.bulkIn = ids
	return f.bulkOut, f.bulkErr
}
func (f *fakeRemote) MoveToTrash(_ context.Context, id int64) error {
	f.trashCalls = append(f.trashCalls, id)
	return f.archiveErr
}
func (f *fakeRemote) MoveToMailbox(_ context.Context, id, mailboxID int64) error {
	f.moveCalls = append(f.moveCalls, [2]int64{id, mailboxID})
	return f.archiveErr
}
func (f *fakeRemote) Archive(context.Context, int64) error {
	f.archiveCalls++
	return f.archiveErr
}
func (f *fakeRemote) MarkJunk(context.Context, int64) error {
	return f.archiveErr
}

type recorder struct{ events []ports.Event }

func (r *recorder) Publish(event ports.Event) { r.events = append(r.events, event) }

func ptr[T any](value T) *T { return &value }

func TestListAndGetPassThrough(t *testing.T) {
	store := &fakeStore{
		page:        ports.MessagePage{Items: []domain.Message{{ID: 7}}, UnreadTotal: 3},
		message:     domain.Message{ID: 7, Subject: "hi"},
		attachments: []domain.Attachment{{ID: 1}},
	}
	service := New(store, nil, &recorder{})

	page, err := service.List(context.Background(), ports.MessageFilter{Folder: "inbox", Limit: 40})
	if err != nil || page.UnreadTotal != 3 || len(page.Items) != 1 {
		t.Fatalf("List = %+v, %v", page, err)
	}
	if store.unreadArgs.filter.Folder != "inbox" {
		t.Fatalf("filter not forwarded: %+v", store.unreadArgs.filter)
	}

	message, attachments, err := service.Get(context.Background(), 7)
	if err != nil || message.Subject != "hi" || len(attachments) != 1 {
		t.Fatalf("Get = %+v, %+v, %v", message, attachments, err)
	}
}

func TestListPropagatesError(t *testing.T) {
	want := errors.New("boom")
	service := New(&fakeStore{listErr: want}, nil, &recorder{})
	if _, err := service.List(context.Background(), ports.MessageFilter{}); !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

func TestPatchRejectsEmptyPatch(t *testing.T) {
	store := &fakeStore{}
	remote := &fakeRemote{}
	events := &recorder{}
	service := New(store, remote, events)

	_, err := service.Patch(context.Background(), 1, ports.MessagePatch{}, Relocation{})
	if !errors.Is(err, ports.ErrInvalidInput) {
		t.Fatalf("err = %v, want ErrInvalidInput", err)
	}
	// An empty patch must not reach the provider or the database at all.
	if remote.flagCalls != 0 || remote.archiveCalls != 0 || store.patchedID != 0 || len(events.events) != 0 {
		t.Fatalf("empty patch had side effects: remote=%+v store=%d events=%d", remote, store.patchedID, len(events.events))
	}
}

// The provider is the source of truth, so a flag it rejected must not be written
// locally: the row would read as changed here and unchanged everywhere else.
func TestPatchDoesNotWriteLocallyWhenRemoteFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		remote *fakeRemote
		patch  ports.MessagePatch
		arch   bool
	}{
		{"flags", &fakeRemote{flagErr: errors.New("STORE rejected")}, ports.MessagePatch{IsRead: ptr(true)}, false},
		{"archive", &fakeRemote{archiveErr: errors.New("no archive folder")}, ports.MessagePatch{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{}
			events := &recorder{}
			service := New(store, tc.remote, events)
			if _, err := service.Patch(context.Background(), 9, tc.patch, Relocation{Archive: tc.arch}); err == nil {
				t.Fatal("expected the remote failure to surface")
			}
			if store.patchedID != 0 {
				t.Fatal("local row was updated after the provider refused")
			}
			if len(events.events) != 0 {
				t.Fatal("an event was published for a change that did not happen")
			}
		})
	}
}

func TestPatchAppliesFlagsThenArchiveThenPublishes(t *testing.T) {
	store := &fakeStore{message: domain.Message{ID: 9, IsRead: true}}
	remote := &fakeRemote{}
	events := &recorder{}
	service := New(store, remote, events)

	got, err := service.Patch(context.Background(), 9, ports.MessagePatch{IsRead: ptr(true), IsStarred: ptr(false)}, Relocation{Archive: true})
	if err != nil || got.ID != 9 {
		t.Fatalf("Patch = %+v, %v", got, err)
	}
	if remote.flagCalls != 1 || remote.flagID != 9 || *remote.flagRead != true || *remote.flagStarred != false {
		t.Fatalf("SetFlags not called with the patch: %+v", remote)
	}
	if remote.archiveCalls != 1 {
		t.Fatalf("Archive calls = %d, want 1", remote.archiveCalls)
	}
	if store.patchedID != 9 || store.patched.IsRead == nil {
		t.Fatalf("store patch = %d, %+v", store.patchedID, store.patched)
	}
	if len(events.events) != 1 || events.events[0].Type != "MESSAGE_UPDATED" {
		t.Fatalf("events = %+v", events.events)
	}
}

// Archive alone must not send a STORE: there are no flags to set, and QQ answers
// an empty STORE with an error.
func TestPatchArchiveOnlySkipsSetFlags(t *testing.T) {
	remote := &fakeRemote{}
	service := New(&fakeStore{}, remote, &recorder{})
	if _, err := service.Patch(context.Background(), 4, ports.MessagePatch{}, Relocation{Archive: true}); err != nil {
		t.Fatal(err)
	}
	if remote.flagCalls != 0 {
		t.Fatalf("SetFlags called %d times for an archive-only patch", remote.flagCalls)
	}
}

// A nil remote is the offline-account path: the local write still has to happen.
func TestPatchWithoutRemoteStillWritesLocally(t *testing.T) {
	store := &fakeStore{message: domain.Message{ID: 3}}
	events := &recorder{}
	service := New(store, nil, events)
	if _, err := service.Patch(context.Background(), 3, ports.MessagePatch{IsStarred: ptr(true)}, Relocation{}); err != nil {
		t.Fatal(err)
	}
	if store.patchedID != 3 || len(events.events) != 1 {
		t.Fatalf("store=%d events=%d", store.patchedID, len(events.events))
	}
}

// A locally created Sent row has no mailbox_messages mapping, so every remote
// mutator would resolve it to not-found and the transport would answer 404 for an
// id whose GET returns 200. The patch is local only.
func TestPatchSkipsTheProviderForOutgoingMail(t *testing.T) {
	store := &fakeStore{message: domain.Message{ID: 12, Direction: "outgoing"}}
	remote := &fakeRemote{}
	events := &recorder{}
	service := New(store, remote, events)

	if _, err := service.Patch(context.Background(), 12, ports.MessagePatch{IsStarred: ptr(true)}, Relocation{}); err != nil {
		t.Fatal(err)
	}
	if remote.flagCalls != 0 || remote.archiveCalls != 0 {
		t.Fatalf("provider touched for a sent message: flags=%d archive=%d", remote.flagCalls, remote.archiveCalls)
	}
	if store.patchedID != 12 || len(events.events) != 1 {
		t.Fatalf("store=%d events=%d", store.patchedID, len(events.events))
	}
}

// The direction is read from the row, so a message that is genuinely gone still
// fails here rather than being patched blind.
func TestPatchPropagatesAMissingMessage(t *testing.T) {
	store := &fakeStore{getErr: ports.NotFoundf("no such message")}
	remote := &fakeRemote{}
	service := New(store, remote, &recorder{})
	if _, err := service.Patch(context.Background(), 1, ports.MessagePatch{IsRead: ptr(true)}, Relocation{}); !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if remote.flagCalls != 0 {
		t.Fatal("called the provider for a message that does not exist")
	}
}

func TestPatchDoesNotPublishWhenTheWriteFails(t *testing.T) {
	events := &recorder{}
	service := New(&fakeStore{patchErr: errors.New("busy")}, nil, events)
	if _, err := service.Patch(context.Background(), 1, ports.MessagePatch{IsRead: ptr(true)}, Relocation{}); err == nil {
		t.Fatal("expected the write error to surface")
	}
	if len(events.events) != 0 {
		t.Fatalf("published %d events for a failed write", len(events.events))
	}
}

func TestMarkReadNoUnreadIsANoOp(t *testing.T) {
	store := &fakeStore{}
	remote := &fakeRemote{}
	events := &recorder{}
	service := New(store, remote, events)

	result, err := service.MarkRead(context.Background(), ports.MessageFilter{Folder: "inbox"})
	if err != nil || result.Updated != 0 || result.Capped {
		t.Fatalf("MarkRead = %+v, %v", result, err)
	}
	if remote.bulkSeen || store.bulkIDs != nil || len(events.events) != 0 {
		t.Fatal("an empty view still touched the provider, the store or the hub")
	}
}

// Only the ids the provider accepted may be written locally, so a partial
// acceptance reports what actually changed rather than what was attempted.
func TestMarkReadWritesOnlyTheAcceptedIDs(t *testing.T) {
	store := &fakeStore{unread: []int64{1, 2, 3}}
	remote := &fakeRemote{bulkOut: []int64{1, 3}, bulkErr: errors.New("account 2 offline")}
	events := &recorder{}
	service := New(store, remote, events)

	result, err := service.MarkRead(context.Background(), ports.MessageFilter{})
	if err == nil {
		t.Fatal("a partial failure must still surface the provider error")
	}
	if result.Updated != 2 {
		t.Fatalf("Updated = %d, want 2", result.Updated)
	}
	if len(store.bulkIDs) != 2 || store.bulkIDs[0] != 1 || store.bulkIDs[1] != 3 {
		t.Fatalf("wrote %v, want [1 3]", store.bulkIDs)
	}
}

func TestMarkReadTotalRemoteFailureWritesNothing(t *testing.T) {
	store := &fakeStore{unread: []int64{1, 2}}
	remote := &fakeRemote{bulkOut: nil, bulkErr: errors.New("all accounts offline")}
	events := &recorder{}
	service := New(store, remote, events)

	result, err := service.MarkRead(context.Background(), ports.MessageFilter{})
	if err == nil || result.Updated != 0 {
		t.Fatalf("MarkRead = %+v, %v", result, err)
	}
	if store.bulkIDs != nil || len(events.events) != 0 {
		t.Fatal("nothing was accepted yet rows were written")
	}
}

// One aggregate event, never one per message: the hub drops a client whose
// buffer fills, so a per-message burst would disconnect the UI awaiting the result.
func TestMarkReadPublishesOneAggregateEvent(t *testing.T) {
	store := &fakeStore{unread: []int64{1, 2, 3, 4}}
	events := &recorder{}
	service := New(store, nil, events)

	result, err := service.MarkRead(context.Background(), ports.MessageFilter{})
	if err != nil || result.Updated != 4 {
		t.Fatalf("MarkRead = %+v, %v", result, err)
	}
	if len(events.events) != 1 {
		t.Fatalf("published %d events, want exactly 1", len(events.events))
	}
	data, ok := events.events[0].Data.(map[string]any)
	if !ok || data["bulk"] != true || data["count"] != 4 {
		t.Fatalf("event data = %+v", events.events[0].Data)
	}
}

func TestMarkReadReportsCappedAtTheLimit(t *testing.T) {
	ids := make([]int64, markReadLimit)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	store := &fakeStore{unread: ids}
	service := New(store, nil, &recorder{})

	result, err := service.MarkRead(context.Background(), ports.MessageFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Capped || result.Updated != markReadLimit {
		t.Fatalf("MarkRead = %+v, want capped with %d updated", result, markReadLimit)
	}
	if store.unreadArgs.limit != markReadLimit {
		t.Fatalf("limit passed to the store = %d, want %d", store.unreadArgs.limit, markReadLimit)
	}
}

func TestMarkReadOneShortOfTheLimitIsNotCapped(t *testing.T) {
	ids := make([]int64, markReadLimit-1)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	service := New(&fakeStore{unread: ids}, nil, &recorder{})
	result, err := service.MarkRead(context.Background(), ports.MessageFilter{})
	if err != nil || result.Capped {
		t.Fatalf("MarkRead = %+v, %v", result, err)
	}
}

func TestMarkReadSurfacesStoreErrors(t *testing.T) {
	t.Run("lookup", func(t *testing.T) {
		service := New(&fakeStore{unreadErr: errors.New("query failed")}, nil, &recorder{})
		if _, err := service.MarkRead(context.Background(), ports.MessageFilter{}); err == nil {
			t.Fatal("expected the lookup error")
		}
	})
	t.Run("write", func(t *testing.T) {
		events := &recorder{}
		service := New(&fakeStore{unread: []int64{1}, bulkErr: errors.New("busy")}, nil, events)
		result, err := service.MarkRead(context.Background(), ports.MessageFilter{})
		if err == nil || result.Updated != 0 {
			t.Fatalf("MarkRead = %+v, %v", result, err)
		}
		if len(events.events) != 0 {
			t.Fatal("published an event for a failed write")
		}
	})
}

// The view the button acts on must be the view the list shows, filter for filter.
func TestMarkReadForwardsTheWholeFilter(t *testing.T) {
	store := &fakeStore{}
	service := New(store, nil, &recorder{})
	filter := ports.MessageFilter{AccountID: ptr(int64(4)), MailboxID: ptr(int64(9)), Folder: "inbox", Query: "invoice"}
	if _, err := service.MarkRead(context.Background(), filter); err != nil {
		t.Fatal(err)
	}
	got := store.unreadArgs.filter
	if *got.AccountID != 4 || *got.MailboxID != 9 || got.Folder != "inbox" || got.Query != "invoice" {
		t.Fatalf("filter = %+v", got)
	}
}

// Trash and move go to their own provider calls and never through Archive, and
// the local write and event follow only once the provider accepted the move.
func TestPatchRoutesTrashAndMoveToTheirProviderCalls(t *testing.T) {
	remote := &fakeRemote{}
	events := &recorder{}
	service := New(&fakeStore{message: domain.Message{ID: 5}}, remote, events)
	if _, err := service.Patch(context.Background(), 5, ports.MessagePatch{}, Relocation{Trash: true}); err != nil {
		t.Fatal(err)
	}
	target := int64(42)
	if _, err := service.Patch(context.Background(), 5, ports.MessagePatch{}, Relocation{MailboxID: &target}); err != nil {
		t.Fatal(err)
	}
	if len(remote.trashCalls) != 1 || remote.trashCalls[0] != 5 {
		t.Fatalf("trash calls = %v", remote.trashCalls)
	}
	if len(remote.moveCalls) != 1 || remote.moveCalls[0] != [2]int64{5, 42} {
		t.Fatalf("move calls = %v", remote.moveCalls)
	}
	if remote.archiveCalls != 0 || remote.flagCalls != 0 {
		t.Fatalf("archive=%d flags=%d, want neither", remote.archiveCalls, remote.flagCalls)
	}
	if len(events.events) != 2 {
		t.Fatalf("events = %d, want 2", len(events.events))
	}
}

func TestPatchRejectsTwoDestinations(t *testing.T) {
	remote := &fakeRemote{}
	store := &fakeStore{}
	service := New(store, remote, &recorder{})
	target := int64(3)
	for _, move := range []Relocation{
		{Archive: true, Trash: true},
		{Junk: true, MailboxID: &target},
	} {
		if _, err := service.Patch(context.Background(), 1, ports.MessagePatch{}, move); !errors.Is(err, ports.ErrInvalidInput) {
			t.Fatalf("%+v: err = %v, want ErrInvalidInput", move, err)
		}
	}
	zero := int64(0)
	if _, err := service.Patch(context.Background(), 1, ports.MessagePatch{}, Relocation{MailboxID: &zero}); !errors.Is(err, ports.ErrInvalidInput) {
		t.Fatalf("mailbox_id 0: err = %v, want ErrInvalidInput", err)
	}
	if remote.archiveCalls != 0 || len(remote.trashCalls) != 0 || len(remote.moveCalls) != 0 || store.patchedID != 0 {
		t.Fatal("a rejected patch reached the provider or the store")
	}
}

// A local sent copy has nothing on the provider to move, so trashing it would
// only hide it until the next load. It is refused instead of faked.
func TestPatchRefusesToTrashALocalSentCopy(t *testing.T) {
	remote := &fakeRemote{}
	store := &fakeStore{message: domain.Message{ID: 8, Direction: "outgoing"}}
	service := New(store, remote, &recorder{})
	if _, err := service.Patch(context.Background(), 8, ports.MessagePatch{}, Relocation{Trash: true}); !errors.Is(err, ports.ErrInvalidInput) {
		t.Fatalf("err = %v, want ErrInvalidInput", err)
	}
	if len(remote.trashCalls) != 0 || store.patchedID != 0 {
		t.Fatal("refused trash had side effects")
	}
}

// stubborn refuses to archive some messages and answers for the rest.
type stubborn struct {
	fakeRemote
	refuses  map[int64]error
	archived []int64
}

func (s *stubborn) Archive(_ context.Context, id int64) error {
	if err := s.refuses[id]; err != nil {
		return err
	}
	s.archived = append(s.archived, id)
	return nil
}

// One message the provider refuses is no reason to leave the others where they are, and the caller learns which it was.
func TestPatchManyGoesOnPastARefusal(t *testing.T) {
	refused := ports.Unavailablef("no")
	remote := &stubborn{refuses: map[int64]error{5: refused}}
	events := &recorder{}
	done, failed, err := New(&fakeStore{}, remote, events).PatchMany(context.Background(), []int64{4, 5, 6, 4}, ports.MessagePatch{}, Relocation{Archive: true})
	if err != nil || !slices.Equal(done, []int64{4, 6}) || !slices.Equal(remote.archived, []int64{4, 6}) {
		t.Fatalf("done = %v (%v), the provider was asked for %v", done, err, remote.archived)
	}
	if len(failed) != 1 || failed[0].ID != 5 || !errors.Is(failed[0].Err, refused) {
		t.Fatalf("failed = %+v", failed)
	}
	if len(events.events) != 1 || events.events[0].Data.(map[string]any)["count"] != 2 {
		t.Fatalf("events = %+v, want one for both", events.events)
	}
}

func TestPatchManyStopsAskingWhenItsTimeIsUp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	remote, events := &stubborn{}, &recorder{}
	done, failed, err := New(&fakeStore{}, remote, events).PatchMany(ctx, []int64{1, 2}, ports.MessagePatch{}, Relocation{Archive: true})
	if err != nil || len(done) != 0 || len(failed) != 2 || len(remote.archived) != 0 || len(events.events) != 0 {
		t.Fatalf("done = %v, failed = %v, asked for %v, %d events (%v)", done, failed, remote.archived, len(events.events), err)
	}
}

func TestPatchManyRefusesWhatItCannotMean(t *testing.T) {
	service := New(&fakeStore{}, &stubborn{}, &recorder{})
	many := make([]int64, BatchLimit+1)
	for name, call := range map[string]func() error{
		"nothing to do": func() error {
			_, _, err := service.PatchMany(context.Background(), []int64{1}, ports.MessagePatch{}, Relocation{})
			return err
		},
		"two places": func() error {
			_, _, err := service.PatchMany(context.Background(), []int64{1}, ports.MessagePatch{}, Relocation{Archive: true, Trash: true})
			return err
		},
		"no message": func() error {
			_, _, err := service.PatchMany(context.Background(), nil, ports.MessagePatch{}, Relocation{Archive: true})
			return err
		},
		"too many": func() error {
			_, _, err := service.PatchMany(context.Background(), many, ports.MessagePatch{}, Relocation{Archive: true})
			return err
		},
	} {
		if err := call(); !errors.Is(err, ports.ErrInvalidInput) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
