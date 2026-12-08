import Foundation
import NexusCore

/// The one network primitive the clients depend on, so tests can answer requests without a server.
public protocol HTTPDataLoading: Sendable {
    func data(for request: URLRequest) async throws -> (Data, URLResponse)
}

/// The production loader: the profile's own isolated `URLSession` (ephemeral, no cookies, redirect-guarded).
public struct URLSessionDataLoader: HTTPDataLoading {
    private let session: URLSession

    public init(session: URLSession) {
        self.session = session
    }

    public func data(for request: URLRequest) async throws -> (Data, URLResponse) {
        try await session.data(for: request)
    }
}

public actor APIClient {
    public let session: ProfileSession
    public let credentialStore: CredentialStoreProtocol
    private let refreshCoordinator: RefreshCoordinator?
    private let loader: HTTPDataLoading
    private let route: EntryRoute?

    public init(
        session: ProfileSession,
        credentialStore: CredentialStoreProtocol,
        refreshCoordinator: RefreshCoordinator? = nil,
        loader: HTTPDataLoading? = nil,
        route: EntryRoute? = nil
    ) {
        self.session = session
        self.credentialStore = credentialStore
        self.refreshCoordinator = refreshCoordinator
        let base = loader ?? URLSessionDataLoader(session: session.urlSession)
        self.loader = route.map { EntryRoutingLoader(route: $0, loader: base) } ?? base
        self.route = route
    }

    /// Dispatches a request with this profile's credential, generation tracking and, for an official session,
    /// a single-flight refresh and one retry after a 401.
    public func send(
        _ request: URLRequest,
        retryOnAuthFailure: Bool = true
    ) async throws -> (Data, HTTPURLResponse) {
        let requestGeneration = session.generation
        let stored = try loadCredential()

        var req = request
        attach(stored, to: &req)

        let (data, response): (Data, URLResponse)
        do {
            (data, response) = try await loader.data(for: req)
        } catch {
            if Task.isCancelled { throw CancellationError() }
            throw PlatformError(
                code: .capacityUnavailable,
                message: String(localized: "无法连接服务器，请检查网络后重试。"),
                httpStatus: 503
            )
        }

        // Invariant: Generation check to discard late responses from previous profile
        guard session.isCurrentGeneration(requestGeneration) else {
            throw PlatformError(
                code: .invalidRequest,
                message: "Response discarded: profile generation changed",
                httpStatus: 499
            )
        }

        guard let httpResponse = response as? HTTPURLResponse else {
            throw PlatformError(code: .unknown, message: "Invalid non-HTTP response")
        }

        if httpResponse.statusCode == 401, retryOnAuthFailure, let stored, req.url.map(stored.covers) == true,
           case .official(let used) = stored.credential, let coordinator = refreshCoordinator {
            return try await refreshAndRetry(request, stored: stored, used: used, coordinator: coordinator,
                                             generation: requestGeneration)
        }

        if httpResponse.statusCode >= 400 {
            throw Self.platformError(data: data, statusCode: httpResponse.statusCode)
        }

        return (data, httpResponse)
    }

    /// A WebSocket task on this profile's session, with the stored credential attached exactly as `send` attaches
    /// it (only for the credential's own origin). No refresh happens here: a refused upgrade ends the stream, and
    /// the next REST request refreshes the session before the caller reconnects.
    ///
    /// The credential is bound to an `https` origin, and `covers` compares origins including the scheme, so the
    /// socket's `wss` URL is checked as the same origin in `https` form: same host, same port, same TLS. A plaintext
    /// `ws` URL becomes `http`, which an `https` credential does not cover, so it is never sent one.
    func authorizedWebSocketTask(for request: URLRequest) async throws -> URLSessionWebSocketTask {
        var req = request
        if let url = request.url, var components = URLComponents(url: url, resolvingAgainstBaseURL: false) {
            switch components.scheme?.lowercased() {
            case "wss": components.scheme = "https"
            case "ws": components.scheme = "http"
            default: break
            }
            attach(try loadCredential(), to: &req, checkingOrigin: components.url)
        }
        if let route { req = await route.addressed(req) }
        return session.webSocketSession.webSocketTask(with: req)
    }

    /// Only the credential's own origin ever receives it. Owner tokens and official access tokens travel as
    /// `Authorization: Bearer`; a legacy instance key travels as `X-API-Key`, the header the v1 node reads.
    private func attach(_ stored: StoredGatewayCredential?, to request: inout URLRequest, checkingOrigin: URL? = nil) {
        guard let stored, let url = checkingOrigin ?? request.url, stored.covers(url),
              request.value(forHTTPHeaderField: "Authorization") == nil,
              request.value(forHTTPHeaderField: "X-API-Key") == nil else { return }
        switch stored.credential {
        case .ownerToken(let token):
            request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        case .legacyAPIKey(let key):
            request.setValue(key, forHTTPHeaderField: "X-API-Key")
        case .official(let tokens):
            request.setValue("Bearer \(tokens.accessToken)", forHTTPHeaderField: "Authorization")
        }
    }

    private func loadCredential() throws -> StoredGatewayCredential? {
        do {
            return try credentialStore.loadCredential(for: session.profileId)
        } catch {
            // An unreadable credential is a local fault, reported as itself rather than as a server refusal.
            throw PlatformError(code: .unknown, message: String(localized: "无法读取本机保存的网关凭据。"), httpStatus: 500)
        }
    }

    private func refreshAndRetry(
        _ request: URLRequest, stored: StoredGatewayCredential, used: AuthTokens,
        coordinator: RefreshCoordinator, generation: Int
    ) async throws -> (Data, HTTPURLResponse) {
        // Another request may already have rotated the session while this one was in flight: retry with what is
        // stored now rather than spending the refresh token a second time.
        if let current = try loadCredential(), case .official(let fresh) = current.credential,
           fresh.accessToken != used.accessToken {
            return try await send(request, retryOnAuthFailure: false)
        }
        let renewed: AuthTokens
        do {
            let rotated = try await coordinator.refreshToken(using: used.refreshToken)
            // The account token is fixed per account; a refresh answer that omits it keeps the one we hold.
            renewed = rotated.appAccountToken.isEmpty
                ? AuthTokens(
                    accessToken: rotated.accessToken, refreshToken: rotated.refreshToken,
                    expiresAtMs: rotated.expiresAtMs, appAccountToken: used.appAccountToken
                )
                : rotated
        } catch let error as PlatformError where error.httpStatus == 401 || error.httpStatus == 403 {
            // The control plane refused the refresh token (expired, revoked, reuse detected): the session is over.
            // It is removed only if it is still the one that failed, so a sign-in that happened meanwhile survives.
            if let current = try? loadCredential(), current == stored {
                try? credentialStore.deleteCredential(for: session.profileId)
            }
            throw PlatformError(
                code: .authenticationRequired, message: String(localized: "官方账号登录已失效，请重新登录。"),
                requestId: error.requestId, httpStatus: 401
            )
        }
        // Anything else (offline, a 5xx) is not a sign-out: the session stays for the next attempt.
        guard session.isCurrentGeneration(generation) else {
            throw PlatformError(
                code: .invalidRequest, message: "Response discarded: profile generation changed", httpStatus: 499
            )
        }
        guard let current = try loadCredential(), case .official(let held) = current.credential else {
            // Signed out while the refresh was in flight: the renewed tokens belong to nobody.
            throw PlatformError(code: .authenticationRequired, message: String(localized: "官方账号已退出登录。"), httpStatus: 401)
        }
        if held.refreshToken == used.refreshToken {
            try credentialStore.saveCredential(
                StoredGatewayCredential(origin: current.origin, credential: .official(renewed)),
                for: session.profileId
            )
        }
        return try await send(request, retryOnAuthFailure: false)
    }

    /// The §12.5 error envelope as a `PlatformError`. A 401 whose code this client does not know (the v1 node
    /// answers `unauthorized`) is still an authentication failure, and is reported as one.
    static func platformError(data: Data, statusCode: Int) -> PlatformError {
        struct ErrorEnvelope: Decodable {
            struct InnerError: Decodable {
                let code: String
                let message: String
                let request_id: String?
            }
            let error: InnerError
        }

        if let env = try? JSONDecoder().decode(ErrorEnvelope.self, from: data) {
            // Gateways (v1 and v2) name a spent daily quota `quota_exhausted`; it is the same condition the
            // platform calls `daily_quota_exhausted`, and the user should hear the same sentence for both.
            var code = PlatformErrorCode(rawValue: env.error.code)
                ?? (env.error.code == "quota_exhausted" ? .dailyQuotaExhausted : .unknown)
            if code == .unknown, statusCode == 401 {
                code = .authenticationRequired
            }
            // A code this build has no case for keeps its machine name as the reason, so callers can still tell
            // it apart without matching on the message.
            return PlatformError(
                code: code,
                message: env.error.message,
                requestId: env.error.request_id,
                httpStatus: statusCode,
                reason: code == .unknown ? env.error.code : nil
            )
        }

        return PlatformError(
            code: statusCode == 401 ? .authenticationRequired : .unknown,
            message: "HTTP error \(statusCode)",
            httpStatus: statusCode
        )
    }
}
