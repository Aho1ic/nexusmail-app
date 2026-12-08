package smtp

import (
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSendThroughConfiguredDialerPreservesTLS(t *testing.T) {
	for _, mode := range []string{"implicit", "starttls"} {
		t.Run(mode, func(t *testing.T) {
			backend := &scriptedBackend{}
			account, roots := startServer(t, backend, mode)
			target := net.JoinHostPort(account.SMTPHost, strconv.Itoa(account.SMTPPort))
			account.SMTPPort = 1
			client := NewWithRoots(2*time.Second, roots, WithDialContext(func(ctx context.Context, network, address string) (net.Conn, error) {
				if address != "127.0.0.1:1" {
					t.Errorf("wrong target: %s", address)
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Error("dial has no timeout")
				}
				return (&net.Dialer{}).DialContext(ctx, network, target)
			}))
			err := client.Send(context.Background(), account, Credential{Password: "secret"}, account.Email, []string{"to@example.com"}, int64(len(testMessage)), strings.NewReader(testMessage))
			if err != nil {
				t.Fatal(err)
			}
			received, _, _, _ := backend.snapshot()
			if len(received) != 1 || received[0] != testMessage {
				t.Fatal("message did not reach SMTP server intact")
			}
		})
	}
}
