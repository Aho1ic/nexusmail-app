//go:build sqlite_fts5

package sqlite

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

type logCursorValue struct {
	CreatedAt int64 `json:"c"`
	ID        int64 `json:"i"`
}

func encodeLogCursor(value logCursorValue) string {
	b, _ := json.Marshal(value)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeLogCursor(value string) (logCursorValue, error) {
	b, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return logCursorValue{}, ports.Invalidf("invalid cursor")
	}
	var cursor logCursorValue
	if err := json.Unmarshal(b, &cursor); err != nil || cursor.ID <= 0 {
		return logCursorValue{}, ports.Invalidf("invalid cursor")
	}
	return cursor, nil
}

func (s *Store) AppendGatewayLog(ctx context.Context, l *domain.GatewayLog) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := time.Now().UnixMilli()
	if l.CreatedAt == 0 {
		l.CreatedAt = now
	}

	err := s.sqlDB.QueryRowContext(ctx, `INSERT INTO temp_system_logs
		(module, level, action, status, target, message, ref_type, ref_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id`,
		l.Module, l.Level, l.Action, l.Status, l.Target, l.Message, l.RefType, l.RefID, l.CreatedAt,
	).Scan(&l.ID)

	return err
}

func (s *Store) ListGatewayLogs(ctx context.Context, filter ports.GatewayLogFilter) (ports.GatewayLogPage, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	var whereClauses []string
	var args []any
	useFTS := false
	ftsQuery := ""

	if filter.Module != "" {
		whereClauses = append(whereClauses, "temp_system_logs.module = ?")
		args = append(args, filter.Module)
	}
	if filter.Level != "" {
		whereClauses = append(whereClauses, "temp_system_logs.level = ?")
		args = append(args, filter.Level)
	}

	if filter.Query != "" {
		if ftsSearchable(filter.Query) {
			useFTS = true
			ftsQuery = ftsPrefix(filter.Query)
		} else {
			like := "%" + escapeLike(filter.Query) + "%"
			whereClauses = append(whereClauses, "(temp_system_logs.action LIKE ? ESCAPE '\\' OR temp_system_logs.target LIKE ? ESCAPE '\\' OR temp_system_logs.message LIKE ? ESCAPE '\\')")
			args = append(args, like, like, like)
		}
	}

	if filter.Cursor != "" {
		cursor, err := decodeLogCursor(filter.Cursor)
		if err != nil {
			return ports.GatewayLogPage{}, err
		}
		whereClauses = append(whereClauses, "(temp_system_logs.created_at < ? OR (temp_system_logs.created_at = ? AND temp_system_logs.id < ?))")
		args = append(args, cursor.CreatedAt, cursor.CreatedAt, cursor.ID)
	}

	query := "SELECT temp_system_logs.id, temp_system_logs.module, temp_system_logs.level, temp_system_logs.action, temp_system_logs.status, temp_system_logs.target, temp_system_logs.message, temp_system_logs.ref_type, temp_system_logs.ref_id, temp_system_logs.created_at FROM temp_system_logs"

	if useFTS {
		query += " JOIN temp_system_log_fts ON temp_system_log_fts.rowid = temp_system_logs.id"
		whereClauses = append([]string{"temp_system_log_fts MATCH ?"}, whereClauses...)
		args = append([]any{ftsQuery}, args...)
	}

	if len(whereClauses) > 0 {
		query += " WHERE " + strings.Join(whereClauses, " AND ")
	}

	query += " ORDER BY temp_system_logs.created_at DESC, temp_system_logs.id DESC LIMIT ?"
	args = append(args, limit+1)

	rows, err := s.sqlDB.QueryContext(ctx, query, args...)
	if err != nil {
		return ports.GatewayLogPage{}, err
	}
	defer rows.Close()

	var items []domain.GatewayLog
	for rows.Next() {
		var l domain.GatewayLog
		if err := scanGatewayLog(rows, &l); err != nil {
			return ports.GatewayLogPage{}, err
		}
		items = append(items, l)
	}
	if err := rows.Err(); err != nil {
		return ports.GatewayLogPage{}, err
	}

	page := ports.GatewayLogPage{Items: items}
	if len(items) > limit {
		last := items[limit-1]
		page.Items = items[:limit]
		page.NextCursor = encodeLogCursor(logCursorValue{CreatedAt: last.CreatedAt, ID: last.ID})
	}
	return page, nil
}

func (s *Store) DeleteGatewayLogsBefore(ctx context.Context, before int64) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	_, err := s.sqlDB.ExecContext(ctx, "DELETE FROM temp_system_logs WHERE created_at < ?", before)
	return err
}

func scanGatewayLog(rows *sql.Rows, l *domain.GatewayLog) error {
	return rows.Scan(
		&l.ID, &l.Module, &l.Level, &l.Action, &l.Status,
		&l.Target, &l.Message, &l.RefType, &l.RefID, &l.CreatedAt,
	)
}
