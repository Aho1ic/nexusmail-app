import Foundation
import MailCore
import NexusCore

/// What a POP3 server stated after login (`mobilebridge.pop3Capabilities`).
public struct POP3Capabilities: Sendable, Hashable, Decodable {
    public var known: Bool
    public var uidl: Bool
    public var top: Bool
    public var stls: Bool
    /// The shortest wait between logins the server asks for, in seconds; 0 when it states none.
    public var loginDelay: Int
    /// How long the server keeps mail: nil unknown, "NEVER", or a number of days.
    public var expire: String?
    /// STAT's count, filled by a probe only.
    public var messages: Int?

    public init(known: Bool = true, uidl: Bool = true, top: Bool = true, stls: Bool = false, loginDelay: Int = 0,
                expire: String? = nil, messages: Int? = nil) {
        self.known = known
        self.uidl = uidl
        self.top = top
        self.stls = stls
        self.loginDelay = loginDelay
        self.expire = expire
        self.messages = messages
    }

    /// Whether the app can read this mailbox: UIDL tells new mail from old, TOP reads a header without the message.
    /// A server without CAPA is tried (Known false); the first list or header then says.
    public var readable: Bool { !known || (uidl && top) }
}

/// One message in the maildrop: its number in this session, its UIDL, its size.
public struct POP3Listing: Sendable, Hashable, Decodable {
    public let n: Int
    public let uidl: String
    public let size: Int64

    public init(n: Int, uidl: String, size: Int64) {
        self.n = n
        self.uidl = uidl
        self.size = size
    }
}

/// A header to read: the message's number and UIDL, and the UID and size the header comes back with.
public struct POP3HeaderRequest: Sendable, Hashable, Encodable {
    public let n: Int
    public let uidl: String
    public let uid: UInt32
    public let size: Int64

    public init(n: Int, uidl: String, uid: UInt32, size: Int64) {
        self.n = n
        self.uidl = uidl
        self.uid = uid
        self.size = size
    }
}

/// One logged-in POP3 connection. The server locks the maildrop while it is open, so it lasts one check.
public protocol POP3Connection: Sendable {
    var capabilities: POP3Capabilities { get }
    func list() async throws -> [POP3Listing]
    /// The headers of these messages; one whose number no longer holds its UIDL is left out. One the server refuses to give
    /// is `isBlank`.
    func headers(_ requests: [POP3HeaderRequest]) async throws -> [MessageHeaderDTO]
    /// Downloads message `n`, which must still hold `uidl`, to `destination`; returns its size.
    func retrieve(n: Int, uidl: String, to destination: URL) async throws -> Int64
    /// Marks messages for deletion; returns the UIDLs marked and the ones no longer at their number. One the server refuses to
    /// delete is in neither.
    func delete(_ items: [(n: Int, uidl: String)]) async throws -> (marked: [String], missing: [String])
    /// QUIT: the commit point of `delete`. An error means nothing marked may have been deleted.
    func quit() async throws
    /// Drops the connection without QUIT: nothing marked is deleted.
    func close() async
}

extension MessageHeaderDTO {
    /// Nothing is known of the message but that it is there.
    public var isBlank: Bool { from.isEmpty && subject.isEmpty && messageId == nil && dateMs == 0 }
}

/// Opens POP3 connections to one mailbox.
public protocol POP3Connector: Sendable {
    func connect() async throws -> any POP3Connection
}

/// The production connector, over the Go bridge (`mobilebridge/pop3.go`): the app's proxy, the Mac relay and the
/// IPv4 fallback all apply, as for IMAP.
public struct GoPOP3Connector: POP3Connector {
    let config: MailAccountConfig

    public init(config: MailAccountConfig) {
        self.config = config
    }

    public func connect() async throws -> any POP3Connection {
        let bridgeConfig = Self.bridgeConfig(config)
        let password = config.secret, trace = MailConnectionTrace.current
        let session: MobilebridgePOP3Session = try await GoPOP3Call.run { handle in
            var error: NSError?
            let session = MobilebridgeDialPOP3(bridgeConfig.config, password, handle, &error)
            trace?.note(json: handle.stepsJSON())
            if let error { throw GoMailEngine.map(error) }
            guard let session else { throw PlatformError(code: .unknown, message: "pop3: the bridge returned no session") }
            return POP3SessionBox(session: session)
        }.session
        let caps = (try? JSONDecoder().decode(POP3Capabilities.self, from: Data(session.capabilitiesJSON().utf8)))
            ?? POP3Capabilities(known: false)
        return GoPOP3Connection(session: session, capabilities: caps)
    }

    /// Logs in, reads CAPA and STAT, and logs out: adding an account checks a POP3 server with it.
    public static func probe(config: MailAccountConfig) async throws -> POP3Capabilities {
        let bridgeConfig = bridgeConfig(config)
        let password = config.secret, trace = MailConnectionTrace.current
        let json: String = try await GoPOP3Call.run { handle in
            var error: NSError?
            let value = MobilebridgeProbePOP3(bridgeConfig.config, password, handle, &error)
            trace?.note(json: handle.stepsJSON())
            if let error { throw GoMailEngine.map(error) }
            return value
        }
        do {
            return try JSONDecoder().decode(POP3Capabilities.self, from: Data(json.utf8))
        } catch {
            throw PlatformError(code: .unknown, message: "pop3: the bridge returned an unexpected payload")
        }
    }

    static func bridgeConfig(_ config: MailAccountConfig) -> POP3ConfigBox {
        let bridge = MobilebridgeConnectConfig()
        bridge.host = config.host
        bridge.port = config.port
        bridge.username = config.username
        bridge.tlsMode = config.tlsMode == "starttls" ? "starttls" : "implicit"
        bridge.rootCAPEM = config.rootCAPEM
        return POP3ConfigBox(config: bridge)
    }
}

/// One POP3 connection over the bridge. Every call blocks on the network, so it runs off the caller's executor, with
/// a cancel handle that closes the connection when the calling task is cancelled.
actor GoPOP3Connection: POP3Connection {
    nonisolated let capabilities: POP3Capabilities
    private let box: POP3SessionBox

    init(session: MobilebridgePOP3Session, capabilities: POP3Capabilities) {
        self.box = POP3SessionBox(session: session)
        self.capabilities = capabilities
    }

    func list() async throws -> [POP3Listing] {
        let box = box
        let json: String = try await GoPOP3Call.run { handle in
            var error: NSError?
            let value = box.session.listJSON(handle, error: &error)
            if let error { throw GoMailEngine.map(error) }
            return value
        }
        return try Self.decode([POP3Listing].self, json)
    }

    func headers(_ requests: [POP3HeaderRequest]) async throws -> [MessageHeaderDTO] {
        guard !requests.isEmpty else { return [] }
        let box = box
        let items = String(decoding: try JSONEncoder().encode(requests), as: UTF8.self)
        let json: String = try await GoPOP3Call.run { handle in
            var error: NSError?
            let value = box.session.headersJSON(items, handle: handle, error: &error)
            if let error { throw GoMailEngine.map(error) }
            return value
        }
        return try Self.decode([BridgeMessage].self, json).map(\.dto)
    }

    func retrieve(n: Int, uidl: String, to destination: URL) async throws -> Int64 {
        let box = box
        let path = destination.standardizedFileURL.path
        return try await GoPOP3Call.run { handle in
            var written: Int64 = 0
            try box.session.retrieve(toFile: Int64(n), uidl: uidl, destPath: path, handle: handle, ret0_: &written)
            return written
        }
    }

    func delete(_ items: [(n: Int, uidl: String)]) async throws -> (marked: [String], missing: [String]) {
        guard !items.isEmpty else { return ([], []) }
        let box = box
        struct Item: Encodable { let n: Int; let uidl: String }
        let encoded = String(decoding: try JSONEncoder().encode(items.map { Item(n: $0.n, uidl: $0.uidl) }), as: UTF8.self)
        let json: String = try await GoPOP3Call.run { handle in
            var error: NSError?
            let value = box.session.deleteJSON(encoded, handle: handle, error: &error)
            if let error { throw GoMailEngine.map(error) }
            return value
        }
        struct Answer: Decodable { let marked: [String]; let missing: [String] }
        let answer = try Self.decode(Answer.self, json)
        return (answer.marked, answer.missing)
    }

    func quit() async throws {
        let box = box
        try await GoPOP3Call.run { handle in try box.session.quit(handle) }
    }

    func close() async {
        try? box.session.close()
    }

    private static func decode<T: Decodable>(_ type: T.Type, _ json: String) throws -> T {
        do {
            return try JSONDecoder().decode(type, from: Data(json.utf8))
        } catch {
            throw PlatformError(code: .unknown, message: "pop3: the bridge returned an unexpected payload")
        }
    }
}

/// Runs one blocking bridge call on a worker thread, cancelling it through a handle when the calling task is. It throws
/// `PlatformError` and `CancellationError` only: gobind throws the Go error itself from a method that returns nothing else or a
/// number (RETR, QUIT), and whoever asks for the code of a refusal or a lost connection would not see one.
enum GoPOP3Call {
    static func run<T: Sendable>(_ body: @escaping @Sendable (MobilebridgeCancelHandle) throws -> T) async throws -> T {
        guard let handle = MobilebridgeNewCancelHandle() else {
            throw PlatformError(code: .unknown, message: "Could not create a cancellation handle")
        }
        let boxed = POP3HandleBox(handle: handle)
        let result: Result<T, Error> = await withTaskCancellationHandler {
            await Task.detached(priority: .userInitiated) {
                Result { try body(boxed.handle) }
            }.value
        } onCancel: {
            boxed.handle.cancel()
        }
        if Task.isCancelled { throw CancellationError() }
        do {
            return try result.get()
        } catch let error as PlatformError {
            throw error
        } catch is CancellationError {
            throw CancellationError()
        } catch {
            throw GoMailEngine.map(error as NSError)
        }
    }
}

/// gobind's types are not `Sendable`; each is created and used by one owner, and the Go side serializes its calls.
struct POP3SessionBox: @unchecked Sendable { let session: MobilebridgePOP3Session }
struct POP3HandleBox: @unchecked Sendable { let handle: MobilebridgeCancelHandle }
struct POP3ConfigBox: @unchecked Sendable { let config: MobilebridgeConnectConfig }
