package mail

import (
	"bufio"
	"bytes"
	"strings"

	"github.com/emersion/go-message/textproto"
)

// IsImportant is whether the sender marked the message as one that should not wait: Importance, X-MSMail-Priority or Priority, or an
// X-Priority of 1 or 2. Mail to many people says so of itself often enough, so it is only shown and nothing is sorted by it.
func IsImportant(raw []byte) bool {
	fields, _ := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(raw)))
	for _, name := range []string{"Importance", "X-MSMail-Priority", "Priority"} {
		switch strings.ToLower(strings.TrimSpace(fields.Get(name))) {
		case "high", "urgent":
			return true
		}
	}
	switch priority := strings.TrimSpace(fields.Get("X-Priority")); {
	case priority == "":
		return false
	default:
		return (priority[0] == '1' || priority[0] == '2') && (len(priority) == 1 || priority[1] < '0' || priority[1] > '9')
	}
}
