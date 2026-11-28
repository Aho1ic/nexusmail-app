import Foundation

public struct MailboxID: Hashable, Sendable, Codable, CustomStringConvertible {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public init() { self.rawValue = UUID().uuidString.lowercased() }
    public var description: String { rawValue }
}

public struct DomainID: Hashable, Sendable, Codable, CustomStringConvertible {
    public let rawValue: String
    public init(rawValue: String) { self.rawValue = rawValue }
    public init() { self.rawValue = UUID().uuidString.lowercased() }
    public var description: String { rawValue }
}

/// Lifecycle state for temporary mailboxes conforming to DEC-07, DEC-08, DEC-22.
public enum TempMailboxStatus: String, Sendable, Codable {
    case receiving = "receiving"
    case closedReadOnly = "closed_readonly"
    case expired = "expired"
    case deleted = "deleted"
}

public struct TempMailboxModel: Hashable, Sendable, Codable, Identifiable {
    public let id: MailboxID
    public let address: String
    public var status: TempMailboxStatus
    public var acceptedMessageCount: Int
    public let maxMessages: Int
    public let createdAtMs: Int64
    public var acceptUntilMs: Int64
    public var readUntilMs: Int64
    public var offlineReadLeaseUntilMs: Int64
    public let policyVersion: String
    public var revision: Int

    public static let standardFreeLifetimeMs: Int64 = 30 * 60 * 1000 // 30 minutes
    public static let standardClosedReadOnlyMs: Int64 = 10 * 60 * 1000 // 10 minutes
    public static let maxOfflineLeaseMs: Int64 = 60 * 1000 // 60 seconds (DEC-22)

    public init(
        id: MailboxID = MailboxID(),
        address: String,
        status: TempMailboxStatus = .receiving,
        acceptedMessageCount: Int = 0,
        maxMessages: Int = 3,
        createdAtMs: Int64,
        acceptUntilMs: Int64? = nil,
        readUntilMs: Int64? = nil,
        offlineReadLeaseUntilMs: Int64? = nil,
        policyVersion: String = "free_daily_v1",
        revision: Int = 1
    ) {
        self.id = id
        self.address = address
        self.status = status
        self.acceptedMessageCount = acceptedMessageCount
        self.maxMessages = maxMessages
        self.createdAtMs = createdAtMs

        let accept = acceptUntilMs ?? (createdAtMs + Self.standardFreeLifetimeMs)
        self.acceptUntilMs = accept
        let read = readUntilMs ?? (accept + Self.standardClosedReadOnlyMs)
        self.readUntilMs = read

        // DEC-22: Lease is bounded by 60s from creation/refresh, and cannot exceed readUntilMs
        let maxLease = createdAtMs + Self.maxOfflineLeaseMs
        self.offlineReadLeaseUntilMs = offlineReadLeaseUntilMs ?? min(maxLease, read)
        self.policyVersion = policyVersion
        self.revision = revision
    }

    /// Evaluates whether the mailbox can accept inbound messages at the given server time.
    public func canAcceptInbound(at serverTimeMs: Int64) -> Bool {
        guard status == .receiving else { return false }
        guard serverTimeMs < acceptUntilMs else { return false }
        guard acceptedMessageCount < maxMessages else { return false }
        return true
    }

    /// Evaluates whether messages can be read by user at the given time.
    /// Under DEC-22, official B reading must satisfy both readUntilMs and offlineReadLeaseUntilMs.
    public func canRead(at timeMs: Int64, isEnforcingLease: Bool = true) -> Bool {
        guard status != .deleted && status != .expired else { return false }
        guard timeMs < readUntilMs else { return false }
        if isEnforcingLease && timeMs >= offlineReadLeaseUntilMs {
            return false // DEC-22: Lease expired, network revalidation required
        }
        return true
    }

    /// Records an accepted inbound message, atomically applying DEC-08 closing rule.
    public mutating func recordInboundAccepted(at arrivalTimeMs: Int64) {
        acceptedMessageCount += 1
        revision += 1

        if acceptedMessageCount >= maxMessages {
            // 3rd message closes reception; sets read window to closed point + 10 minutes (DEC-08)
            status = .closedReadOnly
            acceptUntilMs = arrivalTimeMs
            readUntilMs = arrivalTimeMs + Self.standardClosedReadOnlyMs
            offlineReadLeaseUntilMs = min(offlineReadLeaseUntilMs, readUntilMs)
        }
    }

    /// Refreshes the short offline read lease per DEC-22.
    public mutating func refreshOfflineReadLease(at currentServerTimeMs: Int64) {
        let candidate = currentServerTimeMs + Self.maxOfflineLeaseMs
        offlineReadLeaseUntilMs = min(candidate, readUntilMs)
    }

    /// Evaluates expiration transition.
    public mutating func checkExpiration(at currentTimeMs: Int64) {
        if currentTimeMs >= readUntilMs && status != .deleted {
            status = .expired
            revision += 1
        }
    }
}

/// Official account subscription lifecycle status conforming to §11.5.
public enum SubscriptionState: Hashable, Sendable, Codable {
    case free
    case active(planVersion: String, expiresAtMs: Int64)
    case grace(expiresAtMs: Int64)
    case billingRetry(sinceMs: Int64)
    case expired
    case revoked(revokedAtMs: Int64)

    /// Determines if paid entitlements should be granted.
    public func hasPaidEntitlements(at currentTimeMs: Int64) -> Bool {
        switch self {
        case .active(_, let expiresAtMs):
            return currentTimeMs < expiresAtMs
        case .grace(let expiresAtMs):
            return currentTimeMs < expiresAtMs
        case .free, .billingRetry, .expired, .revoked:
            return false // Unknown, retry, or revoked states NEVER grant active entitlements
        }
    }
}
