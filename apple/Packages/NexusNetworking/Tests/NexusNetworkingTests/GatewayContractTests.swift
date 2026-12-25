import Foundation
import Testing
import NexusCore
@testable import NexusNetworking

/// A transport that answers each path with a fixed status and body, the way the real server would.
final class CannedGatewayTransport: GatewayTransport, @unchecked Sendable {
    struct Reply {
        let status: Int
        let body: String
    }

    private let lock = NSLock()
    private let routes: [(suffix: String, reply: Reply)]
    private var seen: [URLRequest] = []

    init(_ routes: [(String, Reply)]) {
        self.routes = routes.map { (suffix: $0.0, reply: $0.1) }
    }

    var requests: [URLRequest] { lock.withLock { seen } }

    func perform(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        lock.withLock { seen.append(request) }
        let url = try #require(request.url)
        let target = url.path + (url.query.map { "?" + $0 } ?? "")
        guard let route = routes.first(where: { target.hasSuffix($0.suffix) }) else {
            Issue.record("unexpected request \(target)")
            throw PlatformError(code: .resourceNotFound, message: "no route", httpStatus: 404)
        }
        let response = try #require(HTTPURLResponse(
            url: url, statusCode: route.reply.status, httpVersion: "HTTP/1.1", headerFields: nil
        ))
        if route.reply.status >= 400 {
            // What APIClient does with a non-2xx answer: it throws, and the body never reaches a decoder.
            throw PlatformError(
                code: route.reply.status == 401 ? .authenticationRequired : .unknown,
                message: route.reply.body, httpStatus: route.reply.status
            )
        }
        return (Data(route.reply.body.utf8), response)
    }
}

/// The v2 capability document as api/gateway-v2.openapi.yaml defines it, and the legacy v1 shapes as the Go
/// server writes them (internal/ports/gateway.go, internal/domain/gateway.go). The fixtures follow
/// tests/contract/mailbox-lifecycle.json step 1 plus the schema's required fields.
@Suite("Gateway wire contracts")
struct GatewayContractTests {
    private let officialCapabilities = """
    {"instance_id":"inst-official-1","api_version":"2.0","deployment":"official",
     "auth_methods":["official_bearer"],
     "capabilities":{"receive":true,"send":false,"extend":false,"raw_export":true,"shares":false},
     "limits_version":1,"server_time_ms":1791590400000,"purchase_enabled":false}
    """
    private let selfHostedCapabilities = """
    {"instance_id":"node-7","api_version":"2.0","deployment":"self_hosted",
     "auth_methods":["owner_token"],
     "capabilities":{"receive":true,"send":false,"extend":true,"raw_export":true,"shares":true,
                     "owner_domain_admin":true,"owner_policy_admin":true},
     "limits_version":3,"server_time_ms":1791590400000,"purchase_enabled":false}
    """

    /// `/me/entitlements` with gifts, as internal/transport/gatewayv2 writes it. A gift without an expiry carries the
    /// largest int64, which must decode; one listed by a gateway whose clock has passed its expiry does not count.
    @Test func theLedgerCountsTheGiftsThatCanBeSpent() async throws {
        let transport = CannedGatewayTransport([("/me/entitlements", .init(status: 200, body: """
        {"free_quota":{"day":"2026-12-22","free_used":1,"free_limit":1,"reset_at":1798000000000},
         "manual_grants":[{"grant_id":"g-1","remaining":2,"expires_at":1797950000001},
                          {"grant_id":"g-2","remaining":1,"expires_at":9223372036854775807},
                          {"grant_id":"g-3","remaining":7,"expires_at":1797950000000}],
         "server_time_ms":1797950000000}
        """))])
        let ledger = try await GatewayClient(baseURL: URL(string: "https://gw.example/api/gateway/v2")!, transport: transport).entitlements()
        #expect(ledger.manualGrants?.map(\.grantId) == ["g-1", "g-2", "g-3"])
        #expect(ledger.giftsRemaining == 3)
    }

    /// A gateway from before gifts were reported leaves the field out.
    @Test func aLedgerWithoutGiftsStillDecodes() async throws {
        let transport = CannedGatewayTransport([("/me/entitlements", .init(status: 200, body: """
        {"free_quota":{"day":"2026-12-22","free_used":0,"free_limit":1,"reset_at":1798000000000},"server_time_ms":1797950000000}
        """))])
        let ledger = try await GatewayClient(baseURL: URL(string: "https://gw.example/api/gateway/v2")!, transport: transport).entitlements()
        #expect(ledger.manualGrants == nil)
        #expect(ledger.giftsRemaining == 0)
    }

    @Test func v2CapabilitiesDecodeTheOpenAPIShape() async throws {
        let official = GatewayClient(
            baseURL: URL(string: "https://gw.example/api/gateway/v2")!,
            transport: CannedGatewayTransport([("/capabilities", .init(status: 200, body: officialCapabilities))])
        )
        let caps = try await official.capabilities()
        #expect(caps.instanceId == "inst-official-1")
        #expect(caps.apiVersion == "2.0")
        #expect(caps.deployment == .official)
        #expect(caps.authMethods == ["official_bearer"])
        #expect(caps.capabilities == .init(receive: true, send: false, extend: false, rawExport: true, shares: false))
        #expect(caps.enforcesOfficialReadLease)

        let node = GatewayClient(
            baseURL: URL(string: "https://node.example/api/gateway/v2")!,
            transport: CannedGatewayTransport([("/capabilities", .init(status: 200, body: selfHostedCapabilities))])
        )
        let nodeCaps = try await node.capabilities()
        #expect(nodeCaps.deployment == .selfHosted)
        #expect(nodeCaps.authMethods == ["owner_token"])
        #expect(nodeCaps.capabilities.ownerDomainAdmin == true)
        #expect(!nodeCaps.enforcesOfficialReadLease)
    }

    /// A flat document (flags at the top level, no instance id) is not the contract. It must fail loudly as a
    /// decoding error, which the B face reports as a contract mismatch rather than as an empty gateway.
    @Test func aCapabilityDocumentOutsideTheContractIsAnErrorNotADefault() async throws {
        let flat = """
        {"deployment":"official","receive":true,"send":false,"extend":false,"raw_export":true,"shares":false,
         "limits_version":1,"server_time_ms":1791590400000,"purchase_enabled":false}
        """
        let client = GatewayClient(
            baseURL: URL(string: "https://gw.example/api/gateway/v2")!,
            transport: CannedGatewayTransport([("/capabilities", .init(status: 200, body: flat))])
        )
        await #expect(throws: DecodingError.self) { _ = try await client.capabilities() }
    }

    private let legacyList = """
    {"server_time":1791590400000,"items":[
      {"mailbox":{"id":7,"domain_id":1,"local_part":"x","address":"x@t.example","source":"random","label":"",
                  "expires_at":1791594000000,"extend_count":0,"created_at":1791586800000,"updated_at":1791586800000},
       "message_count":2,"unread_count":1,"latest_otp":"246810"},
      {"mailbox":{"id":8,"domain_id":1,"local_part":"keep","address":"keep@t.example","source":"manual","label":"",
                  "extend_count":0,"created_at":1791586800000,"updated_at":1791586800000},
       "message_count":0,"unread_count":0}]}
    """

    @Test func legacyMailboxListDecodesTheSummaryItems() async throws {
        let adapter = LegacyGatewayAdapter(
            baseURL: URL(string: "https://node.example")!,
            transport: CannedGatewayTransport([("/api/v1/gateway/mailboxes", .init(status: 200, body: legacyList))]),
            nowMs: { 1_791_590_400_000 }
        )
        let boxes = try await adapter.listMailboxes(status: nil)
        #expect(boxes.map(\.id) == ["7", "8"])
        #expect(boxes.map(\.address) == ["x@t.example", "keep@t.example"])
        #expect(boxes.first?.acceptedMessageCount == 2)
        #expect(boxes.first?.readUntil == 1_791_594_000_000)
        // A pinned mailbox (no expires_at) is long-lived, not expired.
        #expect(boxes.last?.status == "receiving")
    }

    @Test func legacyMessagesDecodeTheSenderTheServerWrites() async throws {
        let page = """
        {"items":[{"id":31,"mailbox_id":7,"envelope_from":"bounce@mailer.example","sender":"Example <no-reply@example.com>",
                   "from":"[{\\"Name\\":\\"Example\\",\\"Address\\":\\"no-reply@example.com\\"}]",
                   "recipients":"x@t.example","subject":"Your code","snippet":"Use 246810","otp_code":"246810",
                   "attachments_json":"[]","has_attachments":false,"size_bytes":512,"ingress":"deliver",
                   "is_read":true,"loop_detected":false,"received_at":1791590000000,"created_at":1791590000000},
                  {"id":32,"mailbox_id":7,"envelope_from":"only-envelope@mailer.example","sender":"",
                   "from":"null","recipients":"x@t.example","subject":"No header","snippet":"",
                   "attachments_json":"[]","has_attachments":true,"size_bytes":10,"ingress":"deliver",
                   "is_read":false,"loop_detected":false,"received_at":1791590100000,"created_at":1791590100000}]}
        """
        let adapter = LegacyGatewayAdapter(
            baseURL: URL(string: "https://node.example")!,
            transport: CannedGatewayTransport([("/api/v1/gateway/messages?mailbox_id=7", .init(status: 200, body: page))])
        )
        let rows = try await adapter.listMessages(mailboxID: "7")
        #expect(rows.map(\.from) == ["Example <no-reply@example.com>", "only-envelope@mailer.example"])
        #expect(rows.first?.otpCodes == ["246810"])
        #expect(rows.first?.isRead == true)
        #expect(rows.last?.hasAttachments == true)
        #expect(rows.last?.otpCodes == nil)
    }

    /// 401 and 5xx are answers about the node, not an empty node: every endpoint must surface them.
    @Test func legacyFailuresSurfaceInsteadOfReadingAsEmpty() async throws {
        let unauthorized = #"{"error":{"code":"unauthorized","message":"invalid API key","request_id":"r1"}}"#
        let broken = #"{"error":{"code":"internal_error","message":"internal server error","request_id":"r2"}}"#
        let adapter = LegacyGatewayAdapter(
            baseURL: URL(string: "https://node.example")!,
            transport: CannedGatewayTransport([
                ("/api/v1/gateway/config", .init(status: 401, body: unauthorized)),
                ("/api/v1/gateway/domains", .init(status: 500, body: broken)),
                ("/api/v1/gateway/messages?mailbox_id=7", .init(status: 401, body: unauthorized)),
            ])
        )
        await #expect(throws: PlatformError.self) { _ = try await adapter.capabilities() }
        await #expect(throws: PlatformError.self) { _ = try await adapter.domains() }
        await #expect(throws: PlatformError.self) { _ = try await adapter.listMessages(mailboxID: "7") }
    }

    @Test func legacyDomainsDecodeTheBareArray() async throws {
        let domains = """
        [{"id":1,"domain":"t.example","base_domain":"t.example","kind":"exact","ingress":"direct","status":"active",
          "supports_single":true,"supports_wildcard":false,"catch_all":false,"mx_hosts_json":"[]",
          "consecutive_failures":0,"created_at":1,"updated_at":1},
         {"id":2,"domain":"old.example","base_domain":"old.example","kind":"exact","ingress":"direct",
          "status":"disabled","supports_single":true,"supports_wildcard":false,"catch_all":false,
          "mx_hosts_json":"[]","consecutive_failures":3,"created_at":1,"updated_at":1}]
        """
        let transport = CannedGatewayTransport([("/api/v1/gateway/domains", .init(status: 200, body: domains))])
        let adapter = LegacyGatewayAdapter(baseURL: URL(string: "https://node.example/")!, transport: transport)
        let result = try await adapter.domains()
        #expect(result.map(\.id) == ["1", "2"])
        #expect(result.map(\.acceptsNew) == [true, false])
        // An origin typed with a trailing slash must not produce `//api/...`, which the router answers with 404.
        #expect(transport.requests.first?.url?.absoluteString == "https://node.example/api/v1/gateway/domains")
    }
}
