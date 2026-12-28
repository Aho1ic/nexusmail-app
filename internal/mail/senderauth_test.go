package mail

import "testing"

var gmailIDs = []string{"mx.google.com"}
var icloudIDs = []string{".icloud.com"}

// gmailTrace is the shape of the top of a message Gmail received: its own internal hop, the MX hop, then its
// results below that hop's Received field, then the message's own header fields.
func gmailTrace(results string) string {
	return "Delivered-To: me@gmail.com\r\n" +
		"Received: by 2002:a05:6000:1:b0:1 with SMTP id x; Thu, 17 Dec 2026 01:02:03 -0800 (PST)\r\n" +
		"ARC-Authentication-Results: i=1; mx.google.com; dkim=pass header.i=@paypal.com\r\n" +
		"Return-Path: <bounce@paypal.com>\r\n" +
		"Received: from mx1.paypal.com (mx1.paypal.com. [1.2.3.4]) by mx.google.com with ESMTPS id y; Thu, 17 Dec 2026 01:02:02 -0800 (PST)\r\n" +
		"Received-SPF: pass (google.com: domain of bounce@paypal.com designates 1.2.3.4 as permitted sender) client-ip=1.2.3.4;\r\n" +
		results
}

// icloudTrace is the top of a message iCloud received: one Authentication-Results field per check.
func icloudTrace(results ...string) string {
	trace := "Received: from relay.test by mx.icloud.com; now\r\n"
	for _, result := range results {
		trace += "Authentication-Results: " + result + "\r\n"
	}
	return trace
}

const paypalBody = "From: PayPal <service@paypal.com>\r\nTo: me@gmail.com\r\nSubject: Receipt\r\n\r\nThanks\r\n"

func TestReceiverSenderAuth(t *testing.T) {
	gmailPass := "Authentication-Results: mx.google.com;\r\n" +
		"       dkim=pass header.i=@paypal.com header.s=pp-dkim1 header.b=abc;\r\n" +
		"       spf=pass (google.com: domain of bounce@paypal.com designates 1.2.3.4 as permitted sender) smtp.mailfrom=bounce@paypal.com;\r\n" +
		"       dmarc=pass (p=REJECT sp=REJECT dis=NONE) header.from=paypal.com\r\n"
	cases := []struct {
		name     string
		raw      string
		trusted  []string
		verified string
		failed   bool
	}{
		{name: "Gmail's DMARC pass", raw: gmailTrace(gmailPass) + paypalBody, trusted: gmailIDs, verified: "paypal.com"},
		{name: "a provider not trusted to write results", raw: gmailTrace(gmailPass) + paypalBody, trusted: nil},
		{name: "another authserv-id on top", raw: gmailTrace("Authentication-Results: mx.elsewhere.test; dmarc=pass header.from=paypal.com\r\n") + paypalBody,
			trusted: gmailIDs},
		{name: "a DKIM pass of the From domain's parent", raw: gmailTrace("Authentication-Results: mx.google.com; dkim=pass header.d=paypal.com\r\n") +
			"From: PayPal <service@mail.paypal.com>\r\nSubject: x\r\n\r\nx", trusted: gmailIDs, verified: "mail.paypal.com"},
		{name: "a DKIM pass of another domain", raw: gmailTrace("Authentication-Results: mx.google.com; dkim=pass header.d=sendgrid.net; dmarc=none header.from=paypal.com\r\n") + paypalBody,
			trusted: gmailIDs},
		{name: "a DKIM pass of a subdomain does not speak for its parent", raw: gmailTrace("Authentication-Results: mx.google.com; dkim=pass header.d=mail.paypal.com\r\n") + paypalBody,
			trusted: gmailIDs},
		{name: "a DKIM pass by a public suffix", raw: gmailTrace("Authentication-Results: mx.google.com; dkim=pass header.d=co.uk\r\n") +
			"From: x <a@shop.co.uk>\r\n\r\nx", trusted: gmailIDs},
		{name: "SPF alone", raw: gmailTrace("Authentication-Results: mx.google.com; spf=pass smtp.mailfrom=bounce@paypal.com\r\n") + paypalBody,
			trusted: gmailIDs},
		{name: "DMARC fail", raw: gmailTrace("Authentication-Results: mx.google.com; dkim=pass header.d=other.test; dmarc=fail (p=NONE) header.from=paypal.com\r\n") + paypalBody,
			trusted: gmailIDs, failed: true},
		{name: "DMARC of another domain", raw: gmailTrace("Authentication-Results: mx.google.com; dmarc=pass header.from=evil.test\r\n") + paypalBody,
			trusted: gmailIDs},
		{name: "two From addresses", raw: gmailTrace(gmailPass) + "From: a@paypal.com, b@evil.test\r\nSubject: x\r\n\r\nx", trusted: gmailIDs},
		{name: "two From fields", raw: gmailTrace(gmailPass) + "From: a@paypal.com\r\nFrom: b@evil.test\r\n\r\nx", trusted: gmailIDs},
		{name: "a result the sender wrote below the message's own fields",
			raw: "Received: from x by mx.google.com; now\r\n" + "From: PayPal <service@paypal.com>\r\n" +
				"Authentication-Results: mx.google.com; dmarc=pass header.from=paypal.com\r\nSubject: x\r\n\r\nx", trusted: gmailIDs},
		{name: "an older hop's pass below the provider's own empty result",
			raw: gmailTrace("Authentication-Results: mx.google.com; none\r\nReceived: from relay.test by mx.example; now\r\n"+
				"Authentication-Results: mx.google.com; dmarc=pass header.from=paypal.com\r\n") + paypalBody, trusted: gmailIDs},
		{name: "a malformed newest result does not expose an older one",
			raw: gmailTrace("Authentication-Results: mx.google.com; dmarc=pass (unclosed header.from=paypal.com\r\n"+
				"Received: from relay.test by mx.example; now\r\nAuthentication-Results: mx.google.com; dmarc=pass header.from=paypal.com\r\n") + paypalBody,
			trusted: gmailIDs},
		{name: "a property inside a comment counts for nothing",
			raw: gmailTrace("Authentication-Results: mx.google.com; dmarc=pass (header.from=paypal.com) header.from=evil.test\r\n") + paypalBody, trusted: gmailIDs},
		{name: "a duplicate property", raw: gmailTrace("Authentication-Results: mx.google.com; dmarc=pass header.from=paypal.com header.from=evil.test\r\n") + paypalBody,
			trusted: gmailIDs},
		{name: "Outlook's results have no authserv-id", raw: "Received: from x by outlook.com; now\r\n" +
			"Authentication-Results: spf=pass (sender IP is 1.2.3.4) smtp.mailfrom=paypal.com; dkim=pass (signature was verified) header.d=paypal.com;dmarc=pass action=none header.from=paypal.com;\r\n" + paypalBody,
			trusted: []string{"outlook.com"}},
		{name: "iCloud writes one field per check under its own names",
			raw: "Received: from mx.paypal.com by mx.icloud.com; now\r\n" +
				"Authentication-Results: bimi.icloud.com; bimi=skipped reason=\"insufficient dmarc\"\r\n" +
				"Authentication-Results: dmarc.icloud.com; dmarc=pass header.from=paypal.com\r\n" +
				"Authentication-Results: dkim-verifier.icloud.com; dkim=pass (2048-bit key) header.d=paypal.com header.i=@paypal.com header.b=abc\r\n" +
				"Received: from relay by mx.paypal.com; now\r\n" + paypalBody, trusted: icloudIDs, verified: "paypal.com"},
		{name: "iCloud's names do not cover a look-alike", raw: "Received: from x by y; now\r\n" +
			"Authentication-Results: evil-icloud.com; dmarc=pass header.from=paypal.com\r\n" + paypalBody, trusted: icloudIDs},
		// The sender's own first line sits directly below the provider's field, so it lands in the same group.
		{name: "a pass forged directly below Gmail's own dmarc=none",
			raw: gmailTrace("Authentication-Results: mx.google.com; spf=softfail smtp.mailfrom=x@evil.test; dmarc=none header.from=paypal.com\r\n"+
				"Authentication-Results: mx.google.com; dmarc=pass header.from=paypal.com\r\n") + paypalBody, trusted: gmailIDs},
		{name: "a pass forged below a Gmail field that does not mention the check",
			raw: gmailTrace("Authentication-Results: mx.google.com; spf=softfail smtp.mailfrom=x@evil.test\r\n"+
				"Authentication-Results: mx.google.com; dkim=pass header.d=paypal.com; dmarc=pass header.from=paypal.com\r\n") + paypalBody, trusted: gmailIDs},
		{name: "a failure forged below Gmail's pass changes nothing",
			raw:     gmailTrace(gmailPass+"Authentication-Results: mx.google.com; dmarc=fail header.from=paypal.com\r\n") + paypalBody,
			trusted: gmailIDs, verified: "paypal.com"},
		{name: "a malformed field below Gmail's DMARC fail does not hide it",
			raw: gmailTrace("Authentication-Results: mx.google.com; dmarc=fail header.from=paypal.com\r\n"+
				"Authentication-Results: mx.google.com; dmarc=pass (unclosed\r\n") + paypalBody, trusted: gmailIDs, failed: true},
		{name: "two DKIM signatures in Gmail's one field",
			raw:     gmailTrace("Authentication-Results: mx.google.com; dkim=pass header.i=@sendgrid.net; dkim=pass header.i=@paypal.com\r\n") + paypalBody,
			trusted: gmailIDs, verified: "paypal.com"},
		{name: "passes forged below iCloud's own dmarc=none and failed DKIM",
			raw: icloudTrace("dmarc.icloud.com; dmarc=none header.from=paypal.com", "dkim-verifier.icloud.com; dkim=fail header.d=paypal.com",
				"dmarc.icloud.com; dmarc=pass header.from=paypal.com", "dkim-verifier.icloud.com; dkim=pass header.d=paypal.com") + paypalBody,
			trusted: icloudIDs},
		{name: "a pass forged under a new iCloud name",
			raw:     icloudTrace("dmarc.icloud.com; dmarc=none header.from=paypal.com", "extra.icloud.com; dmarc=pass header.from=paypal.com") + paypalBody,
			trusted: icloudIDs},
		{name: "a malformed field below iCloud's DMARC fail does not hide it",
			raw:     icloudTrace("dmarc.icloud.com; dmarc=fail header.from=paypal.com", "dkim-verifier.icloud.com; dkim=pass (unclosed") + paypalBody,
			trusted: icloudIDs, failed: true},
		{name: "a foreign field among iCloud's leaves the sender unverified",
			raw: icloudTrace("dmarc.icloud.com; dmarc=pass header.from=paypal.com", "mx.elsewhere.test; spf=pass") + paypalBody, trusted: icloudIDs},
		{name: "a quoted, upper-case, root-dotted From domain in the result",
			raw: gmailTrace("Authentication-Results: mx.google.com; dmarc=pass header.from=\"PayPal.com.\"\r\n") + paypalBody, trusted: gmailIDs, verified: "paypal.com"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ReceiverSenderAuth([]byte(tc.raw), tc.trusted)
			if got.VerifiedDomain != tc.verified || got.DMARCFailed != tc.failed {
				t.Fatalf("got %+v, want verified %q failed %v", got, tc.verified, tc.failed)
			}
		})
	}
}
