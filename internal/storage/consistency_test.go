//go:build sqlite_fts5

package storage

import (
	"context"
	"strings"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/repository/sqlite"
)

// TestFailedPutKeepsAFileItDidNotCreate pins the cleanup Put does after a failed
// index write to the file this call created. rename(2) replaces an existing target,
// so the old commit step reported "committed" for bytes that were already on disk
// and the cleanup then unlinked them: one cancelled request for an attachment that
// also backs an 'unknown' send deleted the copy the unknown result depends on.
func TestFailedPutKeepsAFileItDidNotCreate(t *testing.T) {
	store, repo := newTestStore(t, 1<<20)
	ctx := context.Background()
	account := seedAccount(t, repo)
	draft := seedDraft(t, repo, account.ID, "unknown")
	first, err := store.Put(ctx, strings.NewReader("invoice.pdf bytes"), "durable")
	if err != nil {
		t.Fatal(err)
	}
	attach(t, repo, draft.ID, first)

	// The same bytes again, on a request whose client has already gone away: the
	// copy succeeds and the index write fails on the cancelled context.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.Put(cancelled, strings.NewReader("invoice.pdf bytes"), "cache"); err == nil {
		t.Fatal("Put succeeded on a cancelled context, so the failure path under test was not reached")
	}
	if !blobFileExists(t, store, first) {
		t.Fatalf("the failed Put deleted the file of blob %d, which an 'unknown' draft still references", first.ID)
	}
}

// raceRepo injects work at the points where a blob pass has read the index but not
// yet finished acting on it. between fires between the two steps of dropping one
// blob, whichever order the pass takes them in: DeleteBlob is the second step of
// Remove (file first), the conditional deletes are the first step of their passes
// (row first).
type raceRepo struct {
	*sqlite.Store
	afterSnapshot func()
	between       func()
}

func (r *raceRepo) CachedBlobs(ctx context.Context) ([]domain.BlobObject, error) {
	blobs, err := r.Store.CachedBlobs(ctx)
	if hook := r.afterSnapshot; hook != nil {
		r.afterSnapshot = nil
		hook()
	}
	return blobs, err
}

func (r *raceRepo) fireBetween() {
	if hook := r.between; hook != nil {
		r.between = nil
		hook()
	}
}

func (r *raceRepo) DeleteBlob(ctx context.Context, id int64) error {
	r.fireBetween()
	return r.Store.DeleteBlob(ctx, id)
}

func (r *raceRepo) DeleteCachedBlob(ctx context.Context, id int64) (bool, error) {
	deleted, err := r.Store.DeleteCachedBlob(ctx, id)
	r.fireBetween()
	return deleted, err
}

func (r *raceRepo) DeleteUnreferencedBlob(ctx context.Context, id int64) (bool, error) {
	deleted, err := r.Store.DeleteUnreferencedBlob(ctx, id)
	r.fireBetween()
	return deleted, err
}

// TestEvictSparesABlobUpgradedToDurable is the stale-snapshot case. Evict lists the
// cache tier once and acts on it later; a draft that stores the same bytes in
// between upgrades the row to durable in place, and the pass then deleted the file
// a draft attachment points at while the row went on saying "durable".
func TestEvictSparesABlobUpgradedToDurable(t *testing.T) {
	plain, repo := newTestStore(t, 1<<20)
	ctx := context.Background()
	race := &raceRepo{Store: repo}
	// A budget everything cached is over, sharing plain's files and rows.
	store := &Store{root: plain.root, maxBytes: 4, repo: race}

	cached, err := plain.Put(ctx, strings.NewReader("shared attachment bytes"), "cache")
	if err != nil {
		t.Fatal(err)
	}
	account := seedAccount(t, repo)
	draft := seedDraft(t, repo, account.ID, "draft")
	race.afterSnapshot = func() {
		durable, err := plain.Put(ctx, strings.NewReader("shared attachment bytes"), "durable")
		if err != nil {
			t.Error(err)
			return
		}
		attach(t, repo, draft.ID, durable)
	}
	if err := store.Evict(ctx); err != nil {
		t.Fatalf("Evict: %v", err)
	}
	row, err := repo.GetBlob(ctx, cached.ID)
	if err != nil {
		t.Fatalf("the upgraded blob's row is gone: %v", err)
	}
	if row.Durability != "durable" {
		t.Fatalf("durability = %q, want durable", row.Durability)
	}
	if !blobFileExists(t, plain, cached) {
		t.Fatal("Evict deleted the file of a blob a draft attachment references")
	}
}

// concurrentPut starts a Put of content on store and gives it a moment to finish.
// A Put that is still blocked when the moment is up is left running; the caller
// collects it from the returned channel once the pass under test has completed.
func concurrentPut(t *testing.T, store *Store, content, durability string) <-chan domain.BlobObject {
	t.Helper()
	done := make(chan domain.BlobObject, 1)
	go func() {
		blob, err := store.Put(context.Background(), strings.NewReader(content), durability)
		if err != nil {
			t.Errorf("concurrent Put: %v", err)
		}
		done <- blob
	}()
	select {
	case blob := <-done:
		done <- blob
	case <-time.After(200 * time.Millisecond):
	}
	return done
}

// assertBlobIntact fails unless blob has both its row and its file.
func assertBlobIntact(t *testing.T, store *Store, repo *sqlite.Store, blob domain.BlobObject) {
	t.Helper()
	if blob.ID == 0 {
		t.Fatal("the concurrent Put returned no blob")
	}
	if _, err := repo.GetBlob(context.Background(), blob.ID); err != nil {
		t.Fatalf("the row of blob %d returned by the concurrent Put is gone: %v", blob.ID, err)
	}
	if !blobFileExists(t, store, blob) {
		t.Fatalf("the file of blob %d returned by the concurrent Put is gone", blob.ID)
	}
}

// TestEvictAndAConcurrentPutAgreeOnTheFile covers the gap between the two steps of
// dropping a blob, its row and its file. A Put of the same bytes that lands in the
// gap decides from a file or a row that is about to disappear, and returns a blob
// whose bytes or index entry the pass then removes.
func TestEvictAndAConcurrentPutAgreeOnTheFile(t *testing.T) {
	plain, repo := newTestStore(t, 1<<20)
	ctx := context.Background()
	race := &raceRepo{Store: repo}
	store := &Store{root: plain.root, maxBytes: 4, repo: race}

	if _, err := plain.Put(ctx, strings.NewReader("evicted while re-stored"), "cache"); err != nil {
		t.Fatal(err)
	}
	var put <-chan domain.BlobObject
	race.between = func() {
		put = concurrentPut(t, store, "evicted while re-stored", "durable")
	}
	if err := store.Evict(ctx); err != nil {
		t.Fatalf("Evict: %v", err)
	}
	if put == nil {
		t.Fatal("Evict never deleted the cached blob, so the race under test was not reached")
	}
	assertBlobIntact(t, plain, repo, <-put)
}

// TestReclaimOrphansAndAConcurrentPutAgreeOnTheFile is the same gap in the orphan
// sweep, which drops the row first: a Put that found the file still on disk indexed
// it as a new row, and the sweep then unlinked the file under it.
func TestReclaimOrphansAndAConcurrentPutAgreeOnTheFile(t *testing.T) {
	plain, repo := newTestStore(t, 1<<20)
	ctx := context.Background()
	race := &raceRepo{Store: repo}
	store := &Store{root: plain.root, maxBytes: 1 << 20, repo: race}

	putOld(t, plain, repo, "orphan stored again", "durable")
	var put <-chan domain.BlobObject
	race.between = func() {
		put = concurrentPut(t, store, "orphan stored again", "durable")
	}
	if err := store.ReclaimOrphans(ctx); err != nil {
		t.Fatalf("ReclaimOrphans: %v", err)
	}
	if put == nil {
		t.Fatal("the sweep never deleted the orphan, so the race under test was not reached")
	}
	assertBlobIntact(t, plain, repo, <-put)
}
