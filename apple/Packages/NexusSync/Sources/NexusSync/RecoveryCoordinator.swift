import CryptoKit
import Foundation

/// Raised when a device join is attempted without the explicit trusted
/// confirmation §7.3 requires.
public enum JoinError: Error, Equatable, Sendable {
    case notConfirmed
    case notSponsorKey
}

/// High-entropy recovery material shown to the user once. The group key can be
/// wrapped under a key derived from it, giving a user with the material a recovery
/// path that does not depend on another trusted device. It is never exported
/// automatically — the caller decides when to surface it, and losing it with no
/// trusted device means old ciphertext may be unrecoverable (§7.4).
public struct RecoveryMaterial: Sendable, Equatable {
    public let secret: Data

    public init(secret: Data) {
        self.secret = secret
    }

    public static func generate() -> RecoveryMaterial {
        RecoveryMaterial(secret: SymmetricKey(size: .bits256).withUnsafeBytes { Data($0) })
    }

    /// A transcribable phrase for offline storage.
    public var phrase: String { secret.base64EncodedString() }

    public init?(phrase: String) {
        guard let data = Data(base64Encoded: phrase), data.count == 32 else { return nil }
        self.secret = data
    }
}

/// A group key wrapped under recovery material. Opaque; safe to store next to the
/// ciphertext because it is useless without the material.
public struct RecoveryWrappedKey: Sendable, Equatable, Codable {
    public let groupID: String
    public let epoch: UInt64
    public let ciphertext: Data

    public init(groupID: String, epoch: UInt64, ciphertext: Data) {
        self.groupID = groupID
        self.epoch = epoch
        self.ciphertext = ciphertext
    }

    private func context() -> Data { Data("nexusmail.sync.recovery\u{1f}\(groupID)\u{1f}\(epoch)".utf8) }

    private static func deriveKey(from material: RecoveryMaterial, context: Data) -> SymmetricKey {
        HKDF<SHA256>.deriveKey(
            inputKeyMaterial: SymmetricKey(data: material.secret),
            salt: Data("nexusmail.sync.recovery.salt".utf8),
            info: context, outputByteCount: 32
        )
    }

    public static func wrap(groupKey: SyncGroupKey, material: RecoveryMaterial) throws -> RecoveryWrappedKey {
        let header = RecoveryWrappedKey(groupID: groupKey.groupID, epoch: groupKey.epoch, ciphertext: Data())
        let key = deriveKey(from: material, context: header.context())
        let box = try ChaChaPoly.seal(groupKey.rawKey(), using: key, authenticating: header.context())
        return RecoveryWrappedKey(groupID: groupKey.groupID, epoch: groupKey.epoch, ciphertext: box.combined)
    }

    public func unwrap(material: RecoveryMaterial) throws -> SyncGroupKey {
        let key = RecoveryWrappedKey.deriveKey(from: material, context: context())
        guard let box = try? ChaChaPoly.SealedBox(combined: ciphertext),
              let raw = try? ChaChaPoly.open(box, using: key, authenticating: context()) else {
            throw SyncCryptoError.contextMismatch
        }
        return SyncGroupKey(groupID: groupID, epoch: epoch, symmetricKey: SymmetricKey(data: raw))
    }
}

/// Coordinates adding a device to a sync group and rotating the group key when one
/// is revoked. Adding a device is never automatic: it requires an explicit trusted
/// confirmation — a matching short authentication string or recovery material — so
/// signing in to the same official account is not enough to obtain the sync key.
public enum RecoveryCoordinator {
    /// A 6-digit short authentication string derived from both device identities
    /// and the group id, order-independent so both devices compute the same value
    /// to read aloud and compare.
    public static func shortAuthString(
        _ a: DevicePublicIdentity, _ b: DevicePublicIdentity, groupID: String
    ) -> String {
        let keys = [a.signingPublicKey, b.signingPublicKey].sorted { $0.lexicographicallyPrecedes($1) }
        var hasher = SHA256()
        hasher.update(data: Data("nexusmail.sync.sas\u{1f}\(groupID)\u{1f}".utf8))
        for key in keys { hasher.update(data: key) }
        let digest = hasher.finalize()
        let value = digest.prefix(4).reduce(0) { ($0 << 8) | UInt32($1) }
        return String(format: "%06u", value % 1_000_000)
    }

    /// Authorises a new device, producing its membership entry and a key wrapped
    /// for it — but only when the sponsor has explicitly confirmed trust. Without
    /// confirmation it fails closed.
    public static func authorizeJoin(
        newDevice: DevicePublicIdentity, groupKey: SyncGroupKey, sponsor: DeviceKeyPair,
        confirmed: Bool, nowMs: Int64
    ) throws -> (membership: DeviceMembership, wrappedKey: WrappedGroupKey) {
        guard confirmed else { throw JoinError.notConfirmed }
        let membership = DeviceMembership(
            identity: newDevice, addedAtMs: nowMs, addedByDeviceID: sponsor.deviceID
        )
        let wrapped = try WrappedGroupKey.wrap(groupKey: groupKey, recipient: newDevice, sender: sponsor)
        return (membership, wrapped)
    }

    /// Revokes a device and returns the rotated group key. The revoked device is
    /// marked in the ledger and receives no new wrap; the caller re-wraps the
    /// rotated key for the remaining active members. Content the revoked device
    /// already decrypted cannot be recalled — only future content is protected.
    public static func revokeAndRotate(
        _ deviceID: String, ledger: inout DeviceMembershipLedger, groupKey: SyncGroupKey, nowMs: Int64
    ) -> SyncGroupKey {
        ledger.revoke(deviceID, atMs: nowMs)
        return groupKey.rotated()
    }

    /// Wraps a (typically rotated) group key for every active member except the
    /// sponsor, which already holds it. A revoked device is not an active member,
    /// so it is never a recipient — this is what makes "a revoked device gets no
    /// new key" true in the honest distribution path, independent of the fact that
    /// the wrap primitive itself cannot un-give a key already handed out.
    public static func rewrapForActiveMembers(
        groupKey: SyncGroupKey, ledger: DeviceMembershipLedger, sponsor: DeviceKeyPair, nowMs: Int64
    ) throws -> [WrappedGroupKey] {
        try ledger.activeMembers(nowMs)
            .filter { $0.identity.deviceID != sponsor.deviceID }
            .map { try WrappedGroupKey.wrap(groupKey: groupKey, recipient: $0.identity, sender: sponsor) }
    }
}
