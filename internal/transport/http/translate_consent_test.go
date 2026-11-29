//go:build sqlite_fts5

package http

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeTranslator counts what reached it and records the last body.
type fakeTranslator struct {
	hits     atomic.Int32
	lastBody atomic.Value
	server   *httptest.Server
}

func newFakeTranslator(t *testing.T, handler func(http.ResponseWriter, *http.Request)) *fakeTranslator {
	t.Helper()
	translator := &fakeTranslator{}
	translator.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		translator.hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		translator.lastBody.Store(string(body))
		if handler != nil {
			handler(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"你好","detected_source_lang":"en"}`))
	}))
	t.Cleanup(translator.server.Close)
	return translator
}

func (h *harness) translateMessageID() int64 {
	h.t.Helper()
	fixture := h.seedFeed(1)
	return fixture.ids[0]
}

func (h *harness) disclosure() translateDisclosureJSON {
	h.t.Helper()
	response := h.do(http.MethodGet, "/api/v1/translate/disclosure", nil)
	if response.Code != http.StatusOK {
		h.t.Fatalf("disclosure = %d: %s", response.Code, response.Body.String())
	}
	return decodeBody[translateDisclosureJSON](h.t, response)
}

// TestTranslateDisclosureNamesTheRecipientWithoutItsCredentials is A01: the
// web menu sent mail to the configured endpoint without saying where.
func TestTranslateDisclosureNamesTheRecipientWithoutItsCredentials(t *testing.T) {
	h := newHarness(t)
	if d := h.disclosure(); d.Configured || d.EndpointID != "" {
		t.Fatalf("unconfigured disclosure = %+v", d)
	}
	h.server.cfg.TranslateURL = "https://user:pa55@translate.example.test:8443/v1/translate?key=sentinel-query-key"
	d := h.disclosure()
	if !d.Configured || d.Endpoint != "https://translate.example.test:8443/v1/translate?…" || d.Host != "translate.example.test" || d.Local {
		t.Fatalf("disclosure = %+v", d)
	}
	raw, _ := json.Marshal(d)
	if strings.Contains(string(raw), "pa55") || strings.Contains(string(raw), "sentinel-query-key") {
		t.Fatalf("the disclosure carries the endpoint's credentials: %s", raw)
	}
	if strings.Join(d.Fields, ",") != "text,target_lang" || d.MaxChars != maxTranslateSourceRunes {
		t.Fatalf("fields = %v, max = %d", d.Fields, d.MaxChars)
	}
	h.server.cfg.TranslateURL = "http://127.0.0.1:9000/translate"
	if !h.disclosure().Local {
		t.Fatal("a loopback endpoint is not reported as local")
	}
}

// TestTranslateSendsNothingWithoutConsentForTheCurrentEndpoint: no endpoint_id,
// or one for an endpoint that has since changed, means zero outbound requests.
func TestTranslateSendsNothingWithoutConsentForTheCurrentEndpoint(t *testing.T) {
	h := newHarness(t)
	id := h.translateMessageID()
	first := newFakeTranslator(t, nil)
	h.server.cfg.TranslateURL = first.server.URL + "/a"
	path := fmt.Sprintf("/api/v1/messages/%d/translate", id)

	h.expectError(h.do(http.MethodPost, path, map[string]string{"target_lang": "zh-CN"}), http.StatusConflict, "translate_consent_required")
	consented := h.disclosure().EndpointID

	// The operator points the gateway somewhere else; the old consent is void.
	second := newFakeTranslator(t, nil)
	h.server.cfg.TranslateURL = second.server.URL + "/b"
	h.expectError(h.do(http.MethodPost, path, map[string]string{"target_lang": "zh-CN", "endpoint_id": consented}), http.StatusConflict, "translate_consent_required")
	if first.hits.Load() != 0 || second.hits.Load() != 0 {
		t.Fatalf("outbound requests without consent: first=%d second=%d", first.hits.Load(), second.hits.Load())
	}

	response := h.do(http.MethodPost, path, map[string]string{"target_lang": "zh-CN", "endpoint_id": h.disclosure().EndpointID})
	if response.Code != http.StatusOK {
		t.Fatalf("consented translate = %d: %s", response.Code, response.Body.String())
	}
	if second.hits.Load() != 1 || first.hits.Load() != 0 {
		t.Fatalf("hits: first=%d second=%d", first.hits.Load(), second.hits.Load())
	}
	var sent map[string]string
	if err := json.Unmarshal([]byte(second.lastBody.Load().(string)), &sent); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 2 || sent["text"] == "" || sent["target_lang"] != "zh-CN" {
		t.Fatalf("sent fields = %v, want exactly the disclosed text and target_lang", sent)
	}
}

// TestTranslateCancelsTheOutboundRequestWhenTheCallerLeaves: the call ran
// under the app-level context, so leaving the message left the request to
// the translator running for up to 20 s.
func TestTranslateCancelsTheOutboundRequestWhenTheCallerLeaves(t *testing.T) {
	h := newHarness(t)
	id := h.translateMessageID()
	cancelled := make(chan struct{})
	translator := newFakeTranslator(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			close(cancelled)
		case <-time.After(10 * time.Second):
		}
	})
	h.server.cfg.TranslateURL = translator.server.URL
	endpointID := h.disclosure().EndpointID

	ctx, cancel := context.WithCancel(context.Background())
	request := jsonRequest(t, http.MethodPost, fmt.Sprintf("/api/v1/messages/%d/translate", id), map[string]string{"target_lang": "zh-CN", "endpoint_id": endpointID})
	request = request.WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.doRaw(request)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for translator.hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if translator.hits.Load() == 0 {
		t.Fatal("the translator was never reached")
	}
	cancel()
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("leaving the request did not cancel the call to the translator")
	}
	<-done
}
