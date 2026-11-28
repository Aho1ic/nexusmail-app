import CryptoKit
import Foundation

/// A group's symmetric content key at a given epoch. Not Codable: the raw key is
/// never serialised to a store. Rotating on revoke bumps the epoch so records and
/// wrapped keys from before the rotation no longer match (§7.4).
public struct SyncGroupKey: Sendable {
    public let groupID: String
    public let epoch: UInt64
    public let symmetricKey: SymmetricKey

    public init(groupID: String, epoch: UInt64, symmetricKey: SymmetricKey) {
        self.groupID = groupID
        self.epoch = epoch
        self.symmetricKey = symmetricKey
    }

    /// A fresh random content key for a new group at epoch 0.
    public static func create(groupID: String) -> SyncGroupKey {
        SyncGroupKey(groupID: groupID, epoch: 0, symmetricKey: SymmetricKey(size: .bits256))
    }

    /// A new random key at the next epoch, used after a device is revoked so the
    /// revoked device's copy of the previous key no longer decrypts new content.
    public func rotated() -> SyncGroupKey {
        SyncGroupKey(groupID: groupID, epoch: epoch + 1, symmetricKey: SymmetricKey(size: .bits256))
    }

    func rawKey() -> Data {
        symmetricKey.withUnsafeBytes { Data($0) }
    }
}

/// Membership of one device in a sync group, including who added it and whether it
/// has been revoked. Codable so a signed membership ledger can be synced, but it
/// carries only public identities.
public struct DeviceMembership: Sendable, Equatable, Codable {
    public let identity: DevicePublicIdentity
    public let addedAtMs: Int64
    public var revokedAtMs: Int64 // 0 while active
    public let addedByDeviceID: String

    public init(identity: DevicePublicIdentity, addedAtMs: Int64, revokedAtMs: Int64 = 0, addedByDeviceID: String) {
        self.identity = identity
        self.addedAtMs = addedAtMs
        self.revokedAtMs = revokedAtMs
        self.addedByDeviceID = addedByDeviceID
    }

    public func isActive(_ nowMs: Int64) -> Bool {
        revokedAtMs == 0 || nowMs < revokedAtMs
    }
}

/// The set of devices in a group. Accepting a record or a wrapped key is gated on
/// this ledger: a sender that is not an active member here is rejected before any
/// decryption is attempted.
public struct DeviceMembershipLedger: Sendable, Equatable, Codable {
    public let groupID: String
    public private(set) var members: [String: DeviceMembership]

    public init(groupID: String, members: [DeviceMembership] = []) {
        self.groupID = groupID
        self.members = Dictionary(uniqueKeysWithValues: members.map { ($0.identity.deviceID, $0) })
    }

    public func member(_ deviceID: String) -> DeviceMembership? { members[deviceID] }

    public func isActiveMember(_ deviceID: String, nowMs: Int64) -> Bool {
        members[deviceID]?.isActive(nowMs) ?? false
    }

    public func activeMembers(_ nowMs: Int64) -> [DeviceMembership] {
        members.values.filter { $0.isActive(nowMs) }.sorted { $0.identity.deviceID < $1.identity.deviceID }
    }

    public mutating func add(_ member: DeviceMembership) {
        members[member.identity.deviceID] = member
    }

    @discardableResult
    public mutating func revoke(_ deviceID: String, atMs: Int64) -> Bool {
        guard var existing = members[deviceID], existing.revokedAtMs == 0 else { return false }
        existing.revokedAtMs = atMs
        members[deviceID] = existing
        return true
    }
}

/// A group content key wrapped for one recipient device. The cloud and the node
/// only ever store this: ECDH(sender, recipient) → HKDF → AEAD over the raw key,
/// authenticated with context so a wrap cannot be moved to another group, epoch or
/// recipient, and signed so the recipient can confirm it came from a trusted member.
public struct WrappedGroupKey: Sendable, Equatable, Codable {
    public let groupID: String
    public let epoch: UInt64
    public let recipientDeviceID: String
    public let senderDeviceID: String
    public let ciphertext: Data
    public let signature: Data

    public init(
        groupID: String, epoch: UInt64, recipientDeviceID: String, senderDeviceID: String,
        ciphertext: Data, signature: Data
    ) {
        self.groupID = groupID
        self.epoch = epoch
        self.recipientDeviceID = recipientDeviceID
        self.senderDeviceID = senderDeviceID
        self.ciphertext = ciphertext
        self.signature = signature
    }

    private func context() -> Data {
        Data("\(groupID)\u{1f}\(epoch)\u{1f}\(recipientDeviceID)\u{1f}\(senderDeviceID)".utf8)
    }

    private static func derive(shared: SharedSecret, context: Data) -> SymmetricKey {
        shared.hkdfDerivedSymmetricKey(
            using: SHA256.self, salt: Data("nexusmail.sync.keywrap".utf8),
            sharedInfo: context, outputByteCount: 32
        )
    }

    /// Wraps a group key for a recipient device. The sender must hold the group key
    /// and its own private keys.
    public static func wrap(
        groupKey: SyncGroupKey, recipient: DevicePublicIdentity, sender: DeviceKeyPair
    ) throws -> WrappedGroupKey {
        let shared = try sender.agreement.sharedSecretFromKeyAgreement(with: try recipient.agreementKey())
        let header = WrappedGroupKey(
            groupID: groupKey.groupID, epoch: groupKey.epoch,
            recipientDeviceID: recipient.deviceID, senderDeviceID: sender.deviceID,
            ciphertext: Data(), signature: Data()
        )
        let wrapKey = derive(shared: shared, context: header.context())
        let box = try ChaChaPoly.seal(groupKey.rawKey(), using: wrapKey, authenticating: header.context())
        let signature = try sender.signing.signature(for: header.context() + box.combined)
        return WrappedGroupKey(
            groupID: groupKey.groupID, epoch: groupKey.epoch,
            recipientDeviceID: recipient.deviceID, senderDeviceID: sender.deviceID,
            ciphertext: box.combined, signature: signature
        )
    }

    /// Unwraps a group key, verifying the sender is an active member and signed the
    /// wrap, and that this device is the intended recipient.
    public func unwrap(recipient: DeviceKeyPair, ledger: DeviceMembershipLedger, nowMs: Int64) throws -> SyncGroupKey {
        guard recipientDeviceID == recipient.deviceID else { throw SyncCryptoError.wrongRecipient }
        guard let member = ledger.member(senderDeviceID) else { throw SyncCryptoError.notAMember }
        guard member.isActive(nowMs) else { throw SyncCryptoError.memberRevoked }
        let signingKey = try member.identity.signingKey()
        guard signingKey.isValidSignature(signature, for: context() + ciphertext) else {
            throw SyncCryptoError.signatureInvalid
        }
        let shared = try recipient.agreement.sharedSecretFromKeyAgreement(with: try member.identity.agreementKey())
        let wrapKey = WrappedGroupKey.derive(shared: shared, context: context())
        guard let box = try? ChaChaPoly.SealedBox(combined: ciphertext),
              let raw = try? ChaChaPoly.open(box, using: wrapKey, authenticating: context()) else {
            throw SyncCryptoError.contextMismatch
        }
        return SyncGroupKey(groupID: groupID, epoch: epoch, symmetricKey: SymmetricKey(data: raw))
    }
}
