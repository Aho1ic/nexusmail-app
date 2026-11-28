//go:build sqlite_fts5

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"nexusmail/internal/ports"
)

// The configuration this node has verified and applied (§17.3).
//
// §17.3's publication sequence ends at "各节点 ACK", and §13.5 states the consequence that makes a node's own
// record necessary rather than convenient: "陈旧配置/签名无效应保守拒绝新分配". A node therefore has to be able to
// answer two questions without a network call — which version is it running, and is that version's signature
// one it verified — because the alternative is either running an unverified document or refusing every
// allocation while it asks.
//
// This file is storage and nothing else. Verification lives in the client that fetched the document, and the
// allocation decision lives with the allocation. Keeping them apart is what lets the store be tested against a
// signed document the test itself produced rather than against a reviewer's belief about how signing works.

// AppliedConfig is one kind's applied version, with the bytes and signature that made it acceptable.
type AppliedConfig struct {
	Kind    string
	Version int64
	// Body is the document exactly as it was signed. It is returned as bytes rather than decoded: decoding and
	// re-encoding would change key order and whitespace, and the signature covers the bytes.
	Body        []byte
	Signature   string
	AppliedAtMs int64
	// AckedVersion and AckedAtMs are what this node last told the control plane. A version applied but not yet
	// acknowledged is the state a retrying worker produces, and forgetting it would leave a rollout waiting on
	// a node that is already up to date.
	AckedVersion int64
	AckedAtMs    int64
}

// SaveAppliedConfig records a version this node verified and applied.
//
// It is an upsert on the kind, and the version must advance: a redelivery of an older version is refused rather
// than written, because a rollout that could move a node *backwards* by replaying an old document would be a
// downgrade nobody asked for. A same-version write is accepted and refreshes the timestamps, which is what a
// re-application of the version in force does.
//
// The signature is stored with the body it was verified against, and the two are written in one statement: a row
// carrying a signature that does not match its body would be worse than no row at all, because it would be
// trusted.
func (s *Store) SaveAppliedConfig(ctx context.Context, applied ports.AppliedConfig) error {
	if applied.Kind == "" {
		return ports.Invalidf("an applied configuration requires a kind")
	}
	if applied.Version <= 0 {
		return ports.Invalidf("an applied configuration requires a positive version")
	}
	if len(applied.Body) == 0 {
		return ports.Invalidf("an applied configuration requires the document body it verified")
	}
	if applied.Signature == "" {
		return ports.Invalidf("an applied configuration requires the signature it verified")
	}
	now := applied.AppliedAtMs
	if now == 0 {
		now = time.Now().UnixMilli()
	}
	// writeMu, as on every write path: under WAL this read-then-write transaction
	// cannot upgrade once another writer has committed past its snapshot, and fails
	// with SQLITE_BUSY immediately rather than waiting.
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	// The read and the write share one transaction so two concurrent polls cannot both decide the offered
	// version advances. Without it, a stale poll could read the old version and then write after a newer one
	// had landed, moving the node backwards — the downgrade the check below exists to prevent.
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var current int64
	switch err := tx.QueryRowContext(ctx,
		`SELECT version FROM gw_applied_config WHERE kind = ?`, applied.Kind).Scan(&current); {
	case errors.Is(err, sql.ErrNoRows):
		// Nothing applied for this kind yet.
	case err != nil:
		return err
	case applied.Version < current:
		// The version in force is newer than what is being offered. Writing it would silently downgrade the
		// node, so the caller is told the version was superseded and can re-poll. A same-version write is
		// allowed: re-applying the version in force is what a restart does.
		return ports.Conflictf("the gateway is running version %d of the %q configuration, and %d was offered",
			current, applied.Kind, applied.Version)
	}

	if _, err := tx.ExecContext(ctx, `
        INSERT INTO gw_applied_config (kind, version, body, signature, applied_at_ms, acked_version, acked_at_ms)
        VALUES (?, ?, ?, ?, ?, 0, 0)
        ON CONFLICT (kind) DO UPDATE SET
            version = excluded.version,
            body = excluded.body,
            signature = excluded.signature,
            applied_at_ms = excluded.applied_at_ms`,
		applied.Kind, applied.Version, string(applied.Body), applied.Signature, now); err != nil {
		return err
	}
	return tx.Commit()
}

// AppliedConfig returns one kind's applied version, or ErrConfigNotApplied when this node has none.
func (s *Store) AppliedConfig(ctx context.Context, kind string) (ports.AppliedConfig, error) {
	var (
		out  ports.AppliedConfig
		body string
	)
	err := s.sqlDB.QueryRowContext(ctx, `
        SELECT kind, version, body, signature, applied_at_ms, acked_version, acked_at_ms
        FROM gw_applied_config WHERE kind = ?`, kind).
		Scan(&out.Kind, &out.Version, &body, &out.Signature, &out.AppliedAtMs, &out.AckedVersion, &out.AckedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return ports.AppliedConfig{}, ports.NotFoundf("the gateway has not applied a %q configuration", kind)
	}
	if err != nil {
		return ports.AppliedConfig{}, err
	}
	out.Body = []byte(body)
	return out, nil
}

// RecordConfigAck records that this node has told the control plane which version it runs.
//
// It is separate from applying, because the two are separated by a network call that can fail: a node applies a
// version, fails to acknowledge it, and must remember that it owes an acknowledgement. Writing the ack only on
// success would lose that obligation, and the control plane's rollout would wait on a node that is up to date.
func (s *Store) RecordConfigAck(ctx context.Context, kind string, version int64, nowMs int64) error {
	if kind == "" {
		return ports.Invalidf("a configuration acknowledgement requires a kind")
	}
	if version <= 0 {
		return ports.Invalidf("a configuration acknowledgement requires a positive version")
	}
	if nowMs == 0 {
		nowMs = time.Now().UnixMilli()
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	result, err := s.sqlDB.ExecContext(ctx,
		`UPDATE gw_applied_config SET acked_version = ?, acked_at_ms = ? WHERE kind = ? AND version = ?`,
		version, nowMs, kind, version)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		// Acknowledging a version this node does not hold is refused rather than recorded: an acknowledgement
		// is a statement about what the node is running, and one for something else would let a fleet report
		// itself up to date while a node ran an older document.
		return ports.NotFoundf("the gateway has not applied version %d of the %q configuration", version, kind)
	}
	return nil
}

// UnacknowledgedConfig returns the kinds whose applied version has not been acknowledged.
//
// This is what a retrying worker reads: it names the outstanding obligations rather than requiring the worker to
// remember them, so a process that restarts mid-rollout still delivers what it owes.
func (s *Store) UnacknowledgedConfig(ctx context.Context) ([]ports.AppliedConfig, error) {
	rows, err := s.sqlDB.QueryContext(ctx, `
        SELECT kind, version, body, signature, applied_at_ms, acked_version, acked_at_ms
        FROM gw_applied_config WHERE acked_version < version ORDER BY kind ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ports.AppliedConfig
	for rows.Next() {
		var (
			applied ports.AppliedConfig
			body    string
		)
		if err := rows.Scan(&applied.Kind, &applied.Version, &body, &applied.Signature,
			&applied.AppliedAtMs, &applied.AckedVersion, &applied.AckedAtMs); err != nil {
			return nil, err
		}
		applied.Body = []byte(body)
		out = append(out, applied)
	}
	return out, rows.Err()
}
