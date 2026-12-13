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
    /// login is `.authenticationRequired`; `SubmissionCheckFailure` reads the stage and status codes from any failure.
    /// Cancelling the task interrupts the connection.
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
        bridge.twoStepXOAUTH2 = config.twoStepXOAUTH2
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

/// Where a failed SMTP check stopped and how, read from the bridge's fixed-format message ("submission stage=auth
/// kind=auth_rejected code=535 enhanced=5.7.139"). Nothing in it comes from the server's own text, so it can be
/// shown, recorded and switched on.
public struct SubmissionCheckFailure: Sendable, Equatable {
    public enum Stage: String, Sendable { case connect, starttls, hello, auth }

    public enum Kind: String, Sendable {
        /// The connection, before or under SMTP.
        case cancelled, timeout, network, tls
        /// Any 4xx: the server is busy or throttling.
        case temporary
        /// A command the server did not accept (a 5xx outside AUTH, or 500/501/502 to AUTH).
        case protocolError = "protocol"
        /// 504/534/538 to AUTH: not a login method the server takes here.
        case mechanism
        /// 535 (or another 5xx) to AUTH: the login was refused.
        case authRejected = "auth_rejected"
        /// The refusal says SMTP login is switched off for the mailbox.
        case smtpDisabled = "smtp_disabled"
    }

    public let stage: Stage
    public let kind: Kind
    /// The SMTP reply code, when the server sent one.
    public let code: Int?
    /// The RFC 3463 enhanced status code ("5.7.139"), when the server sent one.
    public let enhancedCode: String?

    public init(stage: Stage, kind: Kind, code: Int? = nil, enhancedCode: String? = nil) {
        self.stage = stage; self.kind = kind; self.code = code; self.enhancedCode = enhancedCode
    }

    /// The failure a `probeSubmission` error describes; nil for any other error.
    public init?(_ error: any Error) {
        guard let platform = error as? PlatformError, let range = platform.message.range(of: "submission ") else { return nil }
        var fields: [String: String] = [:]
        for pair in platform.message[range.upperBound...].prefix(while: { $0 != ";" }).split(separator: " ") {
            let parts = pair.split(separator: "=", maxSplits: 1)
            if parts.count == 2 { fields[String(parts[0])] = String(parts[1]) }
        }
        guard let stage = fields["stage"].flatMap(Stage.init(rawValue:)), let kind = fields["kind"].flatMap(Kind.init(rawValue:)) else {
            return nil
        }
        let enhanced = fields["enhanced"].flatMap { $0.range(of: #"^[245]\.[0-9]{1,3}\.[0-9]{1,3}$"#, options: .regularExpression) == nil ? nil : $0 }
        self.init(stage: stage, kind: kind, code: fields["code"].flatMap(Int.init).flatMap { (200...599).contains($0) ? $0 : nil },
                  enhancedCode: enhanced)
    }

    /// "stage=auth kind=auth_rejected code=535 enhanced=5.7.139", for the local diagnostics record.
    public var fields: String {
        var text = "stage=\(stage.rawValue) kind=\(kind.rawValue)"
        if let code { text += " code=\(code)" }
        if let enhancedCode { text += " enhanced=\(enhancedCode)" }
        return text
    }
}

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
