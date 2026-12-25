import Foundation

/// Stable, machine-readable platform error codes conforming to OpenAPI specifications and §12.5.
public enum PlatformErrorCode: String, Sendable, Codable {
    case invalidRequest = "invalid_request"
    case invalidCursor = "invalid_cursor"
    case authenticationRequired = "authentication_required"
    case tokenExpired = "token_expired"
    case capabilityNotAllowed = "capability_not_allowed"
    case accountRestricted = "account_restricted"
    case resourceNotFound = "resource_not_found"
    case revisionConflict = "revision_conflict"
    case idempotencyConflict = "idempotency_conflict"
    case activeMailboxExists = "active_mailbox_exists"
    case mailboxExpired = "mailbox_expired"
    case contentExpired = "content_expired"
    case messageTooLarge = "message_too_large"
    case attachmentTooLarge = "attachment_too_large"
    case transactionUnverifiable = "transaction_unverifiable"
    case purchaseBindingConflict = "purchase_binding_conflict"
    case rateLimited = "rate_limited"
    case dailyQuotaExhausted = "daily_quota_exhausted"
    case bandwidthExhausted = "bandwidth_exhausted"
    case capacityUnavailable = "capacity_unavailable"
    case verificationUnavailable = "verification_unavailable"
    case offlineLeaseExpired = "offline_lease_expired"
    case unknown = "unknown_error"
}

/// Stable reasons carried in `PlatformError.reason`. They are client-side distinctions with no OpenAPI code of their own.
public enum PlatformErrorReason {
    /// The local mailbox has not finished syncing, so the action waited and gave up.
    public static let syncNotReady = "sync_not_ready"
    /// The mailbox was rebuilt on the server (a new UIDVALIDITY), so local references are stale.
    public static let mailboxEpochChanged = "mailbox_epoch_changed"
    /// The official watcher refused a mailbox's own server because it is not on the public internet.
    public static let serverForbidden = "server_forbidden"
    /// This device holds no official account session, or the control plane has ended the one it held. Asking again
    /// changes nothing until someone signs in, so whatever repeats a request stops on it.
    public static let signedOut = "signed_out"
    /// The official service makes no new temporary mailboxes at the moment; the message is the published sentence.
    public static let temporaryMailClosed = "temporary_mail_closed"
}

/// A structured platform error conforming to Error, Sendable, and OpenAPI schema.
public struct PlatformError: Error, Hashable, Sendable, Codable, CustomStringConvertible {
    public let code: PlatformErrorCode
    /// Text for the user, in the user's language. Code never matches on it: it changes with the language.
    public let message: String
    public let requestId: String?
    public let httpStatus: Int
    /// A finer, stable distinction within `code` that code may match on, such as `PlatformErrorReason.syncNotReady`.
    public let reason: String?

    public init(
        code: PlatformErrorCode,
        message: String,
        requestId: String? = nil,
        httpStatus: Int = 400,
        reason: String? = nil
    ) {
        self.code = code
        self.message = message
        self.requestId = requestId
        self.httpStatus = httpStatus
        self.reason = reason
    }

    public var description: String {
        "[\(code.rawValue)] \(message) (HTTP \(httpStatus))"
    }

    /// The official account is signed out on this device (`PlatformErrorReason.signedOut`). Being offline, a 5xx or an
    /// unreadable Keychain is never this.
    public var isSignedOut: Bool { reason == PlatformErrorReason.signedOut }

    public static func signedOut(_ message: String, requestId: String? = nil) -> PlatformError {
        PlatformError(
            code: .authenticationRequired, message: message, requestId: requestId, httpStatus: 401,
            reason: PlatformErrorReason.signedOut
        )
    }

    /// Determines if this error is transient and safe for automatic retry with backoff.
    public var isTransient: Bool {
        switch code {
        case .rateLimited, .capacityUnavailable, .verificationUnavailable:
            return true
        default:
            return httpStatus >= 500
        }
    }
}
