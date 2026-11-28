//go:build sqlite_fts5

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

func (s *Store) CreateTempDomain(ctx context.Context, d *domain.TempDomain) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UnixMilli()
	if d.CreatedAt == 0 {
		d.CreatedAt = now
	}
	d.UpdatedAt = now
	if d.BaseDomain == "" {
		d.BaseDomain = strings.TrimPrefix(d.Domain, "*.")
	}
	if d.Status == "" {
		d.Status = "pending"
	}
	if d.Ingress == "" {
		d.Ingress = "direct"
	}
	if d.Kind == "" {
		if strings.HasPrefix(d.Domain, "*.") {
			d.Kind = "wildcard"
		} else {
			d.Kind = "exact"
		}
	}
	if d.MXHostsJSON == "" {
		d.MXHostsJSON = "[]"
	}
	err := s.sqlDB.QueryRowContext(ctx, `INSERT INTO temp_domains
		(domain, base_domain, kind, ingress, status, supports_single, supports_wildcard, catch_all, mx_hosts_json, consecutive_failures, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id`,
		d.Domain, d.BaseDomain, d.Kind, d.Ingress, d.Status,
		d.SupportsSingle, d.SupportsWildcard, d.CatchAll,
		d.MXHostsJSON, d.ConsecutiveFailures, d.CreatedAt, d.UpdatedAt,
	).Scan(&d.ID)

	if err != nil {
		if isUniqueConstraintViolation(err) {
			return ports.Conflictf("domain_exists: %w", err)
		}
		return err
	}
	return nil
}

func (s *Store) ListTempDomains(ctx context.Context) ([]domain.TempDomain, error) {
	rows, err := s.sqlDB.QueryContext(ctx, `SELECT
		id, domain, base_domain, kind, ingress, status, supports_single, supports_wildcard,
		catch_all, mx_hosts_json, consecutive_failures, last_checked_at, next_check_at,
		last_inbound_at, last_error, created_at, updated_at
		FROM temp_domains ORDER BY domain ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var domains []domain.TempDomain
	for rows.Next() {
		var d domain.TempDomain
		if err := scanTempDomain(rows, &d); err != nil {
			return nil, err
		}
		domains = append(domains, d)
	}
	return domains, rows.Err()
}

func (s *Store) GetTempDomain(ctx context.Context, id int64) (domain.TempDomain, error) {
	row := s.sqlDB.QueryRowContext(ctx, `SELECT
		id, domain, base_domain, kind, ingress, status, supports_single, supports_wildcard,
		catch_all, mx_hosts_json, consecutive_failures, last_checked_at, next_check_at,
		last_inbound_at, last_error, created_at, updated_at
		FROM temp_domains WHERE id = ?`, id)

	var d domain.TempDomain
	err := scanTempDomainRow(row, &d)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TempDomain{}, ports.NotFoundf("domain_not_found")
	}
	return d, err
}

func (s *Store) GetTempDomainByName(ctx context.Context, name string) (domain.TempDomain, error) {
	row := s.sqlDB.QueryRowContext(ctx, `SELECT
		id, domain, base_domain, kind, ingress, status, supports_single, supports_wildcard,
		catch_all, mx_hosts_json, consecutive_failures, last_checked_at, next_check_at,
		last_inbound_at, last_error, created_at, updated_at
		FROM temp_domains WHERE domain = ? COLLATE NOCASE`, strings.TrimSpace(name))

	var d domain.TempDomain
	err := scanTempDomainRow(row, &d)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.TempDomain{}, ports.NotFoundf("domain_not_found")
	}
	return d, err
}

func (s *Store) DueTempDomains(ctx context.Context, now int64, limit int) ([]domain.TempDomain, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.sqlDB.QueryContext(ctx, `SELECT
		id, domain, base_domain, kind, ingress, status, supports_single, supports_wildcard,
		catch_all, mx_hosts_json, consecutive_failures, last_checked_at, next_check_at,
		last_inbound_at, last_error, created_at, updated_at
		FROM temp_domains
		WHERE status IN ('pending', 'active', 'suspended')
		  AND (next_check_at IS NULL OR next_check_at <= ?)
		ORDER BY next_check_at ASC LIMIT ?`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var domains []domain.TempDomain
	for rows.Next() {
		var d domain.TempDomain
		if err := scanTempDomain(rows, &d); err != nil {
			return nil, err
		}
		domains = append(domains, d)
	}
	return domains, rows.Err()
}

// RecordTempDomainCheck stores one verification pass.
//
// Only the user moves a domain into or out of 'disabled', so a check never does
// either: it decided from a row it read before running DNS lookups, and the user may
// have toggled the domain in the meantime. Writing its status back unconditionally
// re-activated a domain the user had just disabled, and wrote 'disabled' back over a
// domain the user had just enabled. The rest of the findings are recorded either way.
func (s *Store) RecordTempDomainCheck(ctx context.Context, id int64, res ports.DomainCheckResult) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UnixMilli()
	result, err := s.sqlDB.ExecContext(ctx, `UPDATE temp_domains
		SET status = CASE WHEN status = 'disabled' OR ? = 'disabled' THEN status ELSE ? END,
		    supports_single = ?, supports_wildcard = ?, mx_hosts_json = ?,
		    consecutive_failures = ?, last_checked_at = ?, next_check_at = ?, last_error = ?,
		    updated_at = ?
		WHERE id = ?`,
		res.Status, res.Status, res.SupportsSingle, res.SupportsWildcard, res.MXHostsJSON,
		res.ConsecutiveFailures, res.CheckedAt, res.NextCheckAt, res.LastError,
		now, id,
	)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ports.NotFoundf("domain_not_found")
	}
	return nil
}

func (s *Store) UpdateTempDomainSettings(ctx context.Context, id int64, patch ports.TempDomainPatch) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UnixMilli()
	var setClauses []string
	var args []any

	if patch.Status != nil {
		setClauses = append(setClauses, "status = ?")
		args = append(args, *patch.Status)
	}
	if patch.CatchAll != nil {
		setClauses = append(setClauses, "catch_all = ?")
		args = append(args, *patch.CatchAll)
	}
	if len(setClauses) == 0 {
		return nil
	}

	setClauses = append(setClauses, "updated_at = ?")
	args = append(args, now, id)

	query := "UPDATE temp_domains SET " + strings.Join(setClauses, ", ") + " WHERE id = ?"
	res, err := s.sqlDB.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ports.NotFoundf("domain_not_found")
	}
	return nil
}

func (s *Store) DeleteTempDomain(ctx context.Context, id int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	res, err := s.sqlDB.ExecContext(ctx, "DELETE FROM temp_domains WHERE id = ?", id)
	if err != nil {
		if isForeignKeyConstraintViolation(err) {
			return ports.Conflictf("domain_in_use: %w", err)
		}
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ports.NotFoundf("domain_not_found")
	}
	return nil
}

func scanTempDomain(rows *sql.Rows, d *domain.TempDomain) error {
	return rows.Scan(
		&d.ID, &d.Domain, &d.BaseDomain, &d.Kind, &d.Ingress, &d.Status,
		&d.SupportsSingle, &d.SupportsWildcard, &d.CatchAll, &d.MXHostsJSON,
		&d.ConsecutiveFailures, &d.LastCheckedAt, &d.NextCheckAt,
		&d.LastInboundAt, &d.LastError, &d.CreatedAt, &d.UpdatedAt,
	)
}

func scanTempDomainRow(row *sql.Row, d *domain.TempDomain) error {
	return row.Scan(
		&d.ID, &d.Domain, &d.BaseDomain, &d.Kind, &d.Ingress, &d.Status,
		&d.SupportsSingle, &d.SupportsWildcard, &d.CatchAll, &d.MXHostsJSON,
		&d.ConsecutiveFailures, &d.LastCheckedAt, &d.NextCheckAt,
		&d.LastInboundAt, &d.LastError, &d.CreatedAt, &d.UpdatedAt,
	)
}

func isUniqueConstraintViolation(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func isForeignKeyConstraintViolation(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "FOREIGN KEY constraint failed")
}
