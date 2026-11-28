import Foundation
import os

/// Redacts anything that could carry user content before it reaches a log,
/// analytics payload, crash breadcrumb or diagnostic preview. Email addresses and
/// digit runs that could be an OTP are masked; §16 forbids real bodies, codes and
/// addresses from leaving the device through telemetry.
public struct RedactedLogger: Sendable {
    // Regex<Substring> is not Sendable, so the patterns are built locally per call
    // rather than held in shared static storage.
    private static func emailPattern() -> some RegexComponent { /[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}/ }
    private static func codePattern() -> some RegexComponent { /\b\d{4,10}\b/ }

    private let subsystem: String
    private let category: String

    public init(subsystem: String = "com.nexusmail.diagnostics", category: String = "general") {
        self.subsystem = subsystem
        self.category = category
    }

    /// Masks emails then digit codes. Order matters: an address is masked whole
    /// before its digits could be mistaken for a code.
    public static func redact(_ text: String) -> String {
        var redacted = text.replacing(emailPattern(), with: "[redacted-email]")
        redacted = redacted.replacing(codePattern(), with: "[redacted-code]")
        return redacted
    }

    /// Reports whether a string still carries something sensitive. Used to fail an
    /// analytics event closed rather than ship it.
    public static func containsSensitive(_ text: String) -> Bool {
        text.firstMatch(of: emailPattern()) != nil || text.firstMatch(of: codePattern()) != nil
    }

    /// Emits an already-redacted line. The message is redacted here too, so a
    /// caller cannot bypass it by forgetting.
    public func log(_ message: String) {
        let logger = Logger(subsystem: subsystem, category: category)
        logger.log("\(Self.redact(message), privacy: .public)")
    }
}
