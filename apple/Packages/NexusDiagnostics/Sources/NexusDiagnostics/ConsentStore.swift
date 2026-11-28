import Foundation

/// Separates the two kinds of processing §16 / DEC-15 keep apart: security-essential
/// handling that cannot be switched off, and optional product analytics that is
/// opt-in, default off, and fully withdrawable. The two use different opaque
/// identifiers so analytics can be reset without touching the security identity,
/// and withdrawing analytics purges any queued events. Consent never gates
/// entitlements — refusing analytics does not remove an already-purchased plan.
public final class ConsentStore: @unchecked Sendable {
    private let lock = NSLock()
    private var analyticsEnabled: Bool
    private var _analyticsIdentifier: String?
    private let _securityIdentifier: String
    private var queue: [AnalyticsEvent] = []

    public init(securityIdentifier: String = UUID().uuidString.lowercased()) {
        self.analyticsEnabled = false
        self._analyticsIdentifier = nil
        self._securityIdentifier = securityIdentifier
    }

    /// Stable identity used only for security-essential processing. Always present.
    public var securityIdentifier: String {
        lock.withLock { _securityIdentifier }
    }

    /// Separate identity used only while analytics is enabled; nil otherwise.
    public var analyticsIdentifier: String? {
        lock.withLock { _analyticsIdentifier }
    }

    public var isAnalyticsEnabled: Bool {
        lock.withLock { analyticsEnabled }
    }

    public var pendingEventCount: Int {
        lock.withLock { queue.count }
    }

    /// Opt in. A fresh analytics identifier is minted, distinct from the security
    /// identifier.
    public func enableAnalytics() {
        lock.withLock {
            guard !analyticsEnabled else { return }
            analyticsEnabled = true
            _analyticsIdentifier = UUID().uuidString.lowercased()
        }
    }

    /// Withdraw consent: stop collecting, drop the analytics identifier and purge
    /// everything already queued (§16: withdrawal deletes the queue).
    public func withdrawAnalytics() {
        lock.withLock {
            analyticsEnabled = false
            _analyticsIdentifier = nil
            queue.removeAll()
        }
    }

    /// Records an event only when analytics is enabled and the event passes the
    /// allowlist. Returns whether it was queued; anything rejected is dropped.
    @discardableResult
    public func record(_ event: AnalyticsEvent) -> Bool {
        guard AnalyticsAllowlist.isAllowed(event) else { return false }
        return lock.withLock {
            guard analyticsEnabled else { return false }
            queue.append(event)
            return true
        }
    }

    /// Removes and returns the queued events for upload.
    public func drainQueue() -> [AnalyticsEvent] {
        lock.withLock {
            let drained = queue
            queue.removeAll()
            return drained
        }
    }
}
