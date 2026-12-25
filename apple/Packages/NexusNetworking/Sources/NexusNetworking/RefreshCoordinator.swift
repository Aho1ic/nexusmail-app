import Foundation
import NexusCore

/// Coordinates single-flight token rotation conforming to §10.2 and §4.4.
/// Invariant: Multiple concurrent 401s coalesce into exactly one refresh call.
///
/// The rotation runs in a task of its own, so a caller that is cancelled does not take the answer with it: once the
/// server has consumed the old refresh token, that answer is the only copy of the new one.
public actor RefreshCoordinator {
    public typealias RefreshHandler = @Sendable (String) async throws -> AuthTokens

    /// How long before its expiry an access token is renewed. A token renewed only after a 401 costs a refused request
    /// every time, and the event socket cannot see a 401 at all.
    static let renewalMarginMs: Int64 = 60_000
    /// How long a token is used on a device whose clock cannot say when it expires. Well inside the ten minutes the
    /// control plane gives one (`controltoken.AccessTokenTTL`).
    static let blindRenewalAge: Duration = .seconds(300)

    private var inFlight: (refreshToken: String, id: Int, task: Task<AuthTokens, Error>)?
    private var started = 0
    /// The last renewed session and when it arrived, set only if by this device's clock it would be due again before
    /// `blindRenewalAge`: the clock is ahead of the server's. Its expiry then says nothing, and going by it would rotate
    /// the session every few seconds, or on every request.
    private var judgedByAge: (refreshToken: String, arrived: ContinuousClock.Instant)?
    private let now: @Sendable () -> Int64
    private let elapsed: @Sendable () -> ContinuousClock.Instant
    private let refreshHandler: RefreshHandler

    public init(
        now: @escaping @Sendable () -> Int64 = { Int64(Date().timeIntervalSince1970 * 1000) },
        elapsed: @escaping @Sendable () -> ContinuousClock.Instant = { ContinuousClock.now },
        refreshHandler: @escaping RefreshHandler
    ) {
        self.now = now
        self.elapsed = elapsed
        self.refreshHandler = refreshHandler
    }

    /// Whether `tokens` should be renewed before the next request, by this device's clock. A clock that is behind says
    /// no for too long; the 401 that follows renews it then.
    public func isDue(_ tokens: AuthTokens) -> Bool {
        if let judgedByAge, judgedByAge.refreshToken == tokens.refreshToken {
            return elapsed() - judgedByAge.arrived >= Self.blindRenewalAge
        }
        return comesDue(tokens, withinMs: 0)
    }

    /// Requests a refreshed token using the existing refresh token.
    /// Concurrent callers with the same token join the existing in-flight task.
    public func refreshToken(using currentRefreshToken: String) async throws -> AuthTokens {
        if let inFlight, inFlight.refreshToken == currentRefreshToken {
            return try await inFlight.task.value
        }
        let handler = refreshHandler
        let task = Task { try await handler(currentRefreshToken) }
        started += 1
        let id = started
        inFlight = (currentRefreshToken, id, task)
        defer { if inFlight?.id == id { inFlight = nil } }
        let renewed = try await task.value
        let tooSoon = comesDue(renewed, withinMs: Self.blindRenewalAge.components.seconds * 1000)
        judgedByAge = tooSoon ? (renewed.refreshToken, elapsed()) : nil
        return renewed
    }

    /// Whether this device's clock calls for a renewal within the next `ms`.
    private func comesDue(_ tokens: AuthTokens, withinMs ms: Int64) -> Bool {
        now() + ms >= tokens.expiresAtMs - Self.renewalMarginMs
    }
}
