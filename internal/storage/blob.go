package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

type Store struct {
	root     string
	maxBytes int64
	repo     blobRepo
	// mu orders the two-step transitions that keep a row and its file in agreement:
	// Put's "is the file there? then index it" against every deleter's "drop the row,
	// unlink the file" (or the reverse, for Remove). Without it a Put of the same
	// bytes that landed between a deleter's two steps decided from a file or a row
	// that was about to disappear, and returned a blob whose bytes or index entry the
	// deleter then removed. The bytes are copied and hashed outside it.
	mu sync.Mutex
}

// blobRepo is ports.BlobRepo plus the orphan query only this package needs, so
// the reclamation pass does not widen the port every consumer of it sees.
type blobRepo interface {
	ports.BlobRepo
	UnreferencedDurableBlobs(ctx context.Context, createdBefore int64, limit int) ([]domain.BlobObject, error)
	DeleteUnreferencedBlob(ctx context.Context, id int64) (bool, error)
}

// cachedBlobDeleter is the conditional delete eviction needs: drop the row only if
// it is still in the cache tier, and say whether it did. It is optional so a
// repository that has not grown it keeps working with the older, unconditional
// eviction order.
type cachedBlobDeleter interface {
	DeleteCachedBlob(ctx context.Context, id int64) (bool, error)
}

func New(root string, maxBytes int64, repo blobRepo) (*Store, error) {
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, fmt.Errorf("create blob directory: %w", err)
	}
	return &Store{root: root, maxBytes: maxBytes, repo: repo}, nil
}

func (s *Store) Put(ctx context.Context, reader io.Reader, durability string) (domain.BlobObject, error) {
	if durability != "cache" && durability != "durable" {
		return domain.BlobObject{}, ports.Invalidf("invalid blob durability")
	}
	temp, err := os.CreateTemp(s.root, ".upload-*")
	if err != nil {
		return domain.BlobObject{}, fmt.Errorf("create blob temp file: %w", err)
	}
	tempName := temp.Name()
	defer func() { _ = os.Remove(tempName) }()
	hasher := sha256.New()
	size, copyErr := io.Copy(io.MultiWriter(temp, hasher), reader)
	closeErr := temp.Close()
	if copyErr != nil {
		return domain.BlobObject{}, fmt.Errorf("write blob: %w", copyErr)
	}
	if closeErr != nil {
		return domain.BlobObject{}, fmt.Errorf("close blob: %w", closeErr)
	}
	digest := hasher.Sum(nil)
	key := StorageKey(digest)
	target := filepath.Join(s.root, key)
	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return domain.BlobObject{}, err
	}
	now := time.Now().UnixMilli()
	blob := domain.BlobObject{StorageKey: key, SHA256: digest, SizeBytes: size, Durability: durability, LastAccessedAt: now, CreatedAt: now}
	if err := s.commit(ctx, tempName, target, &blob); err != nil {
		return domain.BlobObject{}, err
	}
	if durability == "cache" {
		_ = s.Evict(ctx)
	}
	return blob, nil
}

// commit places the finished temp file at its content address and indexes it.
//
// Only a file this call created may be removed when the index write fails. The
// index is driven entirely by blob_objects rows, so a file this call created and
// failed to index is unreachable for good and has to go; a file that was already
// there belongs to the rows of every earlier writer of the same bytes, durable
// ones included, and has to stay. rename(2) cannot tell the two apart — it
// replaces an existing target and reports success — which is how one cancelled
// request used to delete the bytes of an attachment an 'unknown' send depends on.
// link(2) refuses an existing target, so it can.
func (s *Store) commit(ctx context.Context, tempName, target string, blob *domain.BlobObject) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	created, err := placeFile(tempName, target)
	if err != nil {
		return err
	}
	if err := s.repo.CreateBlob(ctx, blob); err != nil {
		if created {
			_ = os.Remove(target)
		}
		return err
	}
	return nil
}

// placeFile puts tempName's bytes at target unless target already exists, and
// reports whether it created target. The temp file is left for the caller's
// deferred cleanup either way.
func placeFile(tempName, target string) (bool, error) {
	err := os.Link(tempName, target)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrExist) {
		// Same digest, same bytes: an earlier writer's file serves this call too.
		return false, nil
	}
	// Some filesystems (SMB shares, a few FUSE drivers) refuse hard links. Check
	// and rename instead: every writer and deleter in this process holds s.mu, so
	// nothing can create or remove target between the two steps.
	if _, statErr := os.Lstat(target); statErr == nil {
		return false, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return false, fmt.Errorf("commit blob: %w", statErr)
	}
	if err := os.Rename(tempName, target); err != nil {
		return false, fmt.Errorf("commit blob: %w", err)
	}
	return true, nil
}

// Open reads a stored blob.
//
// The storage key is resolved from the id when the caller did not supply one. A blob's on-disk
// path is content-addressed and known only to `Put`, while the reference persisted on a message
// is the numeric id — so every caller that reopened a raw message or an attachment passed
// `BlobObject{ID: n}` with an empty key. The sanitiser below rejects an empty key, so those reads
// answered 404 while the file sat on disk: the raw endpoint and every attachment download were
// unreachable in production, and only a caller that happened to hold the whole object worked
// (which is why the storage package's own round-trip test passed while the feature did not).
//
// ctx is used for the lookup and not for the filesystem read, which is not cancellable; a remote
// implementation of the same port would need it for both.
func (s *Store) Open(ctx context.Context, blob domain.BlobObject) (io.ReadCloser, error) {
	storageKey := blob.StorageKey
	if storageKey == "" {
		if blob.ID == 0 || s.repo == nil {
			return nil, ports.Invalidf("invalid blob storage key")
		}
		stored, err := s.repo.GetBlob(ctx, blob.ID)
		if err != nil {
			return nil, err
		}
		storageKey = stored.StorageKey
	}
	if !safeStorageKey(storageKey) {
		return nil, ports.Invalidf("invalid blob storage key")
	}
	return os.Open(filepath.Join(s.root, storageKey))
}

func (s *Store) Remove(ctx context.Context, blob domain.BlobObject) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.removeLocked(ctx, blob)
}

func (s *Store) removeLocked(ctx context.Context, blob domain.BlobObject) error {
	if err := s.removeFile(blob.StorageKey); err != nil {
		return err
	}
	return s.repo.DeleteBlob(ctx, blob.ID)
}

func (s *Store) removeFile(key string) error {
	if !safeStorageKey(key) {
		return ports.Invalidf("invalid blob storage key")
	}
	if err := os.Remove(filepath.Join(s.root, key)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Evict trims the cache tier to maxBytes, least recently used first.
//
// The total is read with an aggregate first and the rows are only materialised
// when the budget is actually exceeded: this runs after every cached write, so
// the common case must not scan the whole tier.
func (s *Store) Evict(ctx context.Context) error {
	total, err := s.repo.CachedBlobBytes(ctx)
	if err != nil {
		return err
	}
	if total <= s.maxBytes {
		return nil
	}
	blobs, err := s.repo.CachedBlobs(ctx)
	if err != nil {
		return err
	}
	for _, blob := range blobs {
		if total <= s.maxBytes {
			break
		}
		if err := s.evictOne(ctx, blob); err != nil {
			return err
		}
		// Subtracted whether or not this pass dropped the row: a row that was
		// upgraded or removed meanwhile has left the cache tier all the same.
		total -= blob.SizeBytes
	}
	return nil
}

// evictOne drops one blob from the snapshot Evict is working through.
//
// The snapshot is stale by the time it is acted on. A draft that stores the same
// bytes meanwhile upgrades the row to durable in place, and deleting by the
// snapshot took the file a draft attachment points at while the row went on
// saying "durable". The row therefore goes first, and only while it is still in
// the cache tier; the file follows only a row this pass actually dropped. A failed
// unlink after that leaks the file rather than losing bytes a row still needs —
// the same trade ReclaimOrphans makes.
func (s *Store) evictOne(ctx context.Context, blob domain.BlobObject) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	deleter, ok := s.repo.(cachedBlobDeleter)
	if !ok {
		return s.removeLocked(ctx, blob)
	}
	if !safeStorageKey(blob.StorageKey) {
		return ports.Invalidf("invalid blob storage key")
	}
	deleted, err := deleter.DeleteCachedBlob(ctx, blob.ID)
	if err != nil || !deleted {
		return err
	}
	return s.removeFile(blob.StorageKey)
}

// orphanGrace is how long a durable blob must have existed before the sweep will
// consider it unreferenced. An upload is stored before the draft_attachments row
// that references it is written — Put and AddDraftAttachment are two statements of
// one request — and a client on a slow link can sit between them. An hour is far
// beyond that window and still lets the 15-minute maintenance pass reclaim the
// disk on the same day it was orphaned.
const orphanGrace = time.Hour

// orphanBatch bounds one sweep. Reclaiming is not urgent and the pass repeats
// every maintenance interval, so a database that has accumulated a large backlog
// of orphans drains over several ticks instead of holding writeMu for all of them
// at once.
const orphanBatch = 256

// ReclaimOrphans deletes durable blobs nothing references any more. It is the only
// reclamation path for the durable tier: Evict is by construction limited to
// durability='cache', so without this every draft attachment ever uploaded stays
// on disk forever.
//
// The row goes first and the file second, which is the opposite of Remove. Once
// the row is gone, draft_attachments.blob_id (ON DELETE RESTRICT) can no longer
// be pointed at it, so a draft cannot acquire a reference to bytes that are about
// to be deleted. The residual risk is a leaked file if the process dies between
// the two steps — the next sweep cannot see it, because it has no row — and that
// is the cheaper failure: the reverse order can leave a live row whose file is
// missing, which is an attachment that fails to download.
func (s *Store) ReclaimOrphans(ctx context.Context) error {
	blobs, err := s.repo.UnreferencedDurableBlobs(ctx, time.Now().Add(-orphanGrace).UnixMilli(), orphanBatch)
	if err != nil {
		return err
	}
	for _, blob := range blobs {
		if !safeStorageKey(blob.StorageKey) {
			// A key that cannot be joined to a path is not something to delete blindly,
			// and it is not a reason to abandon the rest of the batch.
			slog.Warn("skip orphan blob with unsafe storage key", "blob_id", blob.ID)
			continue
		}
		if err := s.reclaimOne(ctx, blob); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) reclaimOne(ctx context.Context, blob domain.BlobObject) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	deleted, err := s.repo.DeleteUnreferencedBlob(ctx, blob.ID)
	if err != nil || !deleted {
		return err
	}
	return s.removeFile(blob.StorageKey)
}

func safeStorageKey(key string) bool {
	if key == "" {
		return false
	}
	clean := filepath.Clean(key)
	// "." cleans from "." and from a trailing separator, and joining it yields the blob root
	// itself — a directory open succeeds on, so a blob reference of "." would read a directory
	// as if it were content. Traversal and absolute paths are refused for the same reason.
	return clean == key && clean != "." && !filepath.IsAbs(key) &&
		clean != ".." && !strings.HasPrefix(clean, ".."+string(filepath.Separator))
}

// StorageKey maps a content digest to the on-disk layout Put writes. Any path
// that reopens a blob from a digest alone — the policy forwarder recovers the
// raw .eml from the message dedupe key — must derive the key here rather than
// reassemble the layout by hand: a flat hex string never matches the nested
// directories, and a silent open failure drops the attachment without erroring.
func StorageKey(digest []byte) string {
	hexDigest := hex.EncodeToString(digest)
	return filepath.Join(hexDigest[:2], hexDigest[2:4], hexDigest)
}
