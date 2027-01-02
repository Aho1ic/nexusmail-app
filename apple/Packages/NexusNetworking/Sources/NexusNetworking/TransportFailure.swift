import Foundation
import NexusCore
import Security

extension PlatformError {
    /// What a request that brought no answer is reported as. A refused certificate is told apart from every other cause: the
    /// server is there, and "check the network" sends whoever runs it to the wrong place. The code stays the one of an
    /// unreachable server, so whatever retries, waits or keeps its cache on that goes on as before.
    static func noAnswer(_ error: any Error) -> PlatformError {
        let reason = certificateFault(error)
        let message = switch reason {
        case PlatformErrorReason.certificateExpired:
            String(localized: "服务器的证书已过期，或还没到生效日期。请更新服务器上的证书；证书没有过期时，请检查这台设备的日期和时间。")
        case PlatformErrorReason.certificateWrongName:
            String(localized: "服务器的证书不是签给这个地址的。请改用证书上写的域名，或给服务器换一张包含这个地址的证书。")
        case PlatformErrorReason.certificateUntrusted:
            String(localized: "服务器的证书不受这台设备信任：它可能是自签名的，或者签发它的 CA 没有在这台设备上安装并信任；也可能是当前网络或代理换掉了证书。")
        case PlatformErrorReason.certificateNotAccepted:
            String(localized: "系统不接受服务器的这张证书：它可能不符合要求（有效期不超过 825 天，签名用 SHA-256 或更强的算法，RSA 密钥至少 2048 位，用途包含服务器身份验证），也可能已被吊销。请给服务器换一张证书；自签名的证书，或者自己的 CA，还要在这台设备上安装并信任。")
        default:
            String(localized: "无法连接服务器，请检查网络后重试。")
        }
        return PlatformError(code: .capacityUnavailable, message: message, httpStatus: 503, reason: reason)
    }

    /// The reason a certificate was refused for, nil when that was not what ended the request. `URLSession` gives the same
    /// code (`serverCertificateUntrusted`) for an expired certificate and one for another name (tried 2026-12-29), so the
    /// trust it hands over is asked.
    private static func certificateFault(_ error: any Error) -> String? {
        guard let error = error as? URLError else { return nil }
        var fault: CFError?
        if let trust = error.failureURLPeerTrust, !SecTrustEvaluateWithError(trust, &fault), let fault {
            switch OSStatus(truncatingIfNeeded: CFErrorGetCode(fault)) {
            case errSecCertificateExpired, errSecCertificateNotValidYet: return PlatformErrorReason.certificateExpired
            case errSecHostNameMismatch: return PlatformErrorReason.certificateWrongName
            case errSecNotTrusted, errSecCreateChainFailed, errSecTrustSettingDeny: return PlatformErrorReason.certificateUntrusted
            // What the system asks of every certificate, of a trusted CA's too: how long it is valid, its signature, its key.
            // It names these before a CA that is not trusted (tried 2026-12-29), so the sentence has both.
            default: return PlatformErrorReason.certificateNotAccepted
            }
        }
        switch error.code {
        case .serverCertificateHasBadDate, .serverCertificateNotYetValid: return PlatformErrorReason.certificateExpired
        case .serverCertificateUntrusted, .serverCertificateHasUnknownRoot: return PlatformErrorReason.certificateUntrusted
        default: return nil
        }
    }
}
