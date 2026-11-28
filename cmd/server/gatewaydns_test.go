//go:build sqlite_fts5

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// serveMX answers MX queries for the given names over UDP on loopback and returns
// its address; every other name is NXDOMAIN.
func serveMX(t *testing.T, mx map[string]string) string {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			var parser dnsmessage.Parser
			header, err := parser.Start(buf[:n])
			if err != nil {
				continue
			}
			question, err := parser.Question()
			if err != nil {
				continue
			}
			host, known := mx[strings.TrimSuffix(strings.ToLower(question.Name.String()), ".")]
			rcode := dnsmessage.RCodeSuccess
			if !known {
				rcode = dnsmessage.RCodeNameError
			}
			builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{
				ID: header.ID, Response: true, Authoritative: true, RecursionAvailable: true, RCode: rcode,
			})
			_ = builder.StartQuestions()
			_ = builder.Question(question)
			_ = builder.StartAnswers()
			if known && question.Type == dnsmessage.TypeMX {
				_ = builder.MXResource(dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET, TTL: 60},
					dnsmessage.MXResource{Pref: 10, MX: dnsmessage.MustNewName(host + ".")})
			}
			if reply, err := builder.Finish(); err == nil {
				_, _ = conn.WriteTo(reply, from)
			}
		}
	}()
	return conn.LocalAddr().String()
}

func apiCall(t *testing.T, method, url string, body any, out any) int {
	t.Helper()
	var payload bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&payload).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	request, err := http.NewRequest(method, url, &payload)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-API-Key", testAPIKey)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer response.Body.Close()
	if out != nil {
		if err := json.NewDecoder(response.Body).Decode(out); err != nil {
			t.Fatalf("decode %s %s: %v", method, url, err)
		}
	}
	return response.StatusCode
}

// TestRunWiresTheGatewayDNSSettings covers three settings the assembly read and
// dropped. NEXUSMAIL_GATEWAY_MX_HOST and NEXUSMAIL_GATEWAY_SERVER_IPS reached the
// verifier but not the DNS wizard, which then told the user to publish records the
// verifier refused to match; NEXUSMAIL_DNS_RESOLVER reached neither, so verification
// used the system resolver whatever the setting said.
func TestRunWiresTheGatewayDNSSettings(t *testing.T) {
	_, addr := configure(t)
	t.Setenv("NEXUSMAIL_GATEWAY_MX_HOST", "mx.gateway.test")
	t.Setenv("NEXUSMAIL_GATEWAY_SERVER_IPS", "192.0.2.10")
	// The name is reserved, so only the configured server can answer for it.
	t.Setenv("NEXUSMAIL_DNS_RESOLVER", serveMX(t, map[string]string{"wired.example": "mx.gateway.test"}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exited := make(chan error, 1)
	go func() { exited <- run(ctx) }()
	waitForServer(t, addr, exited)
	base := "http://" + addr + "/api/v1/gateway/domains"

	var created struct {
		ID int64 `json:"id"`
	}
	if status := apiCall(t, http.MethodPost, base, map[string]string{"domain": "wired.example", "ingress": "direct"}, &created); status != http.StatusCreated {
		t.Fatalf("create domain answered %d", status)
	}
	var wizard struct {
		Records []struct {
			Type    string `json:"type"`
			Content string `json:"content"`
		} `json:"dns_records"`
	}
	if status := apiCall(t, http.MethodGet, fmt.Sprintf("%s/%d/dns", base, created.ID), nil, &wizard); status != http.StatusOK {
		t.Fatalf("dns wizard answered %d", status)
	}
	if len(wizard.Records) == 0 || wizard.Records[0].Type != "MX" || wizard.Records[0].Content != "mx.gateway.test" {
		t.Fatalf("the wizard did not use the configured MX host: %+v", wizard.Records)
	}

	if status := apiCall(t, http.MethodPost, fmt.Sprintf("%s/%d/check", base, created.ID), nil, nil); status != http.StatusOK {
		t.Fatalf("domain check answered %d", status)
	}
	var domains []struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if status := apiCall(t, http.MethodGet, base, nil, &domains); status != http.StatusOK {
			t.Fatalf("list domains answered %d", status)
		}
		if len(domains) == 1 && domains[0].Status == "active" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the domain did not verify through the configured resolver: %+v", domains)
		}
		time.Sleep(100 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("shutdown returned %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return after cancel")
	}
}
