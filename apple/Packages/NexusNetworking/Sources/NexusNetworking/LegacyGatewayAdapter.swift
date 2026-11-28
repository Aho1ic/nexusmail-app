import Foundation
import NexusCore

/// Adapts an existing self-hosted NexusMail Docker — which speaks the older
/// `/api/v1/gateway/*` surface and SQLite single-user model — to the unified
/// `GatewayService` the native client consumes. Legacy mailboxes have none of the
/// official free-tier lifecycle (3-message cap, 60-second lease), so this adapter
/// maps them to a self-hosted deployment with those official-only rules switched
/// off. It never invents the official 60-second lease for a self-hosted node.
///
/// The node authenticates the instance master key (`X-API-Key`), which grants the whole instance: the transport
/// attaches it, and the setup screen labels this path as the full-access legacy protocol (§7.2 item 5).
///
/// Every wire shape below is the one the Go server writes (`internal/ports/gateway.go`,
/// `internal/domain/gateway.go`). A request that fails — 401 for a wrong key, 5xx for a broken node — is thrown,
/// never replaced by an empty value: the B face must show "the node refused" rather than "the node is empty".
public actor LegacyGatewayAdapter: GatewayService {
    private let baseURL: URL
    private let transport: GatewayTransport
    private let nowMs: @Sendable () -> Int64
    private let decoder: JSONDecoder

    /// A sentinel "effectively unlimited" far-future deadline for pinned legacy
    /// mailboxes, well within Int64 and far beyond any real retention window.
    static let farFutureMs: Int64 = 4_102_444_800_000 // 2100-01-01

    public init(baseURL: URL, transport: GatewayTransport, nowMs: @escaping @Sendable () -> Int64 = { Int64(Date().timeIntervalSince1970 * 1000) }) {
        self.baseURL = baseURL
        self.transport = transport
        self.nowMs = nowMs
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        self.decoder = decoder
    }

    // Legacy wire shapes: domain.TempMailbox, ports.TempMailboxSummary, domain.TempMessage, domain.TempDomain.
    private struct LegacyConfig: Decodable { let mxHost: String? }
    private struct LegacyMailbox: Decodable {
        let id: Int64
        let address: String
        /// Absent for a pinned (long-term) mailbox.
        let expiresAt: Int64?
        let createdAt: Int64
    }
    /// `GET /mailboxes` wraps each mailbox with its counters; the single-mailbox routes return it bare.
    private struct LegacyMailboxSummary: Decodable {
        let mailbox: LegacyMailbox
        let messageCount: Int
        let unreadCount: Int?
    }
    private struct LegacyMailboxList: Decodable { let items: [LegacyMailboxSummary] }
    private struct LegacyDomain: Decodable { let id: Int64; let domain: String; let status: String }
    private struct LegacyMessage: Decodable {
        let id: Int64
        /// The first From header address, rendered `Name <addr>` by the server.
        let sender: String?
        /// The SMTP envelope sender, which every stored message has.
        let envelopeFrom: String?
        let subject: String?
        let snippet: String?
        let otpCode: String?
        let hasAttachments: Bool?
        let isRead: Bool?
        let receivedAt: Int64
    }
    private struct LegacyMessagePage: Decodable { let items: [LegacyMessage] }
    /// `domain.TempMessage` with its content, as `GET /messages/{id}` writes it.
    private struct LegacyMessageDetail: Decodable {
        let id: Int64
        let mailboxId: Int64
        let sender: String?
        let envelopeFrom: String?
        let recipients: String?
        let subject: String?
        let bodyText: String?
        let bodyHtml: String?
        let otpCode: String?
        /// A JSON array encoded as a string; old rows hold "null" or "".
        let attachmentsJson: String?
        let isRead: Bool?
        let receivedAt: Int64
    }
    /// `mail.AttachmentHeader`: the node downloads an attachment by this index.
    private struct LegacyAttachment: Decodable {
        let index: Int
        let filename: String?
        let contentType: String?
        let sizeBytes: Int64?
        let contentId: String?
    }

    public func capabilities() async throws -> GatewayCapabilities {
        // The config read is also the credential check: a wrong key fails here, as itself.
        let config: LegacyConfig = try await get("/config")
        // The legacy routes that actually exist decide the flags: receive, extend,
        // raw export, shares and owner domain/policy admin are all served; anonymous
        // outbound is not, so send stays false.
        return GatewayCapabilities(
            instanceId: config.mxHost ?? "self-hosted",
            apiVersion: "1.legacy",
            deployment: .selfHosted,
            authMethods: ["api_key"],
            capabilities: .init(
                receive: true, send: false, extend: true, rawExport: true, shares: true,
                ownerDomainAdmin: true, ownerPolicyAdmin: true
            ),
            limitsVersion: 0,
            serverTimeMs: nowMs(),
            purchaseEnabled: false
        )
    }

    public func entitlements() async throws -> EntitlementLedger {
        // A self-hosted node has no official daily quota; report an unmetered free
        // ledger so the UI never shows an official counter for it.
        let now = nowMs()
        return EntitlementLedger(
            freeQuota: .init(day: "self-hosted", freeUsed: 0, freeLimit: 0, resetAt: now),
            serverTimeMs: now
        )
    }

    public func domains() async throws -> [DomainSummary] {
        let domains: [LegacyDomain] = try await get("/domains")
        return domains.map {
            DomainSummary(id: String($0.id), domain: $0.domain, isDefault: false, acceptsNew: $0.status == "active")
        }
    }

    public func listMailboxes(status: String?) async throws -> [GatewayMailbox] {
        let list: LegacyMailboxList = try await get("/mailboxes")
        return list.items.map { map($0.mailbox, messageCount: $0.messageCount) }
    }

    public func createMailbox(domainID: String, source: EntitlementSource) async throws -> GatewayMailbox {
        guard let domain = Int64(domainID) else {
            throw PlatformError(code: .invalidRequest, message: String(localized: "旧版节点的接收域标识必须是数字。"))
        }
        struct Body: Encodable { let domainId: Int64 }
        let encoder = JSONEncoder()
        encoder.keyEncodingStrategy = .convertToSnakeCase
        let body = try encoder.encode(Body(domainId: domain))
        let mailbox: LegacyMailbox = try await decode(method: "POST", path: "/mailboxes", body: body)
        return map(mailbox, messageCount: 0)
    }

    public func getMailbox(id: String) async throws -> GatewayMailbox {
        let mailbox: LegacyMailbox = try await get("/mailboxes/\(try pathID(id))")
        return map(mailbox, messageCount: nil)
    }

    public func deleteMailbox(id: String) async throws {
        _ = try await raw(method: "DELETE", path: "/mailboxes/\(try pathID(id))", body: nil)
    }

    public func extendMailbox(id: String, durationMs: Int64) async throws -> GatewayMailbox {
        let mailbox: LegacyMailbox = try await decode(
            method: "POST", path: "/mailboxes/\(try pathID(id))/extend", body: Data("{}".utf8)
        )
        return map(mailbox, messageCount: nil)
    }

    public func listMessages(mailboxID: String) async throws -> [GatewayMessageSummary] {
        let page: LegacyMessagePage = try await get("/messages?mailbox_id=\(try pathID(mailboxID))")
        return page.items.map { message in
            let sender = message.sender.flatMap { $0.isEmpty ? nil : $0 } ?? message.envelopeFrom ?? ""
            return GatewayMessageSummary(
                id: String(message.id), mailboxId: mailboxID, from: sender, subject: message.subject ?? "",
                snippet: message.snippet.flatMap { $0.isEmpty ? nil : $0 }, receivedAt: message.receivedAt,
                hasAttachments: message.hasAttachments ?? false, isRead: message.isRead ?? false,
                isStarred: false, otpCodes: message.otpCode.flatMap { $0.isEmpty ? nil : [$0] }, revision: 1
            )
        }
    }

    public func getMessage(id: String) async throws -> GatewayMessageDetail {
        let message: LegacyMessageDetail = try await get("/messages/\(try pathID(id))")
        let sender = message.sender.flatMap { $0.isEmpty ? nil : $0 } ?? message.envelopeFrom ?? ""
        return GatewayMessageDetail(
            id: String(message.id), mailboxId: String(message.mailboxId), from: sender, to: message.recipients,
            subject: message.subject ?? "", receivedAt: message.receivedAt,
            textBody: message.bodyText, htmlBody: message.bodyHtml,
            otpCodes: message.otpCode.flatMap { $0.isEmpty ? nil : [$0] }, isRead: message.isRead ?? false,
            attachments: Self.attachments(message.attachmentsJson)
        )
    }

    public func setMessageRead(id: String, read: Bool) async throws {
        let body = try JSONSerialization.data(withJSONObject: ["is_read": read])
        _ = try await raw(method: "PATCH", path: "/messages/\(try pathID(id))", body: body)
    }

    public func deleteMessage(id: String) async throws {
        _ = try await raw(method: "DELETE", path: "/messages/\(try pathID(id))", body: nil)
    }

    public func attachmentData(messageID: String, attachmentID: String) async throws -> Data {
        guard let index = Int(attachmentID), index >= 0 else {
            throw PlatformError(code: .invalidRequest, message: "Invalid legacy attachment index")
        }
        return try await raw(method: "GET", path: "/messages/\(try pathID(messageID))/attachments/\(index)", body: nil)
    }

    /// An unreadable list is no attachments, as the web reader treats it; the body is still shown.
    private static func attachments(_ json: String?) -> [GatewayAttachment] {
        guard let json, let data = json.data(using: .utf8) else { return [] }
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        guard let items = try? decoder.decode([LegacyAttachment]?.self, from: data) else { return [] }
        return (items ?? []).map {
            GatewayAttachment(
                id: String($0.index), filename: $0.filename ?? "attachment", contentType: $0.contentType ?? "application/octet-stream",
                sizeBytes: $0.sizeBytes ?? 0, cid: $0.contentId.flatMap { $0.isEmpty ? nil : $0 }
            )
        }
    }

    /// `messageCount` is nil when the route does not report it (the single-mailbox routes return the bare row).
    private func map(_ mailbox: LegacyMailbox, messageCount: Int?) -> GatewayMailbox {
        let deadline = mailbox.expiresAt ?? Self.farFutureMs
        let status = (mailbox.expiresAt != nil && nowMs() >= deadline) ? "expired" : "receiving"
        return GatewayMailbox(
            id: String(mailbox.id), address: mailbox.address, status: status,
            acceptedMessageCount: messageCount ?? 0, maxMessages: 1_000_000,
            createdAt: mailbox.createdAt, acceptUntil: deadline, readUntil: deadline,
            offlineReadLeaseUntil: deadline, policyVersion: "self_hosted",
            entitlementSource: "self_hosted", revision: 1
        )
    }

    /// Legacy identifiers are integers; anything else is refused before it reaches a URL path.
    private func pathID(_ id: String) throws -> String {
        guard let value = Int64(id), value > 0 else {
            throw PlatformError(code: .invalidRequest, message: "Invalid legacy identifier")
        }
        return String(value)
    }

    private func get<T: Decodable>(_ path: String) async throws -> T {
        try await decode(method: "GET", path: path, body: nil)
    }

    private func decode<T: Decodable>(method: String, path: String, body: Data?) async throws -> T {
        let data = try await raw(method: method, path: path, body: body)
        return try decoder.decode(T.self, from: data)
    }

    private func raw(method: String, path: String, body: Data?) async throws -> Data {
        var origin = baseURL.absoluteString
        while origin.hasSuffix("/") { origin.removeLast() }
        guard let url = URL(string: origin + "/api/v1/gateway" + path) else {
            throw PlatformError(code: .invalidRequest, message: "Invalid legacy gateway URL")
        }
        var request = URLRequest(url: url)
        request.httpMethod = method
        if let body {
            request.httpBody = body
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }
        let (data, _) = try await transport.perform(request)
        return data
    }
}
