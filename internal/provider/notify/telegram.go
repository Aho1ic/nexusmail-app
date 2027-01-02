package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

type TelegramSender struct {
	client *http.Client
}

func NewTelegramSender() *TelegramSender {
	return &TelegramSender{
		client: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
}

// StatusError is an answer of Telegram's that refused the message.
type StatusError int

func (e StatusError) Error() string {
	return fmt.Sprintf("telegram request failed with status %d", int(e))
}

type telegramPayload struct {
	ChatID    int64  `json:"chat_id"`
	Text      string `json:"text"`
	ParseMode string `json:"parse_mode,omitempty"`
}

func (t *TelegramSender) SendMessage(ctx context.Context, botToken string, chatID int64, messageHTML string) error {
	endpoint := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", botToken)

	payload := telegramPayload{
		ChatID:    chatID,
		Text:      messageHTML,
		ParseMode: "HTML",
	}
	bodyBytes, _ := json.Marshal(payload)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return Redact(err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := t.client.Do(req)
	if err != nil {
		return Redact(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return StatusError(resp.StatusCode)
	}
	return nil
}
