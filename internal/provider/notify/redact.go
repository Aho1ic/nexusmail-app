package notify

import (
	"errors"
	"fmt"
	"net/url"
)

// Redact strips sensitive target URLs (such as those carrying Telegram bot tokens)
// from net/url errors so tokens never reach log files or error responses.
func Redact(err error) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("%s: %w", urlErr.Op, urlErr.Err)
	}
	return err
}
