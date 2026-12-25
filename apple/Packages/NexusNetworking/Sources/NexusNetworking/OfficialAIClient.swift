import Foundation
import NexusCore

/// An official account's AI allowance today (the relay's `Quota`).
public struct OfficialAIQuota: Sendable, Equatable, Decodable {
    public let day: String
    public let used: Int
    public let limit: Int
    /// When the next UTC+8 day starts, UTC Unix milliseconds.
    public let resetAtMs: Int64
    public let features: [String]

    public init(day: String, used: Int, limit: Int, resetAtMs: Int64, features: [String]) {
        self.day = day; self.used = used; self.limit = limit; self.resetAtMs = resetAtMs; self.features = features
    }

    public var remaining: Int { max(0, limit - used) }
}

/// Why the official AI could not answer, in the relay's terms.
public enum OfficialAIError: Error, Sendable, Equatable {
    /// No valid official account session.
    case signInRequired
    /// Today's allowance is used up; it comes back at the quota's `resetAtMs`.
    case quotaExceeded(OfficialAIQuota?)
    /// The account's plan does not include the feature.
    case notInPlan
    /// Too many requests from this account; try again after the delay.
    case rateLimited(retryAfterSeconds: Int)
    /// The feature is not offered in this App Store region.
    case regionUnavailable
    /// No model can answer now (nothing was charged), or the relay is busy or down.
    case unavailable
    /// The request was outside the relay's limits.
    case invalidRequest
}

/// The answer to a translation: the pieces in the order asked, an empty string where one could not be translated.
public struct OfficialAITranslation: Sendable, Equatable {
    public let pieces: [String]
    public let quota: OfficialAIQuota?

    public init(pieces: [String], quota: OfficialAIQuota?) {
        self.pieces = pieces
        self.quota = quota
    }
}

/// The official AI relay (`/api/ai`, `api/ai-v1.openapi.yaml`), on the overseas (Tokyo) origin.
///
/// The one call in the app that sends a personal message's text to an official service, made only when the person
/// taps Translate and the official allowance is the engine. Every call presents the control plane's access token
/// and the App Store region; the relay stores and logs none of the text.
public actor OfficialAIClient {
    private let base: URL
    private let loader: HTTPDataLoading
    private let decoder: JSONDecoder

    public init(origin: URL, loader: HTTPDataLoading) {
        var root = origin.absoluteString
        while root.hasSuffix("/") { root.removeLast() }
        self.base = URL(string: root + "/api/ai") ?? origin
        self.loader = loader
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        self.decoder = decoder
    }

    /// `GET /v1/account/usage`.
    public func usage(_ tokens: AuthTokens, storefront: String?) async throws -> OfficialAIQuota {
        let data = try await raw("GET", "/v1/account/usage", body: nil, bearer: tokens.accessToken, storefront: storefront)
        guard let quota = try? decoder.decode(OfficialAIQuota.self, from: data) else { throw OfficialAIError.unavailable }
        return quota
    }

    /// `POST /v1/translate`: one message, one unit of the allowance.
    public func translate(_ tokens: AuthTokens, target: String, pieces: [String], storefront: String?) async throws -> OfficialAITranslation {
        struct Body: Encodable { let target: String; let pieces: [String] }
        struct Reply: Decodable { let pieces: [String]; let quota: OfficialAIQuota? }
        let body = try JSONEncoder().encode(Body(target: target, pieces: pieces))
        let data = try await raw("POST", "/v1/translate", body: body, bearer: tokens.accessToken, storefront: storefront)
        guard let reply = try? decoder.decode(Reply.self, from: data), reply.pieces.count == pieces.count else {
            throw OfficialAIError.unavailable
        }
        return OfficialAITranslation(pieces: reply.pieces, quota: reply.quota)
    }

    private func raw(_ method: String, _ path: String, body: Data?, bearer: String, storefront: String?) async throws -> Data {
        guard let url = URL(string: base.absoluteString + path) else { throw OfficialAIError.invalidRequest }
        var request = URLRequest(url: url, timeoutInterval: 130)
        request.httpMethod = method
        request.cachePolicy = .reloadIgnoringLocalAndRemoteCacheData
        request.setValue("Bearer \(bearer)", forHTTPHeaderField: "Authorization")
        if let storefront, storefront.count == 3 { request.setValue(storefront, forHTTPHeaderField: "X-NexusMail-Storefront") }
        if let body {
            request.httpBody = body
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }
        let (data, response): (Data, URLResponse)
        do {
            (data, response) = try await loader.data(for: request)
        } catch {
            if Task.isCancelled { throw CancellationError() }
            throw OfficialAIError.unavailable
        }
        guard let http = response as? HTTPURLResponse else { throw OfficialAIError.unavailable }
        guard (200..<300).contains(http.statusCode) else {
            throw Self.error(data: data, status: http.statusCode, retryAfter: http.value(forHTTPHeaderField: "Retry-After"))
        }
        return data
    }

    /// The case for an error response from the relay.
    public static func error(data: Data, status: Int, retryAfter: String?) -> OfficialAIError {
        struct Envelope: Decodable {
            struct Inner: Decodable {
                struct Details: Decodable { let quota: OfficialAIQuota? }
                let code: String
                let details: Details?
            }
            let error: Inner
        }
        let decoder = JSONDecoder()
        decoder.keyDecodingStrategy = .convertFromSnakeCase
        let envelope = try? decoder.decode(Envelope.self, from: data)
        switch envelope?.error.code {
        case "sign_in_required": return .signInRequired
        case "quota_exceeded": return .quotaExceeded(envelope?.error.details?.quota)
        case "feature_not_in_plan": return .notInPlan
        case "rate_limited": return .rateLimited(retryAfterSeconds: Int(retryAfter ?? "") ?? 30)
        case "region_unavailable": return .regionUnavailable
        case "invalid_request", "payload_too_large": return .invalidRequest
        default: return status == 401 ? .signInRequired : .unavailable
        }
    }
}
