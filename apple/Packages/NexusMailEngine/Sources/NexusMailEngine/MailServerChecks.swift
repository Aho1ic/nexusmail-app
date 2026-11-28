import Foundation
import MailCore
import NexusCore

/// What DNS says about a mail domain: RFC 6186 SRV records for IMAP and submission, and the MX hosts. Server
/// discovery reads these after the configuration databases, for a domain they don't know.
public struct MailDNSRecords: Sendable, Equatable, Decodable {
    public struct Service: Sendable, Equatable, Decodable {
        public let target: String
        public let port: Int
        public init(target: String, port: Int) { self.target = target; self.port = port }
    }

    /// `_imaps._tcp`: IMAP over implicit TLS.
    public let imaps: [Service]
    /// `_imap._tcp`: IMAP with STARTTLS.
    public let imap: [Service]
    /// `_submissions._tcp`: submission over implicit TLS.
    public let submissions: [Service]
    /// `_submission._tcp`: submission with STARTTLS.
    public let submission: [Service]
    public let mx: [String]

    public static let empty = MailDNSRecords(imaps: [], imap: [], submissions: [], submission: [], mx: [])

    public init(imaps: [Service], imap: [Service], submissions: [Service], submission: [Service], mx: [String]) {
        self.imaps = imaps; self.imap = imap; self.submissions = submissions; self.submission = submission; self.mx = mx
    }

    public init(from decoder: any Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        // The bridge writes null for a lookup that found nothing.
        imaps = try container.decodeIfPresent([Service].self, forKey: .imaps) ?? []
        imap = try container.decodeIfPresent([Service].self, forKey: .imap) ?? []
        submissions = try container.decodeIfPresent([Service].self, forKey: .submissions) ?? []
        submission = try container.decodeIfPresent([Service].self, forKey: .submission) ?? []
        mx = try container.decodeIfPresent([String].self, forKey: .mx) ?? []
    }

    private enum CodingKeys: String, CodingKey { case imaps, imap, submissions, submission, mx }
}

extension MailEngineProtocol {
    /// Engines without an SMTP check (test doubles) accept every submission configuration.
    public func probeSubmission(config: MailAccountConfig) async throws {}
}

/// The bridge objects of one probe, built before and read only by the detached call; the cancel handle itself is
/// safe to cancel from any thread.
private struct ProbeArguments: @unchecked Sendable {
    let config: MobilebridgeConnectConfig
    let handle: MobilebridgeCancelHandle
}

extension GoMailEngine {
    /// Logs in to the SMTP submission server and quits without sending (`ProbeSubmission` in the bridge). A refused
    /// login is `.authenticationRequired`; cancelling the task interrupts the connection.
    public func probeSubmission(config: MailAccountConfig) async throws {
        guard config.tlsMode == "tls" || config.tlsMode == "implicit" || config.tlsMode == "starttls" else {
            throw PlatformError(code: .invalidRequest, message: "Mail submission requires TLS")
        }
        let bridge = MobilebridgeConnectConfig()
        bridge.host = config.host
        bridge.port = config.port
        bridge.username = config.username
        bridge.tlsMode = config.tlsMode == "starttls" ? "starttls" : "implicit"
        bridge.rootCAPEM = config.rootCAPEM
        bridge.authType = config.authType == "oauth2" ? "oauth2" : ""
        guard let handle = MobilebridgeNewCancelHandle() else {
            throw PlatformError(code: .unknown, message: "Could not create a cancellation handle")
        }
        let arguments = ProbeArguments(config: bridge, handle: handle)
        let secret = config.secret
        let failure = await withTaskCancellationHandler {
            await Task.detached(priority: .userInitiated) { () -> NSErrorBox in
                var error: NSError?
                _ = MobilebridgeProbeSubmission(arguments.config, secret, arguments.handle, &error)
                return NSErrorBox(error: error)
            }.value
        } onCancel: {
            arguments.handle.cancel()
        }
        if Task.isCancelled { throw CancellationError() }
        if let error = failure.error { throw Self.map(error) }
    }
}

private struct NSErrorBox: @unchecked Sendable { let error: NSError? }

extension GoMailEngine {
    /// Looks up the SRV and MX records for a mail domain through the bridge, off the caller's actor. Any failure reads
    /// as "DNS knows nothing", which is what discovery needs: it goes on to its next source.
    public static func lookupMailDNS(domain: String) async -> MailDNSRecords {
        await Task.detached(priority: .userInitiated) {
            var error: NSError?
            let raw = MobilebridgeLookupMailDNSJSON(domain, &error)
            guard error == nil, let data = raw.data(using: .utf8),
                  let records = try? JSONDecoder().decode(MailDNSRecords.self, from: data) else { return MailDNSRecords.empty }
            return records
        }.value
    }
}
