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
    private let requiresSession: Bool

    /// `requiresSession`: the official service. Without a stored official session for the request's origin nothing is
    /// sent, and the caller gets `PlatformError.isSignedOut`: the gateway can only refuse such a request, and an app
    /// nobody is signed in to used to send it three a minute for ever. A self-hosted node keeps its own rules.
    public init(
        session: ProfileSession,
        credentialStore: CredentialStoreProtocol,
        refreshCoordinator: RefreshCoordinator? = nil,
        loader: HTTPDataLoading? = nil,
        route: EntryRoute? = nil,
        requiresSession: Bool = false
    ) {
        self.session = session
        self.credentialStore = credentialStore
        self.refreshCoordinator = refreshCoordinator
        let base = loader ?? URLSessionDataLoader(session: session.urlSession)
        self.loader = route.map { EntryRoutingLoader(route: $0, loader: base) } ?? base
        self.route = route
        self.requiresSession = requiresSession
    }

    /// Dispatches a request with this profile's credential, generation tracking and, for an official session, a
    /// renewal shortly before its access token expires. A 401 is the fallback: one single-flight refresh, one retry.
    public func send(
        _ request: URLRequest,
        retryOnAuthFailure: Bool = true
    ) async throws -> (Data, HTTPURLResponse) {
        let generation = session.generation
        var stored = try usableCredential(for: request.url)
        /// Why the early renewal did not happen. The token held may still do; if it does not, this is the reason to
        /// give, and the refresh token is not presented a second time for the same request.
        var renewalFailure: (any Error)?
        if retryOnAuthFailure {
            do {
                stored = try await renewedIfDue(stored, for: request.url, generation: generation)
            } catch let error as PlatformError where !error.isSignedOut && session.isCurrentGeneration(generation) {
                renewalFailure = error
            }
        }

        let (data, response) = try await dispatch(request, as: stored, generation: generation)
        if response.statusCode == 401, retryOnAuthFailure,
           let (credential, used, coordinator) = refreshable(stored, for: request.url) {
            if let renewalFailure { throw renewalFailure }
            let fresh = try await renew(credential, used: used, coordinator: coordinator, generation: generation)
            return try Self.checked(await dispatch(request, as: fresh, generation: generation))
        }
        return try Self.checked((data, response))
    }

    private static func checked(_ answer: (Data, HTTPURLResponse)) throws -> (Data, HTTPURLResponse) {
        guard answer.1.statusCode < 400 else { throw platformError(data: answer.0, statusCode: answer.1.statusCode) }
        return answer
    }

    /// One request, sent once with the credential given.
    private func dispatch(
        _ request: URLRequest, as credential: StoredGatewayCredential?, generation: Int
    ) async throws -> (Data, HTTPURLResponse) {
        var req = request
        attach(credential, to: &req)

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
        try checkGeneration(generation)

        guard let httpResponse = response as? HTTPURLResponse else {
            throw PlatformError(code: .unknown, message: "Invalid non-HTTP response")
        }
        return (data, httpResponse)
    }

    private func checkGeneration(_ generation: Int) throws {
        guard session.isCurrentGeneration(generation) else {
            throw PlatformError(
                code: .invalidRequest,
                message: "Response discarded: profile generation changed",
                httpStatus: 499
            )
        }
    }

    /// A WebSocket task on this profile's session, with the stored credential attached exactly as `send` attaches
    /// it (only for the credential's own origin). An official token about to expire is renewed first: a refused upgrade
    /// looks like any other lost connection here, so nothing after it would tell the caller to renew.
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
            var stored = try usableCredential(for: components.url)
            do {
                stored = try await renewedIfDue(stored, for: components.url, generation: session.generation)
            } catch let error as PlatformError where !error.isSignedOut {
                // Offline, or the control plane is down: the token held may still have its last seconds.
            }
            attach(stored, to: &req, checkingOrigin: components.url)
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

    /// The stored credential, or the signed-out error where the service answers nobody without one.
    private func usableCredential(for url: URL?) throws -> StoredGatewayCredential? {
        let stored = try loadCredential()
        guard requiresSession else { return stored }
        guard let stored, case .official = stored.credential, let url, stored.covers(url) else {
            throw PlatformError.signedOut(String(localized: "请先登录官方账号。"))
        }
        return stored
    }

    /// The parts a renewal needs, for an official session sent to its own origin; nil for every other credential.
    private func refreshable(
        _ stored: StoredGatewayCredential?, for url: URL?
    ) -> (StoredGatewayCredential, AuthTokens, RefreshCoordinator)? {
        guard let stored, let url, stored.covers(url), case .official(let used) = stored.credential,
              let refreshCoordinator else { return nil }
        return (stored, used, refreshCoordinator)
    }

    private func renewedIfDue(
        _ stored: StoredGatewayCredential?, for url: URL?, generation: Int
    ) async throws -> StoredGatewayCredential? {
        guard let (credential, used, coordinator) = refreshable(stored, for: url), await coordinator.isDue(used) else {
            return stored
        }
        return try await renew(credential, used: used, coordinator: coordinator, generation: generation)
    }

    /// Rotates the session and returns the credential to use from now on.
    private func renew(
        _ stored: StoredGatewayCredential, used: AuthTokens, coordinator: RefreshCoordinator, generation: Int
    ) async throws -> StoredGatewayCredential {
        // Another request may already have rotated the session while this one was in flight: use what is stored now
        // rather than spending the refresh token a second time.
        if let current = try loadCredential(), case .official(let fresh) = current.credential,
           fresh.accessToken != used.accessToken {
            return current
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
        } catch let error as PlatformError where error.isRefusedRefresh {
            // The control plane refused the refresh token (expired, revoked, reuse detected): the session is over.
            // It is removed only if it is still the one that failed, so a sign-in that happened meanwhile survives.
            if let current = try? loadCredential(), current == stored {
                try? credentialStore.deleteCredential(for: session.profileId)
            }
            throw error.isSignedOut
                ? error : .signedOut(String(localized: "官方账号登录已失效，请重新登录。"), requestId: error.requestId)
        }
        // Anything else (offline, a 5xx) is not a sign-out: the session stays for the next attempt.
        try checkGeneration(generation)
        guard let current = try loadCredential(), case .official(let held) = current.credential else {
            // Signed out while the refresh was in flight: the renewed tokens belong to nobody.
            throw PlatformError.signedOut(String(localized: "官方账号已退出登录。"))
        }
        guard held.refreshToken == used.refreshToken else { return current }
        let saved = StoredGatewayCredential(origin: current.origin, credential: .official(renewed))
        // The request goes on with the renewed session either way. The app's coordinator has already tried to store it,
        // reports a failure and keeps the session until a later try works (`GatewaySettings.officialRefresh`).
        try? credentialStore.saveCredential(saved, for: session.profileId)
        return saved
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

extension PlatformError {
    /// The control plane's answer that a refresh token is of no use any more. Offline and 5xx are not.
    public var isRefusedRefresh: Bool { httpStatus == 401 || httpStatus == 403 }
}
