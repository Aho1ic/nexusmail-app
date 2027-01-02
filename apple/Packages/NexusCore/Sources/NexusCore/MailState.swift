import Foundation

public struct AccountID: Hashable, Sendable, Codable, CustomStringConvertible {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public init() { self.rawValue = UUID().uuidString.lowercased() }
    public var description: String { rawValue }
}

public struct MessageID: Hashable, Sendable, Codable, CustomStringConvertible {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public init() { self.rawValue = UUID().uuidString.lowercased() }
    public var description: String { rawValue }
}

public struct DraftID: Hashable, Sendable, Codable, CustomStringConvertible {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public init() { self.rawValue = UUID().uuidString.lowercased() }
    public var description: String { rawValue }
}

public struct AttachmentID: Hashable, Sendable, Codable, CustomStringConvertible {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public init() { self.rawValue = UUID().uuidString.lowercased() }
    public var description: String { rawValue }
}

/// Outbox state machine conforming to §4.5, §5.4 and SMTP unknown invariants.
public enum OutboxState: Hashable, Sendable, Codable {
    case draftSaved
    case syncPending
    case conflictCopy
    case queued
    /// Sent by the person and held until `sendAtMs`: the undo-send window. Withdrawing it before then puts it back in
    /// Drafts and nothing reaches the provider.
    case scheduled(sendAtMs: Int64)
    case sending
    case retryWaiting(attempt: Int, nextRetryAtMs: Int64)
    case failed(reason: String)
    /// SMTP connection disconnected during/after DATA command; status cannot be verified.
    /// Invariant: Must NOT be automatically resent to prevent duplicate dispatch.
    case resultUnknown(lastAttemptMs: Int64)
    case sent(sentAtMs: Int64)

    /// Indicates if background worker can automatically attempt dispatch.
    public var canAutoDispatch: Bool {
        switch self {
        case .queued, .scheduled, .retryWaiting:
            return true
        case .draftSaved, .syncPending, .conflictCopy, .sending, .failed, .resultUnknown, .sent:
            return false
        }
    }

    /// Evaluates whether transition to next state is architecturally valid.
    public func canTransition(to target: OutboxState) -> Bool {
        switch (self, target) {
        case (.draftSaved, .syncPending), (.draftSaved, .queued):
            return true
        case (.syncPending, .draftSaved), (.syncPending, .conflictCopy), (.syncPending, .queued):
            return true
        case (.conflictCopy, .draftSaved), (.conflictCopy, .queued):
            return true
        case (.queued, .sending), (.queued, .draftSaved):
            return true
        case (.draftSaved, .scheduled), (.syncPending, .scheduled), (.conflictCopy, .scheduled):
            return true
        case (.scheduled, .sending), (.scheduled, .draftSaved):
            return true
        // Sent at once after all, or at another time.
        case (.scheduled, .queued), (.scheduled, .scheduled):
            return true
        // Stopped before a server had any of it.
        case (.sending, .draftSaved):
            return true
        case (.sending, .sent):
            return true
        case (.sending, .retryWaiting):
            return true
        case (.sending, .failed):
            return true
        case (.sending, .resultUnknown):
            return true
        case (.retryWaiting, .sending), (.retryWaiting, .failed), (.retryWaiting, .draftSaved):
            return true
        case (.failed, .queued), (.failed, .draftSaved):
            return true
        case (.resultUnknown, .queued), (.resultUnknown, .sent): // Requires manual user confirmation or reconciliation
            return true
        default:
            return false
        }
    }

    /// Executes transition or throws if illegal.
    public func transition(to target: OutboxState) throws -> OutboxState {
        guard canTransition(to: target) else {
            throw StateTransitionError.illegalTransition(from: String(describing: self), to: String(describing: target))
        }
        return target
    }
}

public enum StateTransitionError: Error, Sendable, Equatable {
    case illegalTransition(from: String, to: String)
    case quotaExhausted
    case mailboxClosed
    case mailboxExpired
}
