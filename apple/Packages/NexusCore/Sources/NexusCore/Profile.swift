import Foundation

/// Strongly-typed identifier for an isolated user Profile.
public struct ProfileID: Hashable, Sendable, Codable, CustomStringConvertible {
    public let rawValue: String

    public init(rawValue: String) {
        self.rawValue = rawValue
    }

    public init() {
        self.rawValue = UUID().uuidString.lowercased()
    }

    public var description: String { rawValue }
}

/// The architectural kind of Profile.
public enum ProfileKind: String, Sendable, Codable {
    /// Local personal mailbox profile (IMAP/SMTP/OAuth direct from device, no official proxy).
    case localA = "local_a"
    /// User's paired private self-hosted Docker node (A + self-hosted B).
    case selfHosted = "self_hosted"
    /// Official NexusMail TempMail service (B-side only, Sign in with Apple).
    case officialB = "official_b"
}

/// An isolated Profile entity enforcing multi-account separation.
public struct Profile: Hashable, Sendable, Codable, Identifiable {
    public let id: ProfileID
    public var name: String
    public let kind: ProfileKind
    public let createdAtMs: Int64
    public var isActive: Bool

    public init(
        id: ProfileID = ProfileID(),
        name: String,
        kind: ProfileKind,
        createdAtMs: Int64 = Int64(Date().timeIntervalSince1970 * 1000),
        isActive: Bool = true
    ) {
        self.id = id
        self.name = name
        self.kind = kind
        self.createdAtMs = createdAtMs
        self.isActive = isActive
    }
}
