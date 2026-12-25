import Foundation

/// The gateway's event socket as `GatewayClient` uses it. A protocol so a test can refuse, open and drop a connection
/// without a server.
public protocol GatewayEventSocket: Sendable {
    /// Connects, and returns once the server has accepted the upgrade. Throws when it refused or could not be reached.
    func open() async throws
    /// The next frame. Throws when the connection has ended.
    func receive() async throws -> Data
    func close()
}

/// The production socket. `URLSessionWebSocketTask.resume()` returns before anything is connected, and `receive()` only
/// says that a connection failed, not that one succeeded: the handshake's end is known from the task's delegate.
final class URLSessionEventSocket: NSObject, GatewayEventSocket, URLSessionWebSocketDelegate, @unchecked Sendable {
    private let task: URLSessionWebSocketTask
    private let lock = NSLock()
    private var outcome: Result<Void, any Error>?
    private var opening: CheckedContinuation<Void, any Error>?

    init(task: URLSessionWebSocketTask) {
        self.task = task
        super.init()
        // The system holds the delegate until the task completes. What this class does not implement, the redirect
        // guard above all, still goes to the session's own delegate.
        task.delegate = self
    }

    func open() async throws {
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                let settled = lock.withLock {
                    if outcome == nil { opening = continuation }
                    return outcome
                }
                if let settled { continuation.resume(with: settled) } else { task.resume() }
            }
        } onCancel: {
            settle(.failure(CancellationError()))
            task.cancel()
        }
    }

    func receive() async throws -> Data {
        switch try await task.receive() {
        case .string(let text): Data(text.utf8)
        case .data(let data): data
        @unknown default: Data()
        }
    }

    func close() { task.cancel(with: .goingAway, reason: nil) }

    func urlSession(
        _ session: URLSession, webSocketTask: URLSessionWebSocketTask, didOpenWithProtocol protocol: String?
    ) {
        settle(.success(()))
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: (any Error)?) {
        settle(.failure(error ?? URLError(.badServerResponse)))
    }

    /// The first word on the handshake counts; what comes after an opened socket belongs to `receive()`.
    private func settle(_ result: Result<Void, any Error>) {
        let waiting = lock.withLock { () -> CheckedContinuation<Void, any Error>? in
            guard outcome == nil else { return nil }
            outcome = result
            defer { opening = nil }
            return opening
        }
        waiting?.resume(with: result)
    }
}
