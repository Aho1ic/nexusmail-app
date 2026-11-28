//go:build sqlite_fts5

package imap

import (
	"bytes"
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"

	goimap "github.com/emersion/go-imap/v2"
)

// unescapingConn drops the backslash before every quote the server sends,
// which is what QQ does inside ENVELOPE: a header value containing a quote
// comes out as "...JavaMail."user@host"@..." and the strict parser stops at
// the inner quote. Literals carry no escapes, so they pass through unchanged.
//
// It also records whether the client ever asked for ENVELOPE or
// HEADER.FIELDS. QQ answers HEADER.FIELDS (which go-imap always sends with
// quoted names) with an empty header, and the loopback server cannot imitate
// that, so the request itself is what the test checks.
type unescapingConn struct {
	net.Conn
	askedQQBreaks *atomic.Bool
}

func (c unescapingConn) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("FETCH")) && (bytes.Contains(p, []byte("ENVELOPE")) || bytes.Contains(p, []byte("HEADER.FIELDS"))) {
		c.askedQQBreaks.Store(true)
	}
	return c.Conn.Write(p)
}

func (c unescapingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	fixed := bytes.ReplaceAll(p[:n], []byte(`\"`), []byte(`"`))
	copy(p, fixed)
	return len(fixed), err
}

// A server that mis-quotes header values must not block the mailbox: the list
// fetch reads the raw header section instead of ENVELOPE, so the message is
// ingested with its subject and Message-ID intact and sync keeps going.
func TestSyncSurvivesServerThatDoesNotEscapeQuotes(t *testing.T) {
	const messageID = `1154821451.JavaMail."zwfw-info@miit.gov.cn"@jszt-idc07`
	raw := "MIME-Version: 1.0\r\n" +
		"Message-Id: <" + messageID + ">\r\n" +
		"Date: Tue, 11 Nov 2026 01:22:03 +0000\r\n" +
		"From: Notice <zwfw-info@miit.gov.cn>\r\nTo: mail@example.com\r\n" +
		"Subject: say \"zap\" now\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\nbody\r\n"

	h := newHarness(t)
	var asked atomic.Bool
	dial := h.supervisor.dial
	h.supervisor.dial = func(ctx context.Context, account domain.Account) (net.Conn, error) {
		conn, err := dial(ctx, account)
		if err != nil {
			return nil, err
		}
		return unescapingConn{Conn: conn, askedQQBreaks: &asked}, nil
	}
	if _, err := h.user.Append("INBOX", literal{strings.NewReader(raw)}, &goimap.AppendOptions{Time: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.user.Append("INBOX", literal{strings.NewReader(rawMessage("after-the-bad-one"))}, &goimap.AppendOptions{Time: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := h.supervisor.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer h.supervisor.Stop()
	waitConnected(t, h)

	var items []domain.Message
	waitFor(t, 60*time.Second, func() bool {
		page, err := h.repo.ListMessages(ctx, ports.MessageFilter{AccountID: &h.account.ID, Limit: 10})
		if err != nil || len(page.Items) < 2 {
			return false
		}
		items = page.Items
		return true
	})
	var found bool
	for _, item := range items {
		if item.Subject != `say "zap" now` {
			continue
		}
		found = true
		if item.RFCMessageID == nil || *item.RFCMessageID != messageID {
			t.Errorf("Message-ID = %v, want %q", item.RFCMessageID, messageID)
		}
		if item.Sender != "zwfw-info@miit.gov.cn" && !strings.Contains(item.FromJSON, "zwfw-info@miit.gov.cn") {
			t.Errorf("sender lost: %q / %s", item.Sender, item.FromJSON)
		}
	}
	if !found {
		t.Fatalf("the mis-quoted message was not ingested; got %d messages", len(items))
	}
	if asked.Load() {
		t.Error("the list fetch asked for ENVELOPE or HEADER.FIELDS, which QQ answers wrongly")
	}
}
