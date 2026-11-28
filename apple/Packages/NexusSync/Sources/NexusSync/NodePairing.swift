import Foundation

/// Errors raised while interpreting a pairing QR payload (§7.2). Equatable so
/// tests can assert the exact rejection.
public enum NodePairingError: Error, Equatable, Sendable {
    case malformedPayload
    case unsupportedVersion(Int)
    case unsupportedAPIMajor(Int)
    case insecureOrigin
    case missingField(String)
    case unknownScope(String)
}

/// The closed set of permissions a paired device can hold. Node administration is
/// intentionally not representable here: the server never grants it through
/// pairing, so there is nothing for the client to request or display.
public enum DeviceScope: String, CaseIterable, Sendable, Equatable {
    case aRead = "a.read"
    case aWrite = "a.write"
    case aSend = "a.send"
    case bRead = "b.read"
    case bCreate = "b.create"
    case syncCiphertext = "sync.ciphertext"

    /// A plain-language description of what the scope lets the node process, shown
    /// on the confirmation screen so the user sees the real boundary.
    public var capabilityDescription: String {
        switch self {
        case .aRead: return String(localized: "读取你授权的个人邮箱邮件")
        case .aWrite: return String(localized: "标记、归档或移动个人邮箱邮件")
        case .aSend: return String(localized: "通过你的个人邮箱发送邮件")
        case .bRead: return String(localized: "读取临时邮箱邮件")
        case .bCreate: return String(localized: "创建临时邮箱")
        case .syncCiphertext: return String(localized: "同步端到端加密的设备记录（不含明文邮件）")
        }
    }
}

/// A validated pairing invitation decoded from a scanned QR payload. Construction
/// fails closed: a non-HTTPS origin, an unsupported protocol version or an unknown
/// scope throws rather than silently trusting the node.
public struct PairingInvite: Sendable, Equatable {
    public static let supportedQRVersion = 1
    public static let supportedAPIMajor = 1

    public let origin: URL
    public let instanceID: String
    public let apiMajor: Int
    public let inviteID: String
    public let pairingCode: String
    public let scopes: [DeviceScope]

    private struct Payload: Decodable {
        let v: Int
        let origin: String
        let instance_id: String
        let api_major: Int
        let invite_id: String
        let pairing_code: String
        let scopes: [String]
    }

    public init(qrPayload: String) throws {
        guard let data = qrPayload.data(using: .utf8),
              let payload = try? JSONDecoder().decode(Payload.self, from: data) else {
            throw NodePairingError.malformedPayload
        }
        guard payload.v == Self.supportedQRVersion else {
            throw NodePairingError.unsupportedVersion(payload.v)
        }
        guard payload.api_major == Self.supportedAPIMajor else {
            throw NodePairingError.unsupportedAPIMajor(payload.api_major)
        }
        guard let url = URL(string: payload.origin), let scheme = url.scheme else {
            throw NodePairingError.missingField("origin")
        }
        // HTTPS is the default and the only scheme accepted here. A LAN pin/private
        // CA is a separate, explicitly-confirmed path; this initializer never
        // trusts http, so the app needs no NSAllowsArbitraryLoads to use it.
        guard scheme.lowercased() == "https", url.host?.isEmpty == false else {
            throw NodePairingError.insecureOrigin
        }
        guard !payload.instance_id.isEmpty else { throw NodePairingError.missingField("instance_id") }
        guard !payload.invite_id.isEmpty else { throw NodePairingError.missingField("invite_id") }
        guard !payload.pairing_code.isEmpty else { throw NodePairingError.missingField("pairing_code") }

        var scopes: [DeviceScope] = []
        for raw in payload.scopes {
            guard let scope = DeviceScope(rawValue: raw) else {
                throw NodePairingError.unknownScope(raw)
            }
            if !scopes.contains(scope) { scopes.append(scope) }
        }

        self.origin = url
        self.instanceID = payload.instance_id
        self.apiMajor = payload.api_major
        self.inviteID = payload.invite_id
        self.pairingCode = payload.pairing_code
        self.scopes = scopes
    }

    /// A short identifier for the confirmation screen. The host is what the user
    /// recognizes; the full origin is shown alongside by the UI.
    public var nodeFingerprint: String { origin.host ?? origin.absoluteString }

    /// Human-readable list of what this node will be able to process, derived from
    /// the invite's scopes.
    public var capabilitySummary: [String] { scopes.map(\.capabilityDescription) }

    /// The absolute redeem endpoint for this node.
    public var redeemURL: URL { origin.appendingPathComponent("api/device/v1/pair/redeem") }
}

/// The body a client POSTs to redeem an invite. The pairing code and the device's
/// own public key are the only secrets; no master key or mailbox credential is
/// ever part of it.
public struct PairingRedeemRequest: Sendable, Equatable {
    public let pairingCode: String
    public let deviceName: String
    public let devicePublicKeyBase64: String

    public init(invite: PairingInvite, deviceName: String, devicePublicKey: Data) {
        self.pairingCode = invite.pairingCode
        self.deviceName = deviceName
        self.devicePublicKeyBase64 = devicePublicKey.base64EncodedString()
    }

    public func jsonBody() throws -> Data {
        try JSONSerialization.data(withJSONObject: [
            "pairing_code": pairingCode,
            "device_name": deviceName,
            "device_public_key": devicePublicKeyBase64,
        ], options: [.sortedKeys])
    }
}

/// How the client is connecting to a node. The legacy mode exists only to let a
/// user knowingly attach an old master-key-only node; it is flagged full access so
/// the UI can warn that it is not scope-limited (§7.2.5).
public enum NodeConnectionMode: Sendable, Equatable {
    case scoped(PairingInvite)
    case legacyFullAccess(origin: URL)

    public var isLegacyFullAccess: Bool {
        if case .legacyFullAccess = self { return true }
        return false
    }

    /// A warning the UI must surface before a legacy connection is trusted. Scoped
    /// connections have none.
    public var warning: String? {
        switch self {
        case .scoped:
            return nil
        case .legacyFullAccess:
            return String(localized: "此节点使用旧协议，仅支持实例全权限主密钥；将以“实例全权限（旧协议）”方式连接，建议升级后撤销旧密钥。")
        }
    }
}
