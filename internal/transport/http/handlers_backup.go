package http

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"nexusmail/internal/service/backup"

	"github.com/gin-gonic/gin"
)

// backupRequestLimit bounds the request that asks for a backup: the passphrase, the key, and the browser's settings with a
// signature for each account.
const backupRequestLimit = 1 << 20

// backupEnabled lets only the web page's own session ask for or restore a backup.
func (s *Server) backupEnabled(c *gin.Context) bool {
	if s.gateway.Backup == nil {
		fail(c, http.StatusNotFound, "not_found", "backups are not enabled", nil)
		return false
	}
	return sessionOnly(c)
}

func writeBackupError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, backup.ErrPassphrase):
		fail(c, http.StatusBadRequest, "backup_passphrase_wrong", err.Error(), nil)
	case errors.Is(err, backup.ErrNotBackup):
		fail(c, http.StatusBadRequest, "backup_unknown_file", err.Error(), nil)
	case errors.Is(err, backup.ErrNewer):
		fail(c, http.StatusBadRequest, "backup_too_new", err.Error(), nil)
	case errors.Is(err, backup.ErrUnreadable):
		fail(c, http.StatusConflict, "backup_secrets_unreadable", err.Error(), nil)
	default:
		writeError(c, err)
	}
}

func (s *Server) backupSummary(c *gin.Context) {
	if !s.backupEnabled(c) {
		return
	}
	summary, err := s.gateway.Backup.Summary(c.Request.Context())
	if err != nil {
		writeBackupError(c, err)
		return
	}
	c.JSON(http.StatusOK, summary)
}

// createBackup answers with the file. It asks for the API key again: a session left open must not hand out every mailbox's
// credential.
func (s *Server) createBackup(c *gin.Context) {
	if !s.backupEnabled(c) {
		return
	}
	var input struct {
		APIKey      string          `json:"api_key"`
		Passphrase  string          `json:"passphrase"`
		Preferences json.RawMessage `json:"preferences"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, backupRequestLimit))
	if err != nil {
		fail(c, http.StatusRequestEntityTooLarge, "payload_too_large", "request body is too large", nil)
		return
	}
	if err := json.Unmarshal(body, &input); err != nil {
		fail(c, http.StatusBadRequest, "invalid_request", "request body is not valid JSON for this request", nil)
		return
	}
	if !s.sessions.CheckAPIKey(input.APIKey) {
		if !s.allowAttempt(loginThrottleKey(c), loginRateLimit) {
			fail(c, http.StatusTooManyRequests, "rate_limited", "too many wrong API keys", nil)
			return
		}
		// 400 and not 401: the session is good, and the page would take a 401 for its end.
		fail(c, http.StatusBadRequest, "invalid_api_key", "invalid API key", nil)
		return
	}
	file, err := s.gateway.Backup.Create(c.Request.Context(), input.Passphrase, input.Preferences)
	if err != nil {
		writeBackupError(c, err)
		return
	}
	slog.Info("backup made", "request_id", c.GetString("request_id"))
	c.Header("Content-Disposition", `attachment; filename="nexusmail.backup"`)
	c.Data(http.StatusOK, "application/octet-stream", file)
}

// backupFile reads the file and the passphrase of a multipart request.
func (s *Server) backupFile(c *gin.Context) (passphrase string, file []byte, ok bool) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, backup.MaxFile+64<<10)
	header, err := c.FormFile("file")
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeBackupError(c, backup.ErrNotBackup)
			return "", nil, false
		}
		fail(c, http.StatusBadRequest, "invalid_request", "file is required", nil)
		return "", nil, false
	}
	opened, err := header.Open()
	if err != nil {
		writeError(c, err)
		return "", nil, false
	}
	defer func() { _ = opened.Close() }()
	if file, err = io.ReadAll(opened); err != nil {
		writeError(c, err)
		return "", nil, false
	}
	return c.PostForm("passphrase"), file, true
}

func (s *Server) previewBackup(c *gin.Context) {
	if !s.backupEnabled(c) {
		return
	}
	passphrase, file, ok := s.backupFile(c)
	if !ok {
		return
	}
	plan, err := s.gateway.Backup.Preview(c.Request.Context(), passphrase, file)
	if err != nil {
		writeBackupError(c, err)
		return
	}
	c.JSON(http.StatusOK, plan)
}

func (s *Server) restoreBackup(c *gin.Context) {
	if !s.backupEnabled(c) {
		return
	}
	passphrase, file, ok := s.backupFile(c)
	if !ok {
		return
	}
	plan, added, err := s.gateway.Backup.Restore(c.Request.Context(), passphrase, file)
	// Also when it stopped halfway: what was added is there, and doing it again passes over it.
	for _, account := range added {
		s.sync.StartAccount(s.appCtx, account)
	}
	if err != nil {
		writeBackupError(c, err)
		return
	}
	slog.Info("backup restored", "request_id", c.GetString("request_id"), "accounts", len(added), "policies", plan.Policies.Added)
	c.JSON(http.StatusOK, plan)
}
