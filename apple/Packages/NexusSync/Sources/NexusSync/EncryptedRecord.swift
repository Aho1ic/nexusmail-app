import CryptoKit
import Foundation

/// Errors from the encrypted sync layer. Equatable so tests can assert the exact
/// fail-closed reason.
public enum SyncCryptoError: Error, Equatable, Sendable {
    case notAMember
    case memberRevoked
    case signatureInvalid
    case contextMismatch
    case keyEpochMismatch
    case expired
    case malformed
    case wrongRecipient
}

/// A device's public identity: the two Curve25519 public keys (signing and key
/// agreement) plus its id. This is what travels to other devices and the cloud;
/// the private halves never leave the owning device.
public struct DevicePublicIdentity: Sendable, Equatable, Codable {
    public let deviceID: String
    public let signingPublicKey: Data
    public let agreementPublicKey: Data

    public init(deviceID: String, signingPublicKey: Data, agreementPublicKey: Data) {
        self.deviceID = deviceID
        self.signingPublicKey = signingPublicKey
        self.agreementPublicKey = agreementPublicKey
    }

    func signingKey() throws -> Curve25519.Signing.PublicKey {
        guard let key = try? Curve25519.Signing.PublicKey(rawRepresentation: signingPublicKey) else {
            throw SyncCryptoError.malformed
        }
        return key
    }

    func agreementKey() throws -> Curve25519.KeyAgreement.PublicKey {
        guard let key = try? Curve25519.KeyAgreement.PublicKey(rawRepresentation: agreementPublicKey) else {
            throw SyncCryptoError.malformed
        }
        return key
    }
}

/// A device's private key material. Held transiently on the owning device (in
/// production backed by the Keychain / Secure Enclave); never stored by a sync
/// store and never made Sendable so it cannot be shared across isolation domains.
public struct DeviceKeyPair {
    public let deviceID: String
    public let signing: Curve25519.Signing.PrivateKey
    public let agreement: Curve25519.KeyAgreement.PrivateKey

    public init(
        deviceID: String,
        signing: Curve25519.Signing.PrivateKey = Curve25519.Signing.PrivateKey(),
        agreement: Curve25519.KeyAgreement.PrivateKey = Curve25519.KeyAgreement.PrivateKey()
    ) {
        self.deviceID = deviceID
        self.signing = signing
        self.agreement = agreement
    }

    public var publicIdentity: DevicePublicIdentity {
        DevicePublicIdentity(
            deviceID: deviceID,
            signingPublicKey: signing.publicKey.rawRepresentation,
            agreementPublicKey: agreement.publicKey.rawRepresentation
        )
    }
}

/// The authenticated, immutable context of one record. Every field is bound into
/// the AEAD additional data and the signature, so a ciphertext cannot be replayed
/// under a different group, record id, type, version, sender, sequence, key epoch
/// or expiry (§7.3).
public struct SyncRecordHeader: Sendable, Equatable, Codable {
    public let groupID: String
    public let recordID: String
    public let recordType: String
    public let logicalVersion: UInt64
    public let senderDeviceID: String
    public let sequence: UInt64
    public let keyEpoch: UInt64
    public let expiresAtMs: Int64 // 0 means no expiry
    public let tombstone: Bool

    public init(
        groupID: String, recordID: String, recordType: String, logicalVersion: UInt64,
        senderDeviceID: String, sequence: UInt64, keyEpoch: UInt64,
        expiresAtMs: Int64 = 0, tombstone: Bool = false
    ) {
        self.groupID = groupID
        self.recordID = recordID
        self.recordType = recordType
        self.logicalVersion = logicalVersion
        self.senderDeviceID = senderDeviceID
        self.sequence = sequence
        self.keyEpoch = keyEpoch
        self.expiresAtMs = expiresAtMs
        self.tombstone = tombstone
    }

    /// Deterministic additional-authenticated-data for this header. Encoded with
    /// sorted keys so both ends compute the same bytes.
    func additionalData() throws -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        return try encoder.encode(self)
    }
}

/// One end-to-end encrypted record: an authenticated header, the ChaChaPoly
/// ciphertext and an Ed25519 signature over (header-aad || ciphertext). The
/// signature is what proves the record came from the named member — the AEAD only
/// proves knowledge of the shared group key, which every member has.
public struct EncryptedRecord: Sendable, Equatable, Codable {
    public let header: SyncRecordHeader
    public let ciphertext: Data
    public let signature: Data

    public init(header: SyncRecordHeader, ciphertext: Data, signature: Data) {
        self.header = header
        self.ciphertext = ciphertext
        self.signature = signature
    }

    /// Seals plaintext under the group key for the given header and signs it with
    /// the sender's signing key. The header's keyEpoch must match the group key's.
    public static func seal(
        plaintext: Data, header: SyncRecordHeader, groupKey: SyncGroupKey, sender: DeviceKeyPair
    ) throws -> EncryptedRecord {
        guard header.senderDeviceID == sender.deviceID else { throw SyncCryptoError.contextMismatch }
        guard header.groupID == groupKey.groupID, header.keyEpoch == groupKey.epoch else {
            throw SyncCryptoError.keyEpochMismatch
        }
        let aad = try header.additionalData()
        let box = try ChaChaPoly.seal(plaintext, using: groupKey.symmetricKey, authenticating: aad)
        let signature = try sender.signing.signature(for: aad + box.combined)
        return EncryptedRecord(header: header, ciphertext: box.combined, signature: signature)
    }

    /// Opens the record, failing closed when the sender is not an active member,
    /// the signature does not verify, the group/epoch does not match, or the
    /// record has expired. `nowMs` is the trusted local clock.
    public func open(
        groupKey: SyncGroupKey, ledger: DeviceMembershipLedger, nowMs: Int64
    ) throws -> Data {
        guard header.groupID == groupKey.groupID, header.keyEpoch == groupKey.epoch else {
            throw SyncCryptoError.keyEpochMismatch
        }
        guard let member = ledger.member(header.senderDeviceID) else { throw SyncCryptoError.notAMember }
        guard member.isActive(nowMs) else { throw SyncCryptoError.memberRevoked }
        if header.expiresAtMs != 0, nowMs >= header.expiresAtMs { throw SyncCryptoError.expired }

        let aad = try header.additionalData()
        let signingKey = try member.identity.signingKey()
        guard signingKey.isValidSignature(signature, for: aad + ciphertext) else {
            throw SyncCryptoError.signatureInvalid
        }
        guard let box = try? ChaChaPoly.SealedBox(combined: ciphertext) else {
            throw SyncCryptoError.malformed
        }
        do {
            return try ChaChaPoly.open(box, using: groupKey.symmetricKey, authenticating: aad)
        } catch {
            // A wrong group key or a header rebound to a different context both land
            // here as an authentication failure.
            throw SyncCryptoError.contextMismatch
        }
    }
}
