package mailnet

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestDirectConnection(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	dial, err := NewDialer("", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c, err := dial(context.Background(), "tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

func TestInvalidProxyDoesNotLeakCredentials(t *testing.T) {
	for _, raw := range []string{"http://user:secret@localhost:7890", "socks5://user:secret@localhost", "socks5://user:secret@localhost:0", "socks5://user:secret@localhost:65536", "socks5://user:secret@localhost:7890/path", "socks5://user:secret@localhost:7890?token=secret", "socks5://user:secret@localhost:7890#secret", "socks5://user:%zz@localhost:7890"} {
		_, err := NewDialer(raw, time.Second)
		if err == nil {
			t.Errorf("invalid configuration accepted")
		} else if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "user") {
			t.Errorf("credentials in error: %v", err)
		}
	}
}

func TestProxyReceivesDomainAndCarriesTraffic(t *testing.T) {
	for _, scheme := range []string{"socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			done := make(chan error, 1)
			go func() {
				c, err := l.Accept()
				if err != nil {
					done <- err
					return
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(2 * time.Second))
				b := make([]byte, 3)
				if _, err = io.ReadFull(c, b); err != nil {
					done <- err
					return
				}
				if string(b) != "\x05\x01\x00" {
					done <- errors.New("unexpected greeting")
					return
				}
				c.Write([]byte{5, 0})
				b = make([]byte, 5)
				if _, err = io.ReadFull(c, b); err != nil {
					done <- err
					return
				}
				if b[3] != 3 {
					done <- errors.New("target resolved locally")
					return
				}
				b = make([]byte, int(b[4])+2)
				if _, err = io.ReadFull(c, b); err != nil {
					done <- err
					return
				}
				if string(b[:len(b)-2]) != "mail.example.invalid" || b[len(b)-2] != 3 || b[len(b)-1] != 225 {
					done <- errors.New("wrong destination")
					return
				}
				c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 1})
				// Dial's child context is cancelled on return; it must not close
				// the established mail session or leave its deadline armed.
				time.Sleep(100 * time.Millisecond)
				c.Write([]byte("hello"))
				done <- nil
			}()
			dial, err := NewDialer(scheme+"://"+l.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			c, err := dial(context.Background(), "tcp", "mail.example.invalid:993")
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			b := make([]byte, 5)
			_, err = io.ReadFull(c, b)
			if err != nil || string(b) != "hello" {
				t.Fatalf("tunnel: %q, %v", b, err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStalledProxyIsBoundedAndClosed(t *testing.T) {
	for _, cancelEarly := range []bool{false, true} {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		accepted := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			c, err := l.Accept()
			if err != nil {
				done <- err
				return
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(3 * time.Second))
			close(accepted)
			_, err = io.Copy(io.Discard, c)
			done <- err
		}()
		ctx, cancel := context.WithCancel(context.Background())
		dial, err := NewDialer("socks5://"+l.Addr().String(), 150*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		if cancelEarly {
			go func() { <-accepted; cancel() }()
		}
		start := time.Now()
		_, err = dial(ctx, "tcp", "mail.example.invalid:993")
		cancel()
		if err == nil || time.Since(start) > time.Second {
			t.Fatalf("unbounded handshake: %v", err)
		}
		if cancelEarly && !errors.Is(err, context.Canceled) {
			t.Fatalf("lost cancellation: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatalf("proxy socket not closed: %v", err)
		}
		l.Close()
	}
}

func TestProxyFailureDoesNotFallBackToDirect(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	p, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := p.Addr().String()
	p.Close()
	dial, err := NewDialer("socks5://"+address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if c, err := dial(context.Background(), "tcp", l.Addr().String()); err == nil {
		c.Close()
		t.Fatal("fell back to direct")
	}
}

func TestProxyAuthenticationIsDecodedAndErrorsAreRedacted(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	done := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			done <- err
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(2 * time.Second))
		greeting := make([]byte, 4)
		if _, err := io.ReadFull(c, greeting); err != nil {
			done <- err
			return
		}
		c.Write([]byte{5, 2})
		header := make([]byte, 2)
		if _, err := io.ReadFull(c, header); err != nil {
			done <- err
			return
		}
		username := make([]byte, int(header[1]))
		if _, err := io.ReadFull(c, username); err != nil {
			done <- err
			return
		}
		length := make([]byte, 1)
		if _, err := io.ReadFull(c, length); err != nil {
			done <- err
			return
		}
		password := make([]byte, int(length[0]))
		if _, err := io.ReadFull(c, password); err != nil {
			done <- err
			return
		}
		if string(username) != "proxy-user" || string(password) != "secret@value" {
			done <- errors.New("incorrect decoded proxy authentication")
			return
		}
		c.Write([]byte{1, 1})
		done <- nil
	}()
	dial, err := NewDialer("socks5://proxy-user:secret%40value@"+l.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, err = dial(context.Background(), "tcp", "mail.example.invalid:993")
	if err == nil {
		t.Fatal("accepted rejected authentication")
	}
	if strings.Contains(err.Error(), "proxy-user") || strings.Contains(err.Error(), "secret") {
		t.Fatal("proxy credentials exposed")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
