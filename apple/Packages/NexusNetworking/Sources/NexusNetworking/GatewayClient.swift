import Foundation
import NexusCore

// MARK: - Gateway v2 DTOs (align with api/gateway-v2.openapi.yaml)

public struct GatewayCapabilities: Sendable, Codable, Equatable {
    public enum Deployment: String, Sendable, Codable { case official, selfHosted = "self_hosted" }

    public struct Flags: Sendable, Codable, Equatable {
        public let receive: Bool
        public let send: Bool
        public let extend: Bool
        public let rawExport: Bool
        public let shares: Bool
        public let ownerDomainAdmin: Bool?
        public let ownerPolicyAdmin: Bool?

        public init(
            receive: Bool, send: Bool, extend: Bool, rawExport: Bool, shares: Bool,
            ownerDomainAdmin: Bool? = nil, ownerPolicyAdmin: Bool? = nil
        ) {
            self.receive = receive
            self.send = send
            self.extend = extend
            self.rawExport = rawExport
            self.shares = shares
            self.ownerDomainAdmin = ownerDomainAdmin
            self.ownerPolicyAdmin = ownerPolicyAdmin
        }
    }

    /// Whether the official service makes new mailboxes now, and the sentence to show when it does not. Mailboxes that
    /// exist go on receiving, so `Flags.receive` stays true. A gateway that says nothing about it makes them.
    public struct Maintenance: Sendable, Codable, Equatable {
        public let acceptNew: Bool
        public let notice: String?

        public init(acceptNew: Bool, notice: String?) {
            self.acceptNew = acceptNew
            self.notice = notice
        }
    }

    public let instanceId: String
    public let apiVersion: String
    public let deployment: Deployment
    public let authMethods: [String]
    public let capabilities: Flags
    public let limitsVersion: Int
    public let serverTimeMs: Int64
    public let purchaseEnabled: Bool
    public let maintenance: Maintenance?

    public init(
        instanceId: String, apiVersion: String, deployment: Deployment, authMethods: [String],
        capabilities: Flags, limitsVersion: Int, serverTimeMs: Int64, purchaseEnabled: Bool, maintenance: Maintenance? = nil
    ) {
        self.instanceId = instanceId
        self.apiVersion = apiVersion
        self.deployment = deployment
        self.authMethods = authMethods
        self.capabilities = capabilities
        self.limitsVersion = limitsVersion
        self.serverTimeMs = serverTimeMs
        self.purchaseEnabled = purchaseEnabled
        self.maintenance = maintenance
    }

    /// Whether DEC-22's 60-second offline read lease is enforced. Only official
    /// deployments impose it; a self-hosted node is never force-fit to the rule.
    public var enforcesOfficialReadLease: Bool { deployment == .official }
}

public struct EntitlementLedger: Sendable, Codable, Equatable {
    public struct FreeQuota: Sendable, Codable, Equatable {
        public let day: String
        public let freeUsed: Int
        public let freeLimit: Int
        public let resetAt: Int64
        public init(day: String, freeUsed: Int, freeLimit: Int, resetAt: Int64) {
            self.day = day
            self.freeUsed = freeUsed
            self.freeLimit = freeLimit
            self.resetAt = resetAt
        }
        public var remaining: Int { max(0, freeLimit - freeUsed) }
    }

    public struct Subscription: Sendable, Codable, Equatable {
        public let status: String?
        public let planVersion: String?
        public let expiresAt: Int64?
    }

    public struct ManualGrant: Sendable, Codable, Equatable {
        public let grantId: String
        public let remaining: Int
        public let expiresAt: Int64
        public init(grantId: String, remaining: Int, expiresAt: Int64) {
            self.grantId = grantId
            self.remaining = remaining
            self.expiresAt = expiresAt
        }
    }

    public let freeQuota: FreeQuota
    public let subscription: Subscription?
    public let manualGrants: [ManualGrant]?
    public let serverTimeMs: Int64

    public init(freeQuota: FreeQuota, subscription: Subscription? = nil, manualGrants: [ManualGrant]? = nil, serverTimeMs: Int64) {
        self.freeQuota = freeQuota
        self.subscription = subscription
        self.manualGrants = manualGrants
        self.serverTimeMs = serverTimeMs
    }

    /// The units left in gifts that could pay for a mailbox when the gateway answered. Expiry is judged by the
    /// gateway's clock, not the device's; a gift that runs out afterwards is refused by the gateway. An older
    /// gateway does not report gifts, which counts as none.
    public var giftsRemaining: Int {
        (manualGrants ?? []).reduce(0) { $1.expiresAt > serverTimeMs ? $0 + max(0, $1.remaining) : $0 }
    }
}

public struct DomainSummary: Sendable, Codable, Equatable, Identifiable {
    public let id: String
    public let domain: String
    public let isDefault: Bool
    public let acceptsNew: Bool

    public init(id: String, domain: String, isDefault: Bool, acceptsNew: Bool) {
        self.id = id
        self.domain = domain
        self.isDefault = isDefault
        self.acceptsNew = acceptsNew
    }
}

public struct GatewayMailbox: Sendable, Codable, Equatable, Identifiable {
    public let id: String
    public let address: String
    public let status: String
    public let acceptedMessageCount: Int
    public let maxMessages: Int
    public let createdAt: Int64
    public let acceptUntil: Int64
    public let readUntil: Int64
    public let offlineReadLeaseUntil: Int64
    public let policyVersion: String
    public let entitlementSource: String
    public let revision: Int

    public init(
        id: String, address: String, status: String, acceptedMessageCount: Int, maxMessages: Int,
        createdAt: Int64, acceptUntil: Int64, readUntil: Int64, offlineReadLeaseUntil: Int64,
        policyVersion: String, entitlementSource: String, revision: Int
    ) {
        self.id = id
        self.address = address
        self.status = status
        self.acceptedMessageCount = acceptedMessageCount
        self.maxMessages = maxMessages
        self.createdAt = createdAt
        self.acceptUntil = acceptUntil
        self.readUntil = readUntil
        self.offlineReadLeaseUntil = offlineReadLeaseUntil
        self.policyVersion = policyVersion
        self.entitlementSource = entitlementSource
        self.revision = revision
    }

    /// Projects onto the NexusCore lifecycle model, mapping the gateway's three
    /// status values onto the richer local enum.
    public func asModel() -> TempMailboxModel {
        let mapped: TempMailboxStatus
        switch status {
        case "receiving": mapped = .receiving
        case "closed": mapped = .closedReadOnly
        case "expired": mapped = .expired
        default: mapped = .expired
        }
        return TempMailboxModel(
            id: MailboxID(rawValue: id), address: address, status: mapped,
            acceptedMessageCount: acceptedMessageCount, maxMessages: maxMessages,
            createdAtMs: createdAt, acceptUntilMs: acceptUntil, readUntilMs: readUntil,
            offlineReadLeaseUntilMs: offlineReadLeaseUntil, policyVersion: policyVersion, revision: revision
        )
    }
}

public struct GatewayMessageSummary: Sendable, Codable, Equatable, Identifiable {
    public let id: String
    public let mailboxId: String
    public let from: String
    public let subject: String
    public let snippet: String?
    public let receivedAt: Int64
    public let hasAttachments: Bool
    public let isRead: Bool
    public let isStarred: Bool
    public let otpCodes: [String]?
    public let revision: Int

    public init(
        id: String, mailboxId: String, from: String, subject: String, snippet: String?,
        receivedAt: Int64, hasAttachments: Bool, isRead: Bool, isStarred: Bool,
        otpCodes: [String]?, revision: Int
    ) {
        self.id = id
        self.mailboxId = mailboxId
        self.from = from
        self.subject = subject
        self.snippet = snippet
        self.receivedAt = receivedAt
        self.hasAttachments = hasAttachments
        self.isRead = isRead
        self.isStarred = isStarred
        self.otpCodes = otpCodes
        self.revision = revision
    }
}

extension GatewayMessageSummary {
    /// The same row with the read flag the gateway now reports.
    public func withRead(_ read: Bool) -> GatewayMessageSummary {
        GatewayMessageSummary(
            id: id, mailboxId: mailboxId, from: from, subject: subject, snippet: snippet, receivedAt: receivedAt,
            hasAttachments: hasAttachments, isRead: read, isStarred: isStarred, otpCodes: otpCodes, revision: revision
        )
    }
}

/// One attachment of a received message, as `MessageDetail.attachments` lists it. `id` is what the download route
/// takes: an opaque string on v2, the part index on a v1 node.
public struct GatewayAttachment: Sendable, Codable, Equatable, Identifiable {
    public let id: String
    public let filename: String
    public let contentType: String
    public let sizeBytes: Int64
    public let cid: String?

    public init(id: String, filename: String, contentType: String, sizeBytes: Int64, cid: String? = nil) {
        self.id = id
        self.filename = filename
        self.contentType = contentType
        self.sizeBytes = sizeBytes
        self.cid = cid
    }
}

/// A received message with its content: `GET /messages/{id}`. The gateway sanitizes the HTML when the message
/// arrives (`internal/mail/parser.go`); the client still renders it only in the isolated reader.
public struct GatewayMessageDetail: Sendable, Codable, Equatable, Identifiable {
    public let id: String
    public let mailboxId: String
    public let from: String
    public let to: String?
    public let subject: String
    public let receivedAt: Int64
    public let textBody: String?
    public let htmlBody: String?
    public let otpCodes: [String]?
    public let isRead: Bool
    public let attachments: [GatewayAttachment]

    public init(
        id: String, mailboxId: String, from: String, to: String?, subject: String, receivedAt: Int64,
        textBody: String?, htmlBody: String?, otpCodes: [String]?, isRead: Bool, attachments: [GatewayAttachment]
    ) {
        self.id = id
        self.mailboxId = mailboxId
        self.from = from
        self.to = to
        self.subject = subject
        self.receivedAt = receivedAt
        self.textBody = textBody
        self.htmlBody = htmlBody
        self.otpCodes = otpCodes
        self.isRead = isRead
        self.attachments = attachments
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        id = try container.decode(String.self, forKey: .id)
        mailboxId = try container.decode(String.self, forKey: .mailboxId)
        from = try container.decodeIfPresent(String.self, forKey: .from) ?? ""
        to = try container.decodeIfPresent(String.self, forKey: .to)
        subject = try container.decodeIfPresent(String.self, forKey: .subject) ?? ""
        receivedAt = try container.decode(Int64.self, forKey: .receivedAt)
        textBody = try container.decodeIfPresent(String.self, forKey: .textBody)
        htmlBody = try container.decodeIfPresent(String.self, forKey: .htmlBody)
        otpCodes = try container.decodeIfPresent([String].self, forKey: .otpCodes)
        isRead = try container.decodeIfPresent(Bool.self, forKey: .isRead) ?? false
        attachments = try container.decodeIfPresent([GatewayAttachment].self, forKey: .attachments) ?? []
    }
}

// MARK: - Transport seam

public protocol GatewayTransport: Sendable {
    func perform(_ request: URLRequest) async throws -> (Data, HTTPURLResponse)
    /// The event socket for `request`, carrying this profile's credential. Not opened.
    func eventSocket(for request: URLRequest) async throws -> any GatewayEventSocket
}

extension GatewayTransport {
    public func eventSocket(for request: URLRequest) async throws -> any GatewayEventSocket {
        throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "此连接不支持实时事件。"))
    }
}

extension APIClient: GatewayTransport {
    public func perform(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        try await send(request)
    }

    public func eventSocket(for request: URLRequest) async throws -> any GatewayEventSocket {
        URLSessionEventSocket(task: try await authorizedWebSocketTask(for: request))
    }
}

/// One realtime frame from `GET /events`, the owner-scoped WebSocket. It carries identifiers and time only, never
/// content: the client re-reads over REST when one arrives. The stream is not persisted, so after a disconnect the
/// client reconciles over REST rather than expecting what it missed.
public struct GatewayEvent: Sendable, Equatable, Decodable {
    /// The gateway's name for "a message was accepted into one of your mailboxes".
    public static let mailReceived = "TEMP_MAIL_RECEIVED"
    /// "One of your mailboxes was created, closed or extended", on this device or another one signed in to the
    /// same account. The client re-reads the list.
    public static let mailboxUpdated = "TEMP_MAILBOX_UPDATED"

    public let type: String
    public let sequence: UInt64
    public let occurredAt: Int64
    public let mailboxID: String?
    public let messageID: String?

    public init(type: String, sequence: UInt64 = 0, occurredAt: Int64 = 0, mailboxID: String?, messageID: String?) {
        self.type = type
        self.sequence = sequence
        self.occurredAt = occurredAt
        self.mailboxID = mailboxID
        self.messageID = messageID
    }

    private enum CodingKeys: String, CodingKey { case type, sequence, occurredAt = "occurred_at", data }
    private enum DataKeys: String, CodingKey { case mailboxID = "mailbox_id", messageID = "message_id" }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        type = try container.decode(String.self, forKey: .type)
        sequence = (try? container.decode(UInt64.self, forKey: .sequence)) ?? 0
        occurredAt = (try? container.decode(Int64.self, forKey: .occurredAt)) ?? 0
        let data = try? container.nestedContainer(keyedBy: DataKeys.self, forKey: .data)
        mailboxID = data.flatMap { Self.identifier($0, .mailboxID) }
        messageID = data.flatMap { Self.identifier($0, .messageID) }
    }

    /// The gateway writes ids as JSON numbers; a string is accepted too, so the id type can change without
    /// silently dropping events.
    private static func identifier(_ container: KeyedDecodingContainer<DataKeys>, _ key: DataKeys) -> String? {
        if let number = try? container.decode(Int64.self, forKey: key) { return String(number) }
        return try? container.decode(String.self, forKey: key)
    }
}

// MARK: - Service protocol shared by the v2 client and the legacy adapter

public protocol GatewayService: Sendable {
    func capabilities() async throws -> GatewayCapabilities
    func entitlements() async throws -> EntitlementLedger
    func domains() async throws -> [DomainSummary]
    func listMailboxes(status: String?) async throws -> [GatewayMailbox]
    func createMailbox(domainID: String, source: EntitlementSource) async throws -> GatewayMailbox
    func getMailbox(id: String) async throws -> GatewayMailbox
    func deleteMailbox(id: String) async throws
    func extendMailbox(id: String, durationMs: Int64) async throws -> GatewayMailbox
    /// Registers the mailbox's Live Activity push token, so the gateway pushes its updates (iOS). The state is what
    /// the activity shows now, so the gateway's timed pushes do not erase it.
    func registerLiveActivity(
        mailboxID: String, token: String, environment: String, messageCount: Int, latestSender: String?, code: String?
    ) async throws
    func listMessages(mailboxID: String) async throws -> [GatewayMessageSummary]
    /// The message with its sanitized body, OTP codes and attachment list.
    func getMessage(id: String) async throws -> GatewayMessageDetail
    func setMessageRead(id: String, read: Bool) async throws
    func deleteMessage(id: String) async throws
    /// The attachment's bytes, as the gateway streams them.
    func attachmentData(messageID: String, attachmentID: String) async throws -> Data
    /// This owner's realtime events until the connection ends. Returns once the gateway has accepted the connection, so
    /// a caller can take a return for "following again"; a refused or unreachable one throws. Ending is normal: the
    /// caller reconnects and reads again what it may have missed.
    func events() async throws -> AsyncThrowingStream<GatewayEvent, Error>
}

/// A gateway that does not serve message content says so, rather than reading as an empty message. The real
/// clients and the router implement these; the defaults are for fixtures that only list mailboxes.
extension GatewayService {
    public func getMessage(id: String) async throws -> GatewayMessageDetail { throw Self.contentUnsupported }
    public func setMessageRead(id: String, read: Bool) async throws { throw Self.contentUnsupported }
    public func deleteMessage(id: String) async throws { throw Self.contentUnsupported }
    public func attachmentData(messageID: String, attachmentID: String) async throws -> Data {
        throw Self.contentUnsupported
    }
    public func events() async throws -> AsyncThrowingStream<GatewayEvent, Error> {
        throw PlatformError(code: .capabilityNotAllowed, message: String(localized: "此网关不提供实时事件。"))
    }

    private static var contentUnsupported: PlatformError {
        PlatformError(code: .capabilityNotAllowed, message: String(localized: "此网关不提供来信内容。"))
    }
}

public enum EntitlementSource: String, Sendable, Codable {
    case freeDaily = "free_daily"
    case manualGrant = "manual_grant"
    case subscription
}

// MARK: - Gateway v2 client

/// Talks the native `/api/gateway/v2` contract. Capability and entitlement gating
/// (extend only when allowed, official-only lease enforcement, free tier cannot
/// send) is the caller's job via GatewayCapabilities; this client only transports.
public actor GatewayClient: GatewayService {
    private let baseURL: URL
    private let transport: GatewayTransport
    private let decoder: JSONDecoder
    private let encoder: JSONEncoder

    public init(baseURL: URL, transport: GatewayTransport) {
        self.baseURL = baseURL
        self.transport = transport
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        self.decoder = decoder
        let encoder = JSONEncoder()
        encoder.keyEncodingStrategy = .convertToSnakeCase
        self.encoder = encoder
    }

    /// `GET /events` as a WebSocket, returned once it is open. The server pings every 20 seconds and URLSession answers them, so the
    /// connection needs nothing from this side; the client never sends a data frame (the server closes on one).
    public func events() async throws -> AsyncThrowingStream<GatewayEvent, Error> {
        guard var components = URLComponents(
            url: baseURL.appendingPathComponent("events"), resolvingAgainstBaseURL: false
        ) else {
            throw PlatformError(code: .invalidRequest, message: String(localized: "网关地址无效。"))
        }
        components.scheme = components.scheme?.lowercased() == "http" ? "ws" : "wss"
        guard let url = components.url else {
            throw PlatformError(code: .invalidRequest, message: String(localized: "网关地址无效。"))
        }
        let socket = try await transport.eventSocket(for: URLRequest(url: url))
        try await socket.open()
        return AsyncThrowingStream { continuation in
            let reader = Task {
                let decoder = JSONDecoder()
                do {
                    while !Task.isCancelled {
                        let frame = try await socket.receive()
                        // A frame this client does not understand is skipped, not fatal: the server may add types.
                        if let event = try? decoder.decode(GatewayEvent.self, from: frame) {
                            continuation.yield(event)
                        }
                    }
                    continuation.finish()
                } catch {
                    continuation.finish(throwing: error)
                }
            }
            continuation.onTermination = { _ in
                reader.cancel()
                socket.close()
            }
        }
    }

    private struct ListWrapper<T: Codable & Sendable>: Codable { let items: [T]? }
    private struct MailboxWrapper: Codable { let mailbox: GatewayMailbox }
    private struct CreateWrapper: Codable { let mailbox: GatewayMailbox }

    public func capabilities() async throws -> GatewayCapabilities {
        try await get("/capabilities")
    }

    public func entitlements() async throws -> EntitlementLedger {
        try await get("/me/entitlements")
    }

    public func domains() async throws -> [DomainSummary] {
        let wrapper: ListWrapper<DomainSummary> = try await get("/domains")
        return wrapper.items ?? []
    }

    public func listMailboxes(status: String?) async throws -> [GatewayMailbox] {
        var path = "/mailboxes"
        if let status { path += "?status=\(status)" }
        let wrapper: ListWrapper<GatewayMailbox> = try await get(path)
        return wrapper.items ?? []
    }

    public func createMailbox(domainID: String, source: EntitlementSource) async throws -> GatewayMailbox {
        struct Body: Encodable { let domainId: String; let entitlementSource: String }
        let wrapper: CreateWrapper = try await post(
            "/mailboxes", body: Body(domainId: domainID, entitlementSource: source.rawValue)
        )
        return wrapper.mailbox
    }

    public func getMailbox(id: String) async throws -> GatewayMailbox {
        let wrapper: MailboxWrapper = try await get("/mailboxes/\(encodePath(id))")
        return wrapper.mailbox
    }

    public func deleteMailbox(id: String) async throws {
        _ = try await send(method: "DELETE", path: "/mailboxes/\(encodePath(id))", body: Optional<Data>.none)
    }

    public func registerLiveActivity(
        mailboxID: String, token: String, environment: String, messageCount: Int, latestSender: String?, code: String?
    ) async throws {
        struct Body: Encodable {
            let token: String
            let environment: String
            let messageCount: Int
            let latestSender: String?
            let code: String?
        }
        let body = Body(token: token, environment: environment, messageCount: messageCount, latestSender: latestSender, code: code)
        _ = try await send(method: "PUT", path: "/mailboxes/\(encodePath(mailboxID))/live-activity", body: try encoder.encode(body))
    }

    public func extendMailbox(id: String, durationMs: Int64) async throws -> GatewayMailbox {
        struct Body: Encodable { let requestedDurationMs: Int64 }
        let wrapper: MailboxWrapper = try await post(
            "/mailboxes/\(encodePath(id))/extend", body: Body(requestedDurationMs: durationMs)
        )
        return wrapper.mailbox
    }

    public func listMessages(mailboxID: String) async throws -> [GatewayMessageSummary] {
        let wrapper: ListWrapper<GatewayMessageSummary> = try await get("/mailboxes/\(encodePath(mailboxID))/messages")
        return wrapper.items ?? []
    }

    public func getMessage(id: String) async throws -> GatewayMessageDetail {
        try await get("/messages/\(encodePath(id))")
    }

    public func setMessageRead(id: String, read: Bool) async throws {
        struct Body: Encodable { let isRead: Bool }
        _ = try await send(method: "PATCH", path: "/messages/\(encodePath(id))", body: try encoder.encode(Body(isRead: read)))
    }

    public func deleteMessage(id: String) async throws {
        _ = try await send(method: "DELETE", path: "/messages/\(encodePath(id))", body: Optional<Data>.none)
    }

    public func attachmentData(messageID: String, attachmentID: String) async throws -> Data {
        try await send(
            method: "GET", path: "/messages/\(encodePath(messageID))/attachments/\(encodePath(attachmentID))",
            body: Optional<Data>.none
        )
    }

    // MARK: request helpers

    private func encodePath(_ value: String) -> String {
        value.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? value
    }

    private func get<T: Decodable>(_ path: String) async throws -> T {
        let data = try await send(method: "GET", path: path, body: Optional<Data>.none)
        return try decoder.decode(T.self, from: data)
    }

    private func post<B: Encodable, T: Decodable>(_ path: String, body: B) async throws -> T {
        let data = try await send(method: "POST", path: path, body: try encoder.encode(body))
        return try decoder.decode(T.self, from: data)
    }

    private func send(method: String, path: String, body: Data?) async throws -> Data {
        guard let url = URL(string: baseURL.absoluteString + path) else {
            throw PlatformError(code: .invalidRequest, message: "Invalid gateway URL")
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

public extension GatewayService {
    func registerLiveActivity(
        mailboxID: String, token: String, environment: String, messageCount: Int, latestSender: String?, code: String?
    ) async throws {
        throw PlatformError(code: .invalidRequest, message: "This gateway does not push Live Activities")
    }
}
