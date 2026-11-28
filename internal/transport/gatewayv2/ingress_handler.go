package gatewayv2

import (
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"nexusmail/internal/ports"
)

// IngressMaxBytes is the hard read bound for the ingress body. The receiver enforces its
// own configured limit; this guard refuses an oversized body before it is buffered,
// rather than after the whole thing is in memory.
const IngressMaxBytes = 10 << 20

// ingressSignedHeaders is the exact set of headers the v2 signature covers. Each must
// appear at most once: a request with two X-Nexus-Delivery-Id values is not a delivery
// with a redundant header, it is an attempt to make the signed value and the used value
// differ, and there is no safe way to pick one. X-Nexus-Content-SHA256 is covered too: its
// value is the canonical string's body-hash line.
var ingressSignedHeaders = []string{
	"X-Nexus-Key-Id",
	"X-Nexus-Timestamp-Ms",
	"X-Nexus-Nonce",
	"X-Nexus-Delivery-Id",
	"X-Nexus-Envelope-From",
	"X-Nexus-Envelope-To",
	"X-Nexus-Signature",
	"X-Nexus-Content-SHA256",
}

// IngressHandler serves the signed inbound delivery endpoint.
//
// It lives in this package rather than in the HTTP server because two binaries serve it:
// the embedded single-user server and the standalone gateway. Keeping one implementation
// is what stops the two from drifting on header handling, and the duplicate-header rule
// in particular is not something to have two versions of.
//
// guard may be nil, which serves the endpoint unbounded (tests).
func IngressHandler(receiver *Receiver, guard *IngressGuard) gin.HandlerFunc {
	return func(c *gin.Context) {
		if receiver == nil {
			fail(c, http.StatusServiceUnavailable, "ingress_not_configured", "gateway ingress is not configured")
			return
		}
		source := c.ClientIP()
		// failed counts a failure against the source. A request that authenticated from its headers is
		// never counted: only a holder of the key can send one, so its failures say nothing about the
		// source, and counting them would let the key holder's own retries refuse the source's others.
		authenticated := false
		failed := func() {
			if guard != nil && !authenticated {
				guard.recordFailure(source)
			}
		}
		for _, name := range ingressSignedHeaders {
			if len(c.Request.Header.Values(name)) > 1 {
				failed()
				fail(c, http.StatusUnauthorized, "signature_invalid", "duplicate ingress signature header")
				return
			}
		}

		headers := Headers{
			KeyID:         c.GetHeader("X-Nexus-Key-Id"),
			Timestamp:     c.GetHeader("X-Nexus-Timestamp-Ms"),
			Nonce:         c.GetHeader("X-Nexus-Nonce"),
			DeliveryID:    c.GetHeader("X-Nexus-Delivery-Id"),
			EnvelopeFrom:  c.GetHeader("X-Nexus-Envelope-From"),
			EnvelopeTo:    c.GetHeader("X-Nexus-Envelope-To"),
			Signature:     c.GetHeader("X-Nexus-Signature"),
			ContentSHA256: c.GetHeader("X-Nexus-Content-SHA256"),
		}
		// The header-only checks run before the body is read: a request that cannot verify must not
		// cost a read of up to the body bound first.
		ok, err := receiver.Precheck(headers)
		if err != nil {
			if errors.Is(err, ports.ErrUnauthorized) {
				failed()
			}
			writeServiceError(c, err)
			return
		}
		authenticated = ok
		if guard != nil {
			release, admitted := guard.admit(c, source, authenticated)
			if !admitted {
				return
			}
			defer release()
		}

		// A declared length over the bound is refused without reading a byte of it.
		if c.Request.ContentLength > IngressMaxBytes {
			failed()
			fail(c, http.StatusRequestEntityTooLarge, "message_too_large", "message exceeds the ingress limit")
			return
		}
		body, err := io.ReadAll(io.LimitReader(c.Request.Body, IngressMaxBytes+1))
		if err != nil {
			failed()
			fail(c, http.StatusBadRequest, "invalid_request", "could not read the delivery body")
			return
		}
		if len(body) > IngressMaxBytes {
			failed()
			fail(c, http.StatusRequestEntityTooLarge, "message_too_large", "message exceeds the ingress limit")
			return
		}

		result, err := receiver.Deliver(c.Request.Context(), headers, body, time.Now().UnixMilli())
		if err != nil {
			// The receiver refuses a body over its configured bound before verifying it, so for a request
			// that did not authenticate from its headers that refusal is as unverified as a bad signature.
			if errors.Is(err, ports.ErrUnauthorized) || errors.Is(err, ports.ErrTooLarge) {
				failed()
			}
			writeServiceError(c, err)
			return
		}

		// A delivery to a closed or full mailbox is a final outcome, not an error: the
		// caller must not retry it. It is reported with the same shape as an unknown
		// recipient so a sender cannot read how many slots remain in someone's mailbox.
		if !result.Accepted {
			fail(c, http.StatusNotFound, "resource_not_found", "recipient is not accepting mail")
			return
		}
		// `replayed` tells a sender that this delivery id was already recorded and answered from its
		// receipt, so nothing new was stored. It matters because the ingress is reached by a Worker or an
		// MTA that retries on any non-2xx: without this field a redelivery is indistinguishable from a
		// first acceptance, and a sender that wants to stop retrying has no way to know it may. It is
		// deliberately outside the signed envelope — it is metadata about the response, not part of the
		// request the signature covers.
		c.JSON(http.StatusOK, gin.H{
			"status":      "accepted",
			"delivery_id": result.DeliveryID,
			"replayed":    result.Replayed,
		})
	}
}
