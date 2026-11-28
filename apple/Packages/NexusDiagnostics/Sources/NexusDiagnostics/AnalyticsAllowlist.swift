import Foundation

/// One optional-analytics event. It carries only a name and string fields; there
/// is no place for a body, address or code, and the allowlist rejects any that
/// slip in through a value.
public struct AnalyticsEvent: Sendable, Equatable {
    public let name: String
    public let fields: [String: String]

    public init(name: String, fields: [String: String] = [:]) {
        self.name = name
        self.fields = fields
    }
}

/// A closed allowlist of analytics events and the exact fields each may carry.
/// Anything off the list — an unknown event, an unexpected field, or a value that
/// still looks like an address or code — is rejected, so telemetry cannot grow to
/// carry content by accident (§16).
public enum AnalyticsAllowlist {
    /// event name -> permitted field keys.
    static let permitted: [String: Set<String>] = [
        "app_open": [],
        "mailbox_created": ["entitlement_source"],
        "sync_completed": ["duration_bucket"],
        "feature_used": ["feature"],
    ]

    /// Values a field is allowed to take, keyed by field, so even permitted fields
    /// cannot smuggle free-form content.
    static let permittedValues: [String: Set<String>] = [
        "entitlement_source": ["free_daily", "manual_grant", "subscription"],
        "duration_bucket": ["fast", "normal", "slow"],
        "feature": ["reader", "composer", "search", "temp_mailbox"],
    ]

    public static func isAllowed(_ event: AnalyticsEvent) -> Bool {
        guard let allowedKeys = permitted[event.name] else { return false }
        for (key, value) in event.fields {
            guard allowedKeys.contains(key) else { return false }
            if let values = permittedValues[key], !values.contains(value) { return false }
            // Defense in depth: never ship a value that still looks like content.
            if RedactedLogger.containsSensitive(value) { return false }
        }
        return true
    }
}
