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
    /// A message arrived whole and cannot be parsed. Fetching it again brings the same bytes.
    public static let messageUnreadable = "message_unreadable"
    /// The official watcher refused a mailbox's own server because it is not on the public internet.
    public static let serverForbidden = "server_forbidden"
    /// What a server said to a folder that was to be made or renamed: there is one of that name, the name will not do, or no.
    public static let folderExists = "folder_exists"
    public static let folderName = "folder_name"
    public static let folderRefused = "folder_refused"
    /// The folder the person chose to archive into is not in the mailbox any more.
    public static let archiveFolderMissing = "archive_folder_missing"
    /// This device holds no official account session, or the control plane has ended the one it held. Asking again
    /// changes nothing until someone signs in, so whatever repeats a request stops on it.
    public static let signedOut = "signed_out"
    /// The keychain did not give a secret out, or did not take one. It says nothing about the secret or the server.
    public static let keychainUnreadable = "keychain_unreadable"
    public static let keychainNotSaved = "keychain_not_saved"
    /// The official service makes no new temporary mailboxes at the moment; the message is the published sentence.
    public static let temporaryMailClosed = "temporary_mail_closed"
    /// The server was reached and its certificate refused: nothing sent to it, and nothing about the network. Each has its
    /// own cure: a certificate or a CA this device trusts, a new certificate (or the device's clock), the right name, a
    /// certificate made the way the system asks for.
    public static let certificateUntrusted = "certificate_untrusted"
    public static let certificateExpired = "certificate_expired"
    public static let certificateWrongName = "certificate_wrong_name"
    public static let certificateNotAccepted = "certificate_not_accepted"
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

    /// The server's certificate ended the request. `message` is then the app's own sentence about it.
    public var isCertificateFault: Bool {
        [PlatformErrorReason.certificateUntrusted, PlatformErrorReason.certificateExpired, PlatformErrorReason.certificateWrongName,
         PlatformErrorReason.certificateNotAccepted].contains(reason)
    }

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
