import Foundation
import Network
import Testing
import NexusCore
@testable import NexusNetworking

/// A socket the test opens, feeds and drops by hand.
private actor HandSocket: GatewayEventSocket {
    private var opening: CheckedContinuation<Void, any Error>?
    private var frames: [Data] = []
    private var receiving: CheckedContinuation<Data, any Error>?
    private(set) var isClosed = false

    func open() async throws { try await withCheckedThrowingContinuation { opening = $0 } }
    var isOpening: Bool { opening != nil }
    func answer(_ result: Result<Void, any Error>) {
        opening?.resume(with: result)
        opening = nil
    }
    func receive() async throws -> Data {
        if !frames.isEmpty { return frames.removeFirst() }
        return try await withCheckedThrowingContinuation { receiving = $0 }
    }
    func send(_ frame: String) {
        guard let receiving else { return frames.append(Data(frame.utf8)) }
        self.receiving = nil
        receiving.resume(returning: Data(frame.utf8))
    }
    private func finish() {
        isClosed = true
        receiving?.resume(throwing: CancellationError())
        receiving = nil
    }
    nonisolated func close() { Task { await finish() } }
}

private struct HandTransport: GatewayTransport {
    let socket: HandSocket
    func perform(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) { throw URLError(.unsupportedURL) }
    func eventSocket(for request: URLRequest) async throws -> any GatewayEventSocket { socket }
}

private final class Flag: @unchecked Sendable {
    private let lock = NSLock()
    private var value = false
    var isSet: Bool { lock.withLock { value } }
    func set() { lock.withLock { value = true } }
}

@Suite("The gateway's event socket")
struct GatewayEventSocketTests {
    private let base = URL(string: "https://gw.example/api/gateway/v2")!

    /// "Following again" is only true once the gateway has accepted the connection.
    @Test func theStreamIsHandedOverOnlyAfterTheHandshake() async throws {
        let socket = HandSocket()
        let client = GatewayClient(baseURL: base, transport: HandTransport(socket: socket))
        let returned = Flag()
        let heard = Flag()
        let following = Task {
            let stream = try await client.events()
            returned.set()
            for try await event in stream where event.mailboxID == "7" { heard.set() }
        }
        while !(await socket.isOpening) { await Task.yield() }
        try await Task.sleep(for: .milliseconds(30))
        #expect(!returned.isSet)

        await socket.answer(.success(()))
        await socket.send("not a frame this client knows")
        await socket.send(#"{"type":"TEMP_MAIL_RECEIVED","sequence":1,"occurred_at":2,"data":{"mailbox_id":7,"message_id":8}}"#)
        for _ in 0..<400 where !heard.isSet { try await Task.sleep(for: .milliseconds(5)) }
        #expect(heard.isSet)
        // Whoever followed has gone: the connection is closed with it.
        following.cancel()
        for _ in 0..<400 where !(await socket.isClosed) { try await Task.sleep(for: .milliseconds(5)) }
        #expect(await socket.isClosed)
    }

    @Test func aRefusedHandshakeIsAnErrorAndNotAStream() async throws {
        let socket = HandSocket()
        let client = GatewayClient(baseURL: base, transport: HandTransport(socket: socket))
        let events = Task { try await client.events() }
        while !(await socket.isOpening) { await Task.yield() }
        await socket.answer(.failure(URLError(.badServerResponse)))
        await #expect(throws: URLError.self) { _ = try await events.value }
    }
}

#if os(macOS)
/// The production socket against a real server on this machine: whether `URLSession` tells the task's own delegate that
/// the handshake succeeded is the system's behaviour, and nothing but the system can show it.
@Suite("The event socket over URLSession")
struct URLSessionEventSocketTests {
    private func serve(webSocket: Bool) async throws -> (NWListener, UInt16) {
        let parameters = NWParameters.tcp
        if webSocket {
            let options = NWProtocolWebSocket.Options()
            options.autoReplyPing = true
            parameters.defaultProtocolStack.applicationProtocols.insert(options, at: 0)
        }
        parameters.requiredLocalEndpoint = .hostPort(host: "127.0.0.1", port: .any)
        let listener = try NWListener(using: parameters)
        listener.newConnectionHandler = { connection in
            connection.stateUpdateHandler = { state in
                guard case .ready = state else { return }
                if webSocket {
                    let context = NWConnection.ContentContext(
                        identifier: "frame", metadata: [NWProtocolWebSocket.Metadata(opcode: .text)]
                    )
                    connection.send(content: Data("hello".utf8), contentContext: context, completion: .idempotent)
                } else {
                    connection.receive(minimumIncompleteLength: 1, maximumLength: 4096) { _, _, _, _ in
                        let answer = "HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
                        connection.send(content: Data(answer.utf8), completion: .contentProcessed { _ in connection.cancel() })
                    }
                }
            }
            connection.start(queue: .global())
        }
        let port = try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<UInt16, any Error>) in
            listener.stateUpdateHandler = { state in
                switch state {
                case .ready:
                    listener.stateUpdateHandler = nil
                    continuation.resume(returning: listener.port?.rawValue ?? 0)
                case .failed(let error):
                    listener.stateUpdateHandler = nil
                    continuation.resume(throwing: error)
                default: break
                }
            }
            listener.start(queue: .global())
        }
        return (listener, port)
    }

    private func socket(_ port: UInt16) -> (URLSessionEventSocket, ProfileSession) {
        let session = ProfileSession(profileId: ProfileID(rawValue: "socket.test"))
        let url = URL(string: "ws://127.0.0.1:\(port)/events")!
        return (URLSessionEventSocket(task: session.webSocketSession.webSocketTask(with: url)), session)
    }

    @Test(.timeLimit(.minutes(1))) func openingWaitsForTheServerAndFramesFollow() async throws {
        let (listener, port) = try await serve(webSocket: true)
        defer { listener.cancel() }
        let (socket, session) = socket(port)
        try await socket.open()
        #expect(try await socket.receive() == Data("hello".utf8))
        socket.close()
        _ = session
    }

    @Test(.timeLimit(.minutes(1))) func aRefusedUpgradeAndAnAbsentServerBothThrow() async throws {
        let (listener, port) = try await serve(webSocket: false)
        let (refused, session) = socket(port)
        await #expect(throws: (any Error).self) { try await refused.open() }
        listener.cancel()
        let (absent, other) = socket(1)
        await #expect(throws: (any Error).self) { try await absent.open() }
        _ = (session, other)
    }

    @Test(.timeLimit(.minutes(1))) func givingUpEndsTheOpening() async throws {
        // Accepts the connection and never answers the upgrade.
        let listener = try NWListener(using: .tcp, on: .any)
        listener.newConnectionHandler = { $0.start(queue: .global()) }
        listener.start(queue: .global())
        defer { listener.cancel() }
        while listener.port == nil || listener.port == .any { try await Task.sleep(for: .milliseconds(5)) }
        let (socket, session) = socket(try #require(listener.port?.rawValue))
        let opening = Task { try await socket.open() }
        try await Task.sleep(for: .milliseconds(50))
        opening.cancel()
        await #expect(throws: (any Error).self) { try await opening.value }
        _ = session
    }
}
#endif
