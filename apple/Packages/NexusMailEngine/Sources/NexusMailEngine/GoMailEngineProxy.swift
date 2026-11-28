import Foundation
import MailCore
import NexusCore

extension GoMailEngine {
    /// Routes every later mail connection of the process through `configuration`, or directly with nil. Connections
    /// already open keep their path; the app restarts its long-lived ones (IDLE) after a change.
    public func setMailProxy(_ configuration: MailProxyConfiguration?) throws {
        let url: String
        if let configuration {
            guard let value = configuration.url else {
                throw PlatformError(code: .invalidRequest, message: String(localized: "代理的服务器地址或端口无效。"))
            }
            url = value
        } else {
            url = ""
        }
        var error: NSError?
        guard MobilebridgeSetMailProxy(url, &error) else { throw Self.map(error) }
        MailProxyNetwork.set(configuration)
    }

    /// Connects to `host:port` through `configuration` without changing the app's proxy and, for implicit TLS, completes
    /// the handshake. Nothing is sent after it. Returns the milliseconds it took.
    public func probeMailProxy(
        _ configuration: MailProxyConfiguration, host: String, port: Int, implicitTLS: Bool
    ) async throws -> Int {
        guard let url = configuration.url else {
            throw PlatformError(code: .invalidRequest, message: String(localized: "代理的服务器地址或端口无效。"))
        }
        guard let handle = MobilebridgeNewCancelHandle() else {
            throw PlatformError(code: .unknown, message: "Could not create a cancellation handle")
        }
        let box = ProxyProbeHandle(handle: handle)
        let outcome = await withTaskCancellationHandler {
            await Task.detached(priority: .userInitiated) { () -> (Int64, NSError?) in
                var milliseconds: Int64 = 0
                var error: NSError?
                _ = MobilebridgeProbeMailProxy(url, host, port, implicitTLS, box.handle, &milliseconds, &error)
                return (milliseconds, error)
            }.value
        } onCancel: {
            box.handle.cancel()
        }
        if Task.isCancelled { throw CancellationError() }
        if let error = outcome.1 { throw Self.map(error) }
        return Int(outcome.0)
    }
}

/// The cancel handle of one probe; it is safe to cancel from any thread.
private struct ProxyProbeHandle: @unchecked Sendable {
    let handle: MobilebridgeCancelHandle
}
