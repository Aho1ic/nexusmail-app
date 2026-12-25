package gatewayv2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
)

// The inbound self-test: a signed delivery to one configured address is answered like an accepted one and leaves only
// its arrival time.

const probeAddress = "inbound-check@temp.example"

// fakeProbe keeps the arrivals it was told, in order.
type fakeProbe struct {
	arrivals []int64
	fail     error
}

func (f *fakeProbe) RecordInboundProbe(_ context.Context, atMs int64) error {
	if f.fail != nil {
		return f.fail
	}
	f.arrivals = append(f.arrivals, atMs)
	return nil
}

func (f *fakeProbe) InboundProbeAt(context.Context) (int64, error) {
	if f.fail != nil || len(f.arrivals) == 0 {
		return 0, f.fail
	}
	return f.arrivals[len(f.arrivals)-1], nil
}

// askedTenants is a store that only knows no address, and says when it was asked. Any other method panics.
type askedTenants struct {
	ports.GatewayTenantStore
	asked *int
}

func (a askedTenants) ResolveRecipient(context.Context, string) (domain.TenantMailbox, error) {
	*a.asked++
	return domain.TenantMailbox{}, ports.NotFoundf("unknown recipient")
}

// signedTo signs a delivery to a recipient, with a nonce and a delivery id of its own.
func signedTo(t *testing.T, nowMs int64, recipient string, serial byte, body []byte) Headers {
	t.Helper()
	sum := sha256.Sum256(body)
	h := Headers{
		KeyID: "k1", Timestamp: strconv.FormatInt(nowMs, 10),
		Nonce:        base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{serial}, MinNonceBytes)),
		DeliveryID:   "delivery-" + strconv.Itoa(int(serial)),
		EnvelopeFrom: RFC3986Encode("sender@example.invalid"), EnvelopeTo: RFC3986Encode(recipient),
	}
	h.Signature = SignCanonical([]byte(testSecret), CanonicalInput{
		KeyID: h.KeyID, Timestamp: h.Timestamp, Nonce: h.Nonce, DeliveryID: h.DeliveryID,
		EnvelopeFrom: h.EnvelopeFrom, EnvelopeTo: h.EnvelopeTo, BodyHash: hex.EncodeToString(sum[:]),
	})
	return h
}

func probeReceiver(t *testing.T, nowMs int64, probe *fakeProbe) (*Receiver, *int) {
	t.Helper()
	asked := 0
	receiver, err := NewReceiver(newTestVerifier(t, nowMs), askedTenants{asked: &asked}, nil, nil,
		ReceiverConfig{ProbeAddress: probeAddress, Probe: probe})
	if err != nil {
		t.Fatalf("build the receiver: %v", err)
	}
	return receiver, &asked
}

var probeBody = []byte("Subject: check\r\n\r\ncheck")

func TestTheSelfTestIsVerifiedBeforeItCounts(t *testing.T) {
	nowMs := time.Now().UnixMilli()
	forged := signedTo(t, nowMs, probeAddress, 1, probeBody)
	forged.Signature = signedTo(t, nowMs, "someone@temp.example", 1, probeBody).Signature
	stale := signedTo(t, nowMs-MaxClockSkew.Milliseconds()-1, probeAddress, 2, probeBody)
	for name, headers := range map[string]Headers{"a forged signature": forged, "a stale timestamp": stale} {
		probe := &fakeProbe{}
		receiver, _ := probeReceiver(t, nowMs, probe)
		if _, err := receiver.Deliver(context.Background(), headers, probeBody, nowMs); !errors.Is(err, ports.ErrUnauthorized) {
			t.Errorf("%s: err = %v, want unauthorized", name, err)
		}
		if len(probe.arrivals) != 0 {
			t.Errorf("%s was recorded as an arrival", name)
		}
	}

	probe := &fakeProbe{}
	receiver, _ := probeReceiver(t, nowMs, probe)
	captured := signedTo(t, nowMs, probeAddress, 3, probeBody)
	if _, err := receiver.Deliver(context.Background(), captured, probeBody, nowMs); err != nil {
		t.Fatalf("the first delivery: %v", err)
	}
	if _, err := receiver.Deliver(context.Background(), captured, probeBody, nowMs+1); !errors.Is(err, ports.ErrConflict) {
		t.Errorf("a replayed nonce: err = %v, want a conflict", err)
	}
	if len(probe.arrivals) != 1 {
		t.Errorf("arrivals = %v; a replay must not make the way in look alive", probe.arrivals)
	}
}

func TestOnlyTheConfiguredAddressIsTheSelfTest(t *testing.T) {
	nowMs := time.Now().UnixMilli()
	probe := &fakeProbe{}
	receiver, asked := probeReceiver(t, nowMs, probe)
	serial := byte(0)
	deliver := func(recipient string) error {
		serial++
		_, err := receiver.Deliver(context.Background(), signedTo(t, nowMs, recipient, serial, probeBody), probeBody, nowMs)
		return err
	}
	for _, recipient := range []string{
		"inbound-check2@temp.example", "x-inbound-check@temp.example", "inbound-check@other.example",
		"inbound-check@sub.temp.example", "inbound-check+tag@temp.example",
	} {
		if err := deliver(recipient); !errors.Is(err, ports.ErrNotFound) {
			t.Errorf("%s: err = %v, want the ordinary unknown recipient", recipient, err)
		}
	}
	if len(probe.arrivals) != 0 || *asked != 5 {
		t.Fatalf("arrivals = %v, lookups = %d; want none and 5", probe.arrivals, *asked)
	}
	for _, recipient := range []string{probeAddress, "Inbound-CHECK@Temp.Example"} {
		if err := deliver(recipient); err != nil {
			t.Errorf("%s: %v", recipient, err)
		}
	}
	// No lookup, and every other store method panics in this double: the self-test touches no tenant row at all.
	if len(probe.arrivals) != 2 || *asked != 5 {
		t.Errorf("arrivals = %v, lookups = %d; want 2 and still 5", probe.arrivals, *asked)
	}
}

func TestTheSelfTestIsAnsweredLikeAnAcceptedDelivery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	nowMs := time.Now().UnixMilli()
	probe := &fakeProbe{}
	receiver, _ := probeReceiver(t, nowMs, probe)
	router := gin.New()
	router.POST(CanonicalPath, IngressHandler(receiver, nil))
	post := func(serial byte) *httptest.ResponseRecorder {
		headers := signedTo(t, nowMs, probeAddress, serial, probeBody)
		request := httptest.NewRequest(http.MethodPost, CanonicalPath, bytes.NewReader(probeBody))
		for name, value := range map[string]string{
			"X-Nexus-Key-Id": headers.KeyID, "X-Nexus-Timestamp-Ms": headers.Timestamp, "X-Nexus-Nonce": headers.Nonce,
			"X-Nexus-Delivery-Id": headers.DeliveryID, "X-Nexus-Envelope-From": headers.EnvelopeFrom,
			"X-Nexus-Envelope-To": headers.EnvelopeTo, "X-Nexus-Signature": headers.Signature,
		} {
			request.Header.Set(name, value)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}

	response := post(1)
	var body map[string]any
	_ = json.Unmarshal(response.Body.Bytes(), &body)
	if response.Code != http.StatusOK || body["status"] != "accepted" || body["delivery_id"] != "delivery-1" || body["replayed"] != false || len(body) != 3 {
		t.Fatalf("answer = %d %s, want an accepted delivery's", response.Code, response.Body.String())
	}
	if len(probe.arrivals) != 1 || probe.arrivals[0] < nowMs {
		t.Fatalf("arrivals = %v, want the time it reached the gateway", probe.arrivals)
	}

	// An arrival that could not be written down is not accepted, so the sender keeps trying.
	probe.fail = errors.New("the database is down")
	if response := post(2); response.Code != http.StatusInternalServerError {
		t.Errorf("an unrecorded arrival = %d, want 500", response.Code)
	}
}

func TestASelfTestNeedsAStoreAndIsOffByDefault(t *testing.T) {
	nowMs := time.Now().UnixMilli()
	asked := 0
	if _, err := NewReceiver(newTestVerifier(t, nowMs), askedTenants{asked: &asked}, nil, nil, ReceiverConfig{ProbeAddress: probeAddress}); err == nil {
		t.Error("a self-test with nowhere to keep its arrival was accepted")
	}
	probe := &fakeProbe{}
	receiver, err := NewReceiver(newTestVerifier(t, nowMs), askedTenants{asked: &asked}, nil, nil, ReceiverConfig{Probe: probe})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := receiver.Deliver(context.Background(), signedTo(t, nowMs, probeAddress, 1, probeBody), probeBody, nowMs); !errors.Is(err, ports.ErrNotFound) || len(probe.arrivals) != 0 {
		t.Errorf("without an address: err = %v, arrivals = %v; want an ordinary unknown recipient", err, probe.arrivals)
	}
}
