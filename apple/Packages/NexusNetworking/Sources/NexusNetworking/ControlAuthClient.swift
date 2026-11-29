import Foundation
import NexusCore

/// One sign-in challenge: the nonce the identity token must carry, verbatim.
public struct SignInChallenge: Sendable, Equatable {
    public let challengeId: String
    /// Put into `ASAuthorizationAppleIDRequest.nonce` exactly as received. The control plane compares the
    /// identity token's `nonce` claim with this string byte for byte, so it must not be hashed or re-encoded.
    public let nonce: String
    public let expiresAtMs: Int64

    public init(challengeId: String, nonce: String, expiresAtMs: Int64) {
        self.challengeId = challengeId
        self.nonce = nonce
        self.expiresAtMs = expiresAtMs
    }
}

/// A session the control plane issued for an official account.
public struct ControlSession: Sendable, Equatable, CustomStringConvertible {
    public let userId: String
    public let deviceId: String
    public let tokens: AuthTokens
    /// True when this sign-in created the account.
    public let created: Bool

    public var description: String { "ControlSession(userId: \(userId), deviceId: \(deviceId), \(tokens))" }
}

/// The control plane's answer to `DELETE /me`: the account's access is already revoked, and its records are
/// scheduled for purge.
public struct AccountDeletionReceipt: Sendable, Equatable {
    public let userId: String
    /// The deletion job's state as the control plane reports it: `requested`, `revoking`, `purged` or `failed`.
    public let status: String
    /// When the account's sessions, devices and push tokens were revoked; 0 if the control plane has not recorded it.
    public let accessRevokedAtMs: Int64
    /// The earliest instant the account's records are purged.
    public let purgeAfterMs: Int64
    /// The control plane's statement that deleting the account does not cancel an Apple subscription.
    public let subscriptionNotice: String
    /// What happened to the app's Sign in with Apple authorization (`apple_revocation`); nil when the control plane
    /// did not say (an older server). The deletion stands whatever this is.
    public let appleRevocation: AppleRevocation?

    public init(
        userId: String, status: String, accessRevokedAtMs: Int64, purgeAfterMs: Int64, subscriptionNotice: String,
        appleRevocation: AppleRevocation? = nil
    ) {
        self.userId = userId
        self.status = status
        self.accessRevokedAtMs = accessRevokedAtMs
        self.purgeAfterMs = purgeAfterMs
        self.subscriptionNotice = subscriptionNotice
        self.appleRevocation = appleRevocation
    }
}

/// The control plane's `apple_revocation`: whether Apple confirmed that the app's Sign in with Apple authorization was
/// revoked when the account was deleted. Only `revoked` means it was; every other value means the person has to stop
/// the app using their Apple Account themselves.
public enum AppleRevocation: Sendable, Equatable {
    /// Apple confirmed the revocation.
    case revoked
    /// Apple refused the authorization code (expired, used, or not this app's).
    case codeRefused
    /// Apple could not be reached or answered with an error.
    case failed
    /// The app sent no authorization code.
    case noCode
    /// The control plane has no Sign in with Apple key configured.
    case notConfigured
    /// A value this build does not know: treated as not confirmed.
    case unknown(String)

    public init(rawValue: String) {
        switch rawValue {
        case "revoked": self = .revoked
        case "code_refused": self = .codeRefused
        case "failed": self = .failed
        case "no_code": self = .noCode
        case "not_configured": self = .notConfigured
        default: self = .unknown(rawValue)
        }
    }

    public var isConfirmed: Bool { self == .revoked }
}

/// The official control plane's account endpoints: authentication (`/api/control/v1/auth/*`) and deleting the
/// account (`DELETE /api/control/v1/me`).
///
/// It is deliberately separate from `APIClient`: these calls are what obtain and rotate a session, so they must
/// not themselves go through the 401-refresh path, and the sign-in requests carry no credential at all. Only
/// `revokeSession` and `deleteAccount` present the access token, because the control plane acts on the session
/// family or the account it belongs to.
public actor ControlAuthClient {
    private let base: URL
    private let loader: HTTPDataLoading
    private let decoder: JSONDecoder
    private let encoder: JSONEncoder

    public init(origin: URL, loader: HTTPDataLoading) {
        var root = origin.absoluteString
        while root.hasSuffix("/") { root.removeLast() }
        self.base = URL(string: root + "/api/control/v1") ?? origin
        self.loader = loader
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        self.decoder = decoder
        let encoder = JSONEncoder()
        encoder.keyEncodingStrategy = .convertToSnakeCase
        self.encoder = encoder
    }

    /// `POST /auth/challenges` -> 201 `{challenge_id, nonce, expires_at_ms}`.
    public func createChallenge(deviceHint: String? = nil) async throws -> SignInChallenge {
        struct Body: Encodable { let deviceHint: String? }
        struct Reply: Decodable { let challengeId: String; let nonce: String; let expiresAtMs: Int64 }
        let reply: Reply = try await call("POST", "/auth/challenges", body: Body(deviceHint: deviceHint))
        guard !reply.challengeId.isEmpty, !reply.nonce.isEmpty else {
            throw PlatformError(code: .unknown, message: "The sign-in challenge is incomplete", httpStatus: 502)
        }
        return SignInChallenge(challengeId: reply.challengeId, nonce: reply.nonce, expiresAtMs: reply.expiresAtMs)
    }

    /// `POST /auth/apple` with the identity token Sign in with Apple returned for the challenge's nonce.
    public func signInWithApple(
        challengeId: String, identityToken: String, deviceId: String, deviceLabel: String,
        attestationObject: String? = nil
    ) async throws -> ControlSession {
        struct Body: Encodable {
            let challengeId: String
            let identityToken: String
            let deviceId: String
            let deviceLabel: String
            let attestationObject: String?
        }
        let reply: SessionReply = try await call("POST", "/auth/apple", body: Body(
            challengeId: challengeId, identityToken: identityToken, deviceId: deviceId,
            deviceLabel: deviceLabel, attestationObject: attestationObject
        ))
        // The account token is what StoreKit binds purchases to. The control plane states it only when the deployment
        // sells subscriptions, so an absent one is carried as empty: the purchase path refuses an empty token, so no
        // purchase can go unattributed. A malformed one means the two sides disagree about its format, and the
        // sign-in is refused rather than surfacing later as a purchase nobody can attribute.
        let account = reply.appAccountToken ?? ""
        guard account.isEmpty || UUID(uuidString: account) != nil else {
            throw PlatformError(code: .unknown, message: "The session carries no usable app account token", httpStatus: 502)
        }
        return reply.session(appAccountToken: account)
    }

    /// `POST /auth/refresh`. The answer has the sign-in shape; when it omits the account token the result carries
    /// an empty one and the caller keeps the token it already holds.
    public func refresh(refreshToken: String) async throws -> AuthTokens {
        struct Body: Encodable { let refreshToken: String }
        let reply: SessionReply = try await call("POST", "/auth/refresh", body: Body(refreshToken: refreshToken))
        let account = reply.appAccountToken.flatMap { UUID(uuidString: $0) != nil ? $0 : nil } ?? ""
        return reply.session(appAccountToken: account).tokens
    }

    /// Rotates `tokens`, keeping their account token when the answer does not restate it.
    public func refresh(_ tokens: AuthTokens) async throws -> AuthTokens {
        let renewed = try await refresh(refreshToken: tokens.refreshToken)
        guard renewed.appAccountToken.isEmpty else { return renewed }
        return AuthTokens(
            accessToken: renewed.accessToken, refreshToken: renewed.refreshToken,
            expiresAtMs: renewed.expiresAtMs, appAccountToken: tokens.appAccountToken
        )
    }

    /// `DELETE /auth/session` with the access token and the refresh token: revokes the whole session family on
    /// the server. The caller deletes its local copy afterwards whatever the answer, and reports whether the
    /// server confirmed.
    public func revokeSession(_ tokens: AuthTokens) async throws {
        struct Body: Encodable { let refreshToken: String }
        _ = try await raw("DELETE", "/auth/session", body: Body(refreshToken: tokens.refreshToken),
                          bearer: tokens.accessToken)
    }

    /// `DELETE /me` with the access token -> 202 with the receipt. The control plane revokes every session, device
    /// and push token of the account the token belongs to and schedules its records for purge; it does not cancel an
    /// Apple subscription. The caller presents a current access token (rotating an expired one first) and deletes its
    /// local session only once this returns.
    ///
    /// `appleAuthorizationCode` is the single-use code from the Sign in with Apple the user confirmed the deletion
    /// with. It is the body's only field; the control plane exchanges it and revokes the app's Apple authorization
    /// after accepting the deletion (App Store Review Guideline 5.1.1(v)). Without one no body is sent.
    public func deleteAccount(
        _ tokens: AuthTokens, appleAuthorizationCode: String? = nil
    ) async throws -> AccountDeletionReceipt {
        struct Reply: Decodable {
            let userId: String
            let status: String
            let accessRevokedAtMs: Int64
            let purgeAfterMs: Int64
            let subscriptionNotice: String
            let appleRevocation: String?
        }
        struct Body: Encodable { let appleAuthorizationCode: String }
        let code = appleAuthorizationCode?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let body: (any Encodable)? = code.isEmpty ? nil : Body(appleAuthorizationCode: code)
        let reply: Reply = try await call("DELETE", "/me", body: body, bearer: tokens.accessToken)
        return AccountDeletionReceipt(
            userId: reply.userId, status: reply.status, accessRevokedAtMs: reply.accessRevokedAtMs,
            purgeAfterMs: reply.purgeAfterMs, subscriptionNotice: reply.subscriptionNotice,
            appleRevocation: reply.appleRevocation.map(AppleRevocation.init(rawValue:))
        )
    }

    /// `POST /me/push-tokens` -> 201. Registers this device's APNs token (hex) so the account's wake pushes reach
    /// it; the control plane keeps only the newest token per device.
    public func registerPushToken(
        _ tokens: AuthTokens, token: String, environment: String, deviceId: String
    ) async throws {
        struct Body: Encodable { let token: String; let environment: String; let deviceId: String }
        _ = try await raw("POST", "/me/push-tokens", body: Body(token: token, environment: environment, deviceId: deviceId),
                          bearer: tokens.accessToken)
    }

    private struct SessionReply: Decodable {
        let userId: String
        let deviceId: String
        let accessToken: String
        let refreshToken: String
        let expiresAtMs: Int64
        let created: Bool?
        let appAccountToken: String?

        func session(appAccountToken: String) -> ControlSession {
            ControlSession(
                userId: userId, deviceId: deviceId,
                tokens: AuthTokens(
                    accessToken: accessToken, refreshToken: refreshToken,
                    expiresAtMs: expiresAtMs, appAccountToken: appAccountToken
                ),
                created: created ?? false
            )
        }
    }

    private func call<T: Decodable>(
        _ method: String, _ path: String, body: (any Encodable)?, bearer: String? = nil
    ) async throws -> T {
        let data = try await raw(method, path, body: body, bearer: bearer)
        do {
            return try decoder.decode(T.self, from: data)
        } catch {
            throw PlatformError(code: .unknown, message: "The control plane answered outside its contract", httpStatus: 502)
        }
    }

    /// A nil `body` sends none at all, not an empty JSON object.
    private func raw(_ method: String, _ path: String, body: (any Encodable)?, bearer: String?) async throws -> Data {
        guard let url = URL(string: base.absoluteString + path) else {
            throw PlatformError(code: .invalidRequest, message: "Invalid control URL")
        }
        var request = URLRequest(url: url)
        request.httpMethod = method
        if let body {
            request.httpBody = try encoder.encode(body)
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }
        if let bearer {
            request.setValue("Bearer \(bearer)", forHTTPHeaderField: "Authorization")
        }
        let (data, response): (Data, URLResponse)
        do {
            (data, response) = try await loader.data(for: request)
        } catch {
            if Task.isCancelled { throw CancellationError() }
            throw PlatformError(
                code: .capacityUnavailable, message: "Network request failed: \(error.localizedDescription)",
                httpStatus: 503
            )
        }
        guard let http = response as? HTTPURLResponse else {
            throw PlatformError(code: .unknown, message: "Invalid non-HTTP response")
        }
        guard (200..<300).contains(http.statusCode) else {
            throw APIClient.platformError(data: data, statusCode: http.statusCode)
        }
        return data
    }
}
