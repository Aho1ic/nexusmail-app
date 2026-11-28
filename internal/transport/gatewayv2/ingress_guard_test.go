package gatewayv2

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
)

func guardedRouter(guard *IngressGuard, status func() int) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/ingress", guard.Middleware(), func(c *gin.Context) { c.Status(status()) })
	return router
}

func postFrom(router *gin.Engine, source string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/ingress", nil)
	request.RemoteAddr = source + ":40000"
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

// TestTheMiddlewareNeverRefusesASource: the middleware guards an endpoint that cannot authenticate a
// request before reading it (the v1 webhook), so its own sender is as unverifiable as anyone sharing its
// egress address. Refusing a source after failures would hand that address's lock to anyone; only the
// signed v2 handler, which can tell an authenticated request from its headers, keeps a failure budget
// (tests/integration/ingress_guard_test.go).
func TestTheMiddlewareNeverRefusesASource(t *testing.T) {
	guard := NewIngressGuard(IngressGuardConfig{MaxFailures: 3})
	status := http.StatusUnauthorized
	router := guardedRouter(guard, func() int { return status })
	for i := range 50 {
		if code := postFrom(router, "203.0.113.5").Code; code != http.StatusUnauthorized {
			t.Fatalf("request %d from a failing source = %d, want the handler's own 401", i, code)
		}
	}
	status = http.StatusOK
	if code := postFrom(router, "203.0.113.5").Code; code != http.StatusOK {
		t.Fatalf("a source was refused after its failures: %d", code)
	}
}

// TestTheIngressGuardBoundsConcurrentReads: the body is buffered before it can be verified, so the number of
// deliveries in flight is what bounds the memory an unsigned flood can claim.
func TestTheIngressGuardBoundsConcurrentReads(t *testing.T) {
	guard := NewIngressGuard(IngressGuardConfig{MaxConcurrent: 1})
	release := make(chan struct{})
	entered := make(chan struct{})
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/ingress", guard.Middleware(), func(c *gin.Context) {
		close(entered)
		<-release
		c.Status(http.StatusOK)
	})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		postFrom(router, "198.51.100.1")
	}()
	<-entered
	busy := postFrom(router, "198.51.100.2")
	close(release)
	wg.Wait()
	if busy.Code != http.StatusServiceUnavailable || busy.Header().Get("Retry-After") == "" {
		t.Fatalf("a delivery beyond the concurrency bound = %d (Retry-After %q), want 503 with Retry-After",
			busy.Code, busy.Header().Get("Retry-After"))
	}
}
