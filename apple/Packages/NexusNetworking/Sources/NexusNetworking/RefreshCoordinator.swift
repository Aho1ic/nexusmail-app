import Foundation
import NexusCore

/// Coordinates single-flight token rotation conforming to §10.2 and §4.4.
/// Invariant: Multiple concurrent 401s coalesce into exactly one refresh call.
public actor RefreshCoordinator {
    public typealias RefreshHandler = @Sendable (String) async throws -> AuthTokens

    private var inFlightRefresh: Task<AuthTokens, Error>?
    private let refreshHandler: RefreshHandler

    public init(refreshHandler: @escaping RefreshHandler) {
        self.refreshHandler = refreshHandler
    }

    /// Requests a refreshed token using the existing refresh token.
    /// Concurrent callers join the existing in-flight task.
    public func refreshToken(using currentRefreshToken: String) async throws -> AuthTokens {
        if let existing = inFlightRefresh {
            return try await existing.value
        }

        let task = Task<AuthTokens, Error> { [weak self] in
            defer {
                Task { [weak self] in
                    await self?.clearInFlight()
                }
            }
            guard let self else {
                throw PlatformError(code: .unknown, message: "Coordinator deallocated")
            }
            return try await self.refreshHandler(currentRefreshToken)
        }

        self.inFlightRefresh = task
        return try await task.value
    }

    private func clearInFlight() {
        self.inFlightRefresh = nil
    }
}
