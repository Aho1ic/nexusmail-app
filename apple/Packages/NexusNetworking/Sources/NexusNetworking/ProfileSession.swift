import Foundation
import NexusCore

/// URLSession delegate enforcing cross-origin redirect security per §4.4.
public final class SecureRedirectDelegate: NSObject, URLSessionTaskDelegate, @unchecked Sendable {
    public override init() {
        super.init()
    }

    public func urlSession(
        _ session: URLSession,
        task: URLSessionTask,
        willPerformHTTPRedirection response: HTTPURLResponse,
        newRequest request: URLRequest,
        completionHandler: @escaping @Sendable (URLRequest?) -> Void
    ) {
        guard let originalURL = task.currentRequest?.url,
              let targetURL = request.url else {
            completionHandler(request)
            return
        }

        // 1. Block downgrade from HTTPS to HTTP
        if originalURL.scheme?.lowercased() == "https" && targetURL.scheme?.lowercased() != "https" {
            completionHandler(nil)
            return
        }

        // 2. Strip Authorization and sensitive credentials if cross-origin (different host or port). The legacy
        // instance key travels in X-API-Key, so it is stripped with the bearer token.
        let isSameOrigin = (originalURL.host?.lowercased() == targetURL.host?.lowercased()) &&
                           (originalURL.port == targetURL.port)

        if !isSameOrigin {
            var sanitized = request
            sanitized.setValue(nil, forHTTPHeaderField: "Authorization")
            sanitized.setValue(nil, forHTTPHeaderField: "X-API-Key")
            sanitized.setValue(nil, forHTTPHeaderField: "X-Nexus-Signature")
            sanitized.setValue(nil, forHTTPHeaderField: "Cookie")
            completionHandler(sanitized)
            return
        }

        completionHandler(request)
    }
}

/// An isolated networking session dedicated to a single Profile.
public final class ProfileSession: @unchecked Sendable {
    public let profileId: ProfileID
    private var currentGeneration: Int
    private let lock = NSLock()
    public let urlSession: URLSession
    /// The profile's session for its realtime WebSocket. Same isolation as `urlSession`, without the 60-second
    /// resource limit: that limit bounds a REST call, and on a socket it closed the connection every minute. The
    /// gateway pings every 20 seconds, so the request timeout still notices a dead connection.
    public let webSocketSession: URLSession

    public init(profileId: ProfileID, initialGeneration: Int = 1) {
        self.profileId = profileId
        self.currentGeneration = initialGeneration

        let config = URLSessionConfiguration.ephemeral
        config.httpCookieAcceptPolicy = .never
        config.httpShouldSetCookies = false
        config.requestCachePolicy = .reloadIgnoringLocalCacheData
        config.timeoutIntervalForRequest = 30
        config.timeoutIntervalForResource = 60

        let delegate = SecureRedirectDelegate()
        self.urlSession = URLSession(configuration: config, delegate: delegate, delegateQueue: nil)

        let socketConfig = URLSessionConfiguration.ephemeral
        socketConfig.httpCookieAcceptPolicy = .never
        socketConfig.httpShouldSetCookies = false
        socketConfig.requestCachePolicy = .reloadIgnoringLocalCacheData
        socketConfig.timeoutIntervalForRequest = 30
        self.webSocketSession = URLSession(configuration: socketConfig, delegate: SecureRedirectDelegate(), delegateQueue: nil)
    }

    deinit {
        urlSession.invalidateAndCancel()
        webSocketSession.invalidateAndCancel()
    }

    /// Increments generation on profile switch to invalidate late responses.
    @discardableResult
    public func incrementGeneration() -> Int {
        lock.lock()
        defer { lock.unlock() }
        currentGeneration += 1
        return currentGeneration
    }

    public var generation: Int {
        lock.lock()
        defer { lock.unlock() }
        return currentGeneration
    }

    public func isCurrentGeneration(_ gen: Int) -> Bool {
        lock.lock()
        defer { lock.unlock() }
        return currentGeneration == gen
    }
}
