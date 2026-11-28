import Darwin
import Foundation
import Testing
import NexusCore
@testable import NexusMailEngine

/// A TCP port that completes the TCP handshake (the kernel accepts into the backlog) and then says nothing,
/// so a TLS client waits for a ServerHello that never comes.
private final class SilentListener {
    let port: Int
    private let descriptor: Int32

    init() throws {
        let fd = socket(AF_INET, SOCK_STREAM, 0)
        guard fd >= 0 else { throw POSIXError(.EIO) }
        var address = sockaddr_in()
        address.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        address.sin_family = sa_family_t(AF_INET)
        address.sin_addr.s_addr = inet_addr("127.0.0.1")
        address.sin_port = 0
        let bound = withUnsafePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
            }
        }
        guard bound == 0, listen(fd, 8) == 0 else {
            Darwin.close(fd)
            throw POSIXError(.EADDRINUSE)
        }
        var length = socklen_t(MemoryLayout<sockaddr_in>.size)
        let named = withUnsafeMutablePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { getsockname(fd, $0, &length) }
        }
        guard named == 0 else {
            Darwin.close(fd)
            throw POSIXError(.EIO)
        }
        descriptor = fd
        port = Int(UInt16(bigEndian: address.sin_port))
    }

    func close() { Darwin.close(descriptor) }
}

/// The Swift side of the bridge's cancellation contract: cancelling the task that is waiting on a bridge call
/// must reach the Go side, not leave the call running until its own timeout.
@Suite("Go mail engine cancellation")
struct GoMailEngineCancellationTests {
    @Test func cancellingConnectInterruptsTheDial() async throws {
        let listener = try SilentListener()
        defer { listener.close() }
        let engine = GoMailEngine()
        let config = MailAccountConfig(host: "127.0.0.1", port: listener.port, username: "user", secret: "pass")
        let attempt = Task { try await engine.connect(config: config) }
        try await Task.sleep(for: .milliseconds(300))

        let clock = ContinuousClock()
        let started = clock.now
        attempt.cancel()
        let result = await attempt.result
        let elapsed = clock.now - started

        #expect(elapsed < .seconds(5), "connect kept dialling for \(elapsed) after its task was cancelled")
        switch result {
        case .success:
            Issue.record("connect produced a session from a server that never completed TLS")
        case .failure(let error):
            #expect(error is CancellationError || error is PlatformError, "unexpected error \(error)")
        }
    }
}
