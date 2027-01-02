import Foundation

/// How far a connection to a mailbox got: the server found, reached, the connection encrypted, the login, and the inbox opened. The Go
/// engine notes the first four while the app connects anyway (`dialTrace` in mobilebridge), so that nothing is asked of a server for it.
public struct MailConnectionReport: Sendable, Equatable {
    public enum Step: String, Sendable, CaseIterable, Codable { case lookup, connect, secure, login, inbox }

    public struct Entry: Sendable, Equatable, Decodable {
        public let step: Step
        public let ok: Bool
        public let ms: Int?
        /// One of the fixed words of `stepFailure`; nil for a step that went through.
        public let why: String?

        public init(step: Step, ok: Bool, ms: Int? = nil, why: String? = nil) {
            (self.step, self.ok, self.ms, self.why) = (step, ok, ms, why)
        }
    }

    public let host: String
    public let port: Int
    /// "own", "proxy", or "mac" for one through the person's Mac.
    public let path: String
    public private(set) var steps: [Entry]

    public init(host: String, port: Int, path: String = "own", steps: [Entry]) {
        (self.host, self.port, self.path, self.steps) = (host, port, path, steps)
    }

    /// The one it stopped at.
    public var failed: Entry? { steps.first { !$0.ok } }

    /// The login went through, and then the inbox could not be read.
    public func stoppedAtInbox() -> MailConnectionReport {
        guard failed == nil, steps.contains(where: { $0.step == .login }) else { return self }
        var report = self
        report.steps.append(Entry(step: .inbox, ok: false))
        return report
    }
}

/// Takes the report of whatever connection is made within `$current.withValue`, by any engine.
public final class MailConnectionTrace: @unchecked Sendable {
    @TaskLocal public static var current: MailConnectionTrace?
    private let lock = NSLock()
    private var kept: MailConnectionReport?

    public init() {}

    /// Nil where nothing was dialled, as over Microsoft Graph.
    public var report: MailConnectionReport? { lock.withLock { kept } }

    public func note(_ report: MailConnectionReport) { lock.withLock { kept = report } }

    func note(json: String) {
        struct Dial: Decodable { let host: String, port: Int, path: String, steps: [MailConnectionReport.Entry] }
        guard let dial = try? JSONDecoder().decode(Dial.self, from: Data(json.utf8)), !dial.host.isEmpty else { return }
        note(MailConnectionReport(host: dial.host, port: dial.port, path: dial.path, steps: dial.steps))
    }
}

/// What became of a folder's name on the server, of the one renamed and of those in it.
public struct FolderRenamed: Sendable, Hashable, Decodable {
    public let from: String
    public let to: String

    public init(from: String, to: String) { (self.from, self.to) = (from, to) }

    /// By the folders' ids, for a server that names them so: where each stood and stands.
    static func changes(_ before: [String: String], _ after: [String: String]) -> [FolderRenamed] {
        before.compactMap { id, name in after[id].flatMap { $0 == name ? nil : FolderRenamed(from: name, to: $0) } }
            .sorted { ($0.from.count, $0.from) < ($1.from.count, $1.from) }
    }
}

/// A mail's original on its way into another mailbox.
public struct MailCopyDTO: Sendable {
    public let file: URL
    public let flags: [String]
    /// 0 where nobody knows: the mail's own date then.
    public let receivedAtMs: Int64

    public init(file: URL, flags: [String], receivedAtMs: Int64) {
        (self.file, self.flags, self.receivedAtMs) = (file, flags, receivedAtMs)
    }
}

/// What a mailbox did with it. `full`, `tooBig`, `noFolder` and `refused` it would say again; `busy` passes; after `lost` the mail may be there
/// or not.
public enum MailCopyEnd: String, Sendable, Equatable { case taken = "ok", full, tooBig = "too_big", noFolder = "no_folder", busy, refused, lost }
