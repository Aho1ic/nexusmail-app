import CryptoKit
import Foundation
import Testing
@testable import NexusSync

private func header(
    group: String, record: String, type: String = "pref", version: UInt64, sender: String,
    seq: UInt64, epoch: UInt64, expires: Int64 = 0, tombstone: Bool = false
) -> SyncRecordHeader {
    SyncRecordHeader(
        groupID: group, recordID: record, recordType: type, logicalVersion: version,
        senderDeviceID: sender, sequence: seq, keyEpoch: epoch, expiresAtMs: expires, tombstone: tombstone
    )
}

private func group(with devices: [DeviceKeyPair], now: Int64) -> DeviceMembershipLedger {
    var ledger = DeviceMembershipLedger(groupID: "g1")
    for device in devices {
        ledger.add(DeviceMembership(identity: device.publicIdentity, addedAtMs: now, addedByDeviceID: device.deviceID))
    }
    return ledger
}

/// Captures everything "the cloud or node" would store, so a test can prove it is
/// opaque and drive the shared store logic.
private actor CapturingZone: PrivateCloudZone {
    private(set) var items: [String: CloudCiphertextItem] = [:]

    func save(_ incoming: [CloudCiphertextItem]) async throws {
        for item in incoming { items[item.recordName] = item }
    }

    func changes(since token: String?) async throws -> (items: [CloudCiphertextItem], token: String?) {
        (Array(items.values), "cursor")
    }

    func allPayloads() -> [Data] { items.values.map(\.payload) }
}

@Suite("Encrypted sync, membership and revocation")
struct RevocationTests {
    @Test func sealOpensForMembersAndRejectsOutsiders() throws {
        let now: Int64 = 1_000
        let a = DeviceKeyPair(deviceID: "A")
        let b = DeviceKeyPair(deviceID: "B")
        let key = SyncGroupKey.create(groupID: "g1")
        let ledger = group(with: [a, b], now: now)

        let record = try EncryptedRecord.seal(
            plaintext: Data("hello".utf8),
            header: header(group: "g1", record: "r1", version: 1, sender: "A", seq: 1, epoch: 0),
            groupKey: key, sender: a
        )
        #expect(try record.open(groupKey: key, ledger: ledger, nowMs: now) == Data("hello".utf8))

        // A different content key for the same group/epoch cannot open it.
        let otherKey = SyncGroupKey.create(groupID: "g1")
        #expect(throws: SyncCryptoError.contextMismatch) {
            _ = try record.open(groupKey: otherKey, ledger: ledger, nowMs: now)
        }

        // A sender absent from the ledger is rejected before any decryption.
        let onlyB = group(with: [b], now: now)
        #expect(throws: SyncCryptoError.notAMember) {
            _ = try record.open(groupKey: key, ledger: onlyB, nowMs: now)
        }

        // A revoked sender is rejected.
        var revoked = ledger
        revoked.revoke("A", atMs: now + 1)
        #expect(throws: SyncCryptoError.memberRevoked) {
            _ = try record.open(groupKey: key, ledger: revoked, nowMs: now + 2)
        }
    }

    @Test func tamperedHeaderFailsSignature() throws {
        let now: Int64 = 1_000
        let a = DeviceKeyPair(deviceID: "A")
        let key = SyncGroupKey.create(groupID: "g1")
        let ledger = group(with: [a], now: now)
        let record = try EncryptedRecord.seal(
            plaintext: Data("x".utf8),
            header: header(group: "g1", record: "r1", version: 1, sender: "A", seq: 1, epoch: 0),
            groupKey: key, sender: a
        )
        let tampered = EncryptedRecord(
            header: header(group: "g1", record: "DIFFERENT", version: 1, sender: "A", seq: 1, epoch: 0),
            ciphertext: record.ciphertext, signature: record.signature
        )
        #expect(throws: SyncCryptoError.signatureInvalid) {
            _ = try tampered.open(groupKey: key, ledger: ledger, nowMs: now)
        }
    }

    @Test func expiredRecordFailsClosed() throws {
        let a = DeviceKeyPair(deviceID: "A")
        let key = SyncGroupKey.create(groupID: "g1")
        let ledger = group(with: [a], now: 0)
        let record = try EncryptedRecord.seal(
            plaintext: Data("code".utf8),
            header: header(group: "g1", record: "r1", version: 1, sender: "A", seq: 1, epoch: 0, expires: 500),
            groupKey: key, sender: a
        )
        #expect(try record.open(groupKey: key, ledger: ledger, nowMs: 499) == Data("code".utf8))
        #expect(throws: SyncCryptoError.expired) {
            _ = try record.open(groupKey: key, ledger: ledger, nowMs: 500)
        }
    }

    @Test func wrappedKeyJoinThenRevokeRotatesEpoch() throws {
        let now: Int64 = 1_000
        let a = DeviceKeyPair(deviceID: "A")
        let b = DeviceKeyPair(deviceID: "B")
        var ledger = DeviceMembershipLedger(groupID: "g1")
        ledger.add(DeviceMembership(identity: a.publicIdentity, addedAtMs: now, addedByDeviceID: "A"))
        var key = SyncGroupKey.create(groupID: "g1")

        // A sponsors B after an explicit trusted confirmation.
        let join = try RecoveryCoordinator.authorizeJoin(
            newDevice: b.publicIdentity, groupKey: key, sponsor: a, confirmed: true, nowMs: now
        )
        ledger.add(join.membership)
        let unwrapped = try join.wrappedKey.unwrap(recipient: b, ledger: ledger, nowMs: now)
        #expect(unwrapped.rawKey() == key.rawKey())
        #expect(unwrapped.epoch == 0)

        // Revoking B rotates the group key; the old epoch key no longer opens new
        // content, and B is not an active member to be re-wrapped for.
        key = RecoveryCoordinator.revokeAndRotate("B", ledger: &ledger, groupKey: key, nowMs: now + 1)
        #expect(key.epoch == 1)
        #expect(ledger.activeMembers(now + 2).map(\.identity.deviceID) == ["A"])

        let newRecord = try EncryptedRecord.seal(
            plaintext: Data("after-revoke".utf8),
            header: header(group: "g1", record: "r2", version: 1, sender: "A", seq: 2, epoch: 1),
            groupKey: key, sender: a
        )
        // B's retained old-epoch key cannot open epoch-1 content.
        #expect(throws: SyncCryptoError.keyEpochMismatch) {
            _ = try newRecord.open(groupKey: unwrapped, ledger: ledger, nowMs: now + 2)
        }
        // The honest distribution path re-wraps the rotated key only for active
        // members, so the revoked device is never a recipient.
        let rewraps = try RecoveryCoordinator.rewrapForActiveMembers(
            groupKey: key, ledger: ledger, sponsor: a, nowMs: now + 2
        )
        #expect(!rewraps.contains { $0.recipientDeviceID == "B" })
    }

    @Test func cloudStoreSeesOnlyCiphertextAndMergesByVersion() async throws {
        let now: Int64 = 1_000
        let a = DeviceKeyPair(deviceID: "A")
        let key = SyncGroupKey.create(groupID: "g1")
        let ledger = group(with: [a], now: now)
        let zone = CapturingZone()
        let store = EncryptedSyncStore(backend: CloudKitSyncBackend(zone: zone))

        let secret = "SECRET-OTP-482910"
        let v1 = try EncryptedRecord.seal(
            plaintext: Data(secret.utf8),
            header: header(group: "g1", record: "r1", version: 1, sender: "A", seq: 1, epoch: 0),
            groupKey: key, sender: a
        )
        try await store.push(records: [v1])

        for payload in await zone.allPayloads() {
            #expect(payload.range(of: Data(secret.utf8)) == nil)
        }

        var pulled = try await store.pull(groupKey: key, ledger: ledger, nowMs: now)
        #expect(pulled.records.count == 1)
        #expect(pulled.records[0].plaintext == Data(secret.utf8))

        // A higher version replaces the earlier one; a tombstone at that version
        // then wins over a live edit.
        let v2 = try EncryptedRecord.seal(
            plaintext: Data("edited".utf8),
            header: header(group: "g1", record: "r1", version: 2, sender: "A", seq: 2, epoch: 0),
            groupKey: key, sender: a
        )
        try await store.push(records: [v2])
        pulled = try await store.pull(groupKey: key, ledger: ledger, nowMs: now)
        #expect(pulled.records.count == 1)
        #expect(pulled.records[0].plaintext == Data("edited".utf8))

        let tomb = try EncryptedRecord.seal(
            plaintext: Data(),
            header: header(group: "g1", record: "r1", version: 2, sender: "A", seq: 3, epoch: 0, tombstone: true),
            groupKey: key, sender: a
        )
        try await store.push(records: [tomb])
        pulled = try await store.pull(groupKey: key, ledger: ledger, nowMs: now)
        #expect(pulled.records.count == 1)
        #expect(pulled.records[0].isTombstone)
        #expect(pulled.records[0].plaintext == nil)
    }

    @Test func nodeBackendRefusesOversizedPayloadAndRoundTrips() async throws {
        let now: Int64 = 1_000
        let a = DeviceKeyPair(deviceID: "A")
        let key = SyncGroupKey.create(groupID: "g1")
        let ledger = group(with: [a], now: now)
        let box = CapturingZone() // reuse as a simple keyed captor via an adapter
        let backend = NodeCiphertextBackend(
            upload: { envelopes in
                try await box.save(envelopes.map {
                    CloudCiphertextItem(recordName: $0.id, kind: $0.kind.rawValue, payload: $0.payload, logicalVersion: $0.logicalVersion)
                })
            },
            download: { _ in
                let (stored, token) = try await box.changes(since: nil)
                let envelopes = stored.compactMap { item -> SyncEnvelope? in
                    guard let kind = SyncEnvelope.Kind(rawValue: item.kind) else { return nil }
                    return SyncEnvelope(id: item.recordName, kind: kind, payload: item.payload, logicalVersion: item.logicalVersion)
                }
                return SyncDownload(envelopes: envelopes, cursor: token)
            }
        )
        let store = EncryptedSyncStore(backend: backend)
        let rec = try EncryptedRecord.seal(
            plaintext: Data("node-ok".utf8),
            header: header(group: "g1", record: "r1", version: 1, sender: "A", seq: 1, epoch: 0),
            groupKey: key, sender: a
        )
        try await store.push(records: [rec])
        let pulled = try await store.pull(groupKey: key, ledger: ledger, nowMs: now)
        #expect(pulled.records.first?.plaintext == Data("node-ok".utf8))

        await #expect(throws: SyncCryptoError.malformed) {
            try await backend.upload([
                SyncEnvelope(id: "big", kind: .record, payload: Data(count: SyncReconciler.maxPayloadBytes + 1), logicalVersion: 1)
            ])
        }
    }

    @Test func recoveryMaterialWrapsAndRejectsWrongSecret() throws {
        let key = SyncGroupKey.create(groupID: "g1")
        let material = RecoveryMaterial.generate()
        let wrapped = try RecoveryWrappedKey.wrap(groupKey: key, material: material)
        #expect(try wrapped.unwrap(material: material).rawKey() == key.rawKey())

        let roundTrip = try #require(RecoveryMaterial(phrase: material.phrase))
        #expect(roundTrip == material)

        let wrongMaterial = RecoveryMaterial.generate()
        #expect(throws: SyncCryptoError.contextMismatch) {
            _ = try wrapped.unwrap(material: wrongMaterial)
        }
    }

    @Test func shortAuthStringIsOrderIndependentAndJoinNeedsConfirmation() throws {
        let a = DeviceKeyPair(deviceID: "A").publicIdentity
        let b = DeviceKeyPair(deviceID: "B").publicIdentity
        let sasAB = RecoveryCoordinator.shortAuthString(a, b, groupID: "g1")
        let sasBA = RecoveryCoordinator.shortAuthString(b, a, groupID: "g1")
        #expect(sasAB == sasBA)
        #expect(sasAB.count == 6)

        let sponsor = DeviceKeyPair(deviceID: "A")
        let key = SyncGroupKey.create(groupID: "g1")
        #expect(throws: JoinError.notConfirmed) {
            _ = try RecoveryCoordinator.authorizeJoin(
                newDevice: b, groupKey: key, sponsor: sponsor, confirmed: false, nowMs: 1
            )
        }
    }
}
