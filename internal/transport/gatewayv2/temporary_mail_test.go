package gatewayv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/domain"
	"nexusmail/internal/ports"
	"nexusmail/internal/repository/sqlite"
	"nexusmail/internal/service/tempmail"
)

// Closing temporary mail from the console: a routes document whose temporary_mail section stops new mailboxes. What
// matters is what goes on while it is closed, what a refusal costs, and that nothing but a verified document of this
// node closes anything.

const (
	closedNotice   = "临时邮箱正在维护，预计今晚恢复。"
	closedDocument = `{"nodes":[],"temporary_mail":{"accept_new":false,"notice":"` + closedNotice + `"}}`
	openDocument   = `{"nodes":[],"temporary_mail":{"accept_new":true,"notice":""}}`
	silentDocument = `{"nodes":[]}`
)

// closing is the official data plane over a real store, following a control plane that publishes what a test says.
type closing struct {
	t        *testing.T
	stub     *controlStub
	store    *sqlite.Store
	service  *tempmail.Service
	client   *ConfigClient
	domainID int64
}

func newClosing(t *testing.T, document string) *closing {
	t.Helper()
	gin.SetMode(gin.TestMode)
	store := mountTestStore(t)
	record := &domain.TempDomain{Domain: "temp.example", Status: "active", Ingress: "direct", SupportsSingle: true}
	if err := store.CreateTempDomain(context.Background(), record); err != nil {
		t.Fatalf("seed the domain: %v", err)
	}
	service := tempmail.NewService(store, nil, nil, tempmail.ServiceConfig{})
	service.SetTenantStore(store)
	stub := newControlStub(t, 1, document)
	c := &closing{
		t: t, stub: stub, store: store, service: service,
		client: newTestConfigClient(t, stub, store), domainID: record.ID,
	}
	c.sync()
	return c
}

// publish puts a new version in force and lets the node pick it up.
func (c *closing) publish(document string) {
	c.t.Helper()
	c.stub.version++
	c.stub.body = []byte(document)
	c.stub.signature = signConfig(c.stub.version, c.stub.body)
	c.sync()
}

func (c *closing) sync() {
	c.t.Helper()
	if _, err := c.client.SyncOnce(context.Background()); err != nil {
		c.t.Fatalf("sync: %v", err)
	}
}

func (c *closing) principal() domain.GatewayPrincipal {
	now := time.Now().UnixMilli()
	principal := officialTestPrincipal()
	principal.ServerTimeMs = now
	principal.Entitlement.Day = tempmail.UTCDay(now)
	return principal
}

func (c *closing) router(change func(*RouterDeps)) *gin.Engine {
	deps := RouterDeps{
		Tenants: c.store, Service: c.service, DomainRepo: c.store,
		Principal:     stubPrincipal{principal: c.principal()},
		TemporaryMail: c.client.TemporaryMail,
	}
	if change != nil {
		change(&deps)
	}
	router := gin.New()
	Mount(router.Group(""), deps)
	return router
}

func (c *closing) create(router *gin.Engine, key string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/api/gateway/v2/mailboxes",
		strings.NewReader(`{"domain_id":"`+strconv.FormatInt(c.domainID, 10)+`","entitlement_source":"free_daily"}`))
	request.Header.Set("Content-Type", "application/json")
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

func (c *closing) get(router *gin.Engine, path string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/gateway/v2"+path, nil))
	return recorder
}

// spentNothing fails the test when the owner has a mailbox or a used unit.
func (c *closing) spentNothing() {
	c.t.Helper()
	mailboxes, err := c.store.ListTenantMailboxes(context.Background(), "owner-1")
	if err != nil || len(mailboxes) != 0 {
		c.t.Errorf("mailboxes = %d, err %v; want none", len(mailboxes), err)
	}
	ledger, err := c.service.QuotaLedger(context.Background(), "owner-1", tempmail.UTCDay(time.Now().UnixMilli()))
	if err != nil || len(ledger) != 0 {
		c.t.Errorf("ledger = %+v, err %v; want nothing spent", ledger, err)
	}
}

func wantClosed(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	var body struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	_ = json.Unmarshal(response.Body.Bytes(), &body)
	if response.Code != http.StatusServiceUnavailable || body.Error.Code != "temporary_mail_closed" || body.Error.Message != closedNotice {
		t.Fatalf("answer = %d %s, want 503 temporary_mail_closed with the notice", response.Code, response.Body.String())
	}
}

// createdMailbox is the id a 201 answered with.
func createdMailbox(t *testing.T, response *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Mailbox struct {
			ID string `json:"id"`
		} `json:"mailbox"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusCreated || body.Mailbox.ID == "" {
		t.Fatalf("create = %d %s, want 201 with a mailbox", response.Code, response.Body.String())
	}
	return body.Mailbox.ID
}

func TestAClosedServiceAnswersACreateWithTheNoticeAndSpendsNothing(t *testing.T) {
	c := newClosing(t, closedDocument)
	router := c.router(nil)
	wantClosed(t, c.create(router, ""))
	// A key nobody has used is a new mailbox like any other.
	wantClosed(t, c.create(router, "never-used"))
	c.spentNothing()

	c.publish(openDocument)
	createdMailbox(t, c.create(router, ""))
}

// A person whose app lost the answer to a create sends it again; the mailbox they already have is the answer, closed
// or not, and the store's other answers about the key stay what they were.
func TestAClosedServiceStillAnswersAnEarlierCreate(t *testing.T) {
	c := newClosing(t, openDocument)
	router := c.router(nil)
	id := createdMailbox(t, c.create(router, "first"))
	c.publish(closedDocument)

	if again := createdMailbox(t, c.create(router, "first")); again != id {
		t.Fatalf("the repeated create answered mailbox %s, want %s", again, id)
	}
	mailboxID, _ := strconv.ParseInt(id, 10, 64)
	if err := c.store.DeleteTenantMailbox(context.Background(), "owner-1", mailboxID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if gone := c.create(router, "first"); gone.Code != http.StatusGone {
		t.Fatalf("a key whose mailbox is gone = %d %s, want 410", gone.Code, gone.Body.String())
	}
	wantClosed(t, c.create(router, "second"))
}

// lookupFails is a store that cannot say whether a key was used.
type lookupFails struct{ ports.GatewayTenantStore }

func (lookupFails) LookupIdempotentMailbox(context.Context, string, string) (domain.TenantMailbox, error) {
	return domain.TenantMailbox{}, errors.New("the database is down")
}

func TestAKeyThatCannotBeLookedUpMakesNoMailboxWhileClosed(t *testing.T) {
	c := newClosing(t, closedDocument)
	router := c.router(func(deps *RouterDeps) { deps.Tenants = lookupFails{c.store} })
	if response := c.create(router, "first"); response.Code != http.StatusInternalServerError {
		t.Fatalf("create = %d %s, want 500", response.Code, response.Body.String())
	}
	c.spentNothing()
}

func TestTheNoticeIsAnsweredEvenWhenThePlanCannotBeRead(t *testing.T) {
	c := newClosing(t, closedDocument)
	principal := c.principal()
	principal.Entitlement.Unavailable = true
	wantClosed(t, c.create(c.router(func(deps *RouterDeps) { deps.Principal = stubPrincipal{principal: principal} }), ""))
}

func TestMailboxesThatExistGoOnWhileClosed(t *testing.T) {
	c := newClosing(t, openDocument)
	router := c.router(nil)
	id := createdMailbox(t, c.create(router, ""))
	c.publish(closedDocument)

	for _, path := range []string{"/mailboxes", "/mailboxes/" + id, "/mailboxes/" + id + "/messages", "/me/entitlements"} {
		if response := c.get(router, path); response.Code != http.StatusOK {
			t.Errorf("GET %s while closed = %d %s", path, response.Code, response.Body.String())
		}
	}
	mailboxID, _ := strconv.ParseInt(id, 10, 64)
	mailbox, err := c.store.GetTenantMailbox(context.Background(), "owner-1", mailboxID)
	if err != nil {
		t.Fatal(err)
	}
	nowMs := time.Now().UnixMilli()
	receiver, err := NewReceiver(newTestVerifier(t, nowMs), c.store, nil, nil, ReceiverConfig{})
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("Subject: Hello\r\n\r\nWorld")
	result, err := receiver.Deliver(context.Background(), signedTo(t, nowMs, mailbox.Address, 1, body), body, nowMs)
	if err != nil || !result.Accepted || result.MessageID == 0 {
		t.Fatalf("a delivery while closed = %+v, %v; want it stored", result, err)
	}
}

func TestCapabilitiesCarryTheMaintenanceOfTheDocumentInForce(t *testing.T) {
	type maintenance struct {
		AcceptNew *bool   `json:"accept_new"`
		Notice    *string `json:"notice"`
	}
	c := newClosing(t, silentDocument)
	router := c.router(nil)
	read := func(router *gin.Engine) *maintenance {
		t.Helper()
		var body struct {
			Capabilities struct {
				Receive bool `json:"receive"`
			} `json:"capabilities"`
			Maintenance *maintenance `json:"maintenance"`
		}
		response := c.get(router, "/capabilities")
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK {
			t.Fatalf("capabilities = %d %s", response.Code, response.Body.String())
		}
		if !body.Capabilities.Receive {
			t.Error("receive is false: an app would hide the mailboxes that go on receiving")
		}
		return body.Maintenance
	}

	if got := read(router); got != nil {
		t.Errorf("a document without the section reports %+v, want nothing", got)
	}
	c.publish(closedDocument)
	if got := read(router); got == nil || got.AcceptNew == nil || *got.AcceptNew || got.Notice == nil || *got.Notice != closedNotice {
		t.Errorf("maintenance while closed = %+v", got)
	}
	c.publish(openDocument)
	if got := read(router); got == nil || got.AcceptNew == nil || !*got.AcceptNew || got.Notice == nil {
		t.Errorf("maintenance while open = %+v", got)
	}
	// The section says nothing about a node of someone's own, nor to a gateway that follows no configuration.
	c.publish(closedDocument)
	own := c.principal()
	own.Deployment = domain.DeploymentSelfHosted
	if got := read(c.router(func(deps *RouterDeps) { deps.Principal = stubPrincipal{principal: own} })); got != nil {
		t.Errorf("a self-hosted node reports %+v", got)
	}
	if got := read(c.router(func(deps *RouterDeps) { deps.TemporaryMail = nil })); got != nil {
		t.Errorf("a gateway without the config client reports %+v", got)
	}
}

func TestCreatingIsUnchangedWhereNothingWasPublished(t *testing.T) {
	c := newClosing(t, silentDocument)
	createdMailbox(t, c.create(c.router(nil), ""))

	closed := newClosing(t, closedDocument)
	createdMailbox(t, closed.create(closed.router(func(deps *RouterDeps) { deps.TemporaryMail = nil }), ""))
	own := closed.principal()
	own.OwnerID, own.Deployment = "node-owner", domain.DeploymentSelfHosted
	createdMailbox(t, closed.create(closed.router(func(deps *RouterDeps) { deps.Principal = stubPrincipal{principal: own} }), ""))
}

// A restart during a control-plane outage: all the node knows is the version it stored.
func TestARestartKeepsTemporaryMailClosed(t *testing.T) {
	c := newClosing(t, closedDocument)
	c.stub.server.Close()
	restarted := newTestConfigClient(t, c.stub, c.store)
	if err := restarted.Restore(context.Background()); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if _, err := restarted.SyncOnce(context.Background()); err == nil {
		t.Fatal("the control plane answered; this test needs it down")
	}
	wantClosed(t, c.create(c.router(func(deps *RouterDeps) { deps.TemporaryMail = restarted.TemporaryMail }), ""))
}

func TestRestoreActsOnlyOnAStoredVersionThatVerifies(t *testing.T) {
	stub := newControlStub(t, 1, closedDocument)
	for name, signature := range map[string]string{
		"nothing stored":      "",
		"a changed signature": signConfig(1, []byte(openDocument)),
	} {
		applier := newFakeApplier()
		if signature != "" {
			applier.applied["routes"] = ports.AppliedConfig{Kind: "routes", Version: 1, Body: []byte(closedDocument), Signature: signature}
		}
		client := newTestConfigClient(t, stub, applier)
		if err := client.Restore(context.Background()); err != nil {
			t.Errorf("%s: restore = %v", name, err)
		}
		if section, published := client.TemporaryMail(); published {
			t.Errorf("%s: the node acts on %+v", name, section)
		}
	}
}

func TestADocumentThisNodeDidNotApplyClosesNothing(t *testing.T) {
	forged := newControlStub(t, 1, closedDocument)
	forged.signature = signConfig(1, []byte(openDocument))
	unsaved := newFakeApplier()
	unsaved.failSave = errors.New("the disk is full")
	for name, client := range map[string]*ConfigClient{
		"a signature that does not verify": newTestConfigClient(t, forged, newFakeApplier()),
		"a version that was not stored":    newTestConfigClient(t, newControlStub(t, 1, closedDocument), unsaved),
	} {
		if _, err := client.SyncOnce(context.Background()); err == nil {
			t.Errorf("%s: the sync reported success", name)
		}
		if section, published := client.TemporaryMail(); published {
			t.Errorf("%s: the node acts on %+v", name, section)
		}
	}
}

// The sync worker writes the section while requests read it; the race detector is what checks this one.
func TestTheSectionIsReadWhileASyncReplacesIt(t *testing.T) {
	client := newTestConfigClient(t, newControlStub(t, 1, closedDocument), newFakeApplier())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 50 {
			client.adopt([]byte(closedDocument))
			client.adopt([]byte(silentDocument))
		}
	}()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
			if section, published := client.TemporaryMail(); published && (section.AcceptNew || section.Notice != closedNotice) {
				t.Fatalf("read half a section: %+v", section)
			}
		}
	}
}

// The self-test's name is taken: a mailbox under it would never receive anything.
func TestTheSelfTestsNameCannotBeCreated(t *testing.T) {
	c := newClosing(t, silentDocument)
	router := c.router(func(deps *RouterDeps) { deps.OwnerAdmin, deps.ReservedLocalPart = true, "inbound-check" })
	for address, want := range map[string]int{
		"inbound-check@temp.example":  http.StatusConflict,
		"Inbound-Check@other.example": http.StatusConflict,
		"inbound-check2@temp.example": http.StatusCreated,
	} {
		request := httptest.NewRequest(http.MethodPost, "/api/gateway/v2/mailboxes", strings.NewReader(
			`{"domain_id":"`+strconv.FormatInt(c.domainID, 10)+`","entitlement_source":"free_daily","address":"`+address+`"}`))
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != want {
			t.Errorf("creating %s = %d %s, want %d", address, response.Code, response.Body.String(), want)
		}
	}
}
