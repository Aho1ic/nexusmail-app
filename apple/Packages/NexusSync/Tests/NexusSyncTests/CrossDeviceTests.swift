import CryptoKit
import Foundation
import Testing
@testable import NexusSync

// The cross-device matrix rows that are *policy* rather than hardware (§6.7, T53).
//
// The matrix has eight rows and only some of them are about devices. "iPhone locked, Mac awake" and "iCloud
// unreachable" cannot be established without two machines, but the properties those rows depend on can be, and those
// properties are the ones a regression would break:
//
//   - a Mac's data does not depend on the phone's state, which shows up here as: a device that has never seen another
//     device's writes still reads them from the shared store, with no reference to the other's liveness;
//   - iCloud being absent must not lose data, which means the node backend and the cloud backend must be
//     interchangeable rather than one being required;
//   - a pulled set must not be able to roll a record back or resurrect a tombstone, which is the replay protection the
//     envelope binds into the AAD and the header.
//
// This file's helpers are its own rather than shared with RevocationTests, because those are `private` there and
// widening them would make two suites depend on each other's fixtures.

private func xdHeader(
    group: String, record: String, type: String = "pref", version: UInt64, sender: String,
    seq: UInt64, epoch: UInt64, expires: Int64 = 0, tombstone: Bool = false
) -> SyncRecordHeader {
    SyncRecordHeader(
        groupID: group, recordID: record, recordType: type, logicalVersion: version,
        senderDeviceID: sender, sequence: seq, keyEpoch: epoch, expiresAtMs: expires, tombstone: tombstone
    )
}

private func xdLedger(_ devices: [DeviceKeyPair], now: Int64, group: String = "g1") -> DeviceMembershipLedger {
    var ledger = DeviceMembershipLedger(groupID: group)
    for device in devices {
        ledger.add(DeviceMembership(identity: device.publicIdentity, addedAtMs: now, addedByDeviceID: device.deviceID))
    }
    return ledger
}

/// A store that keeps everything, so a test can decide what the peer sees and in what order.
///
/// It holds a **list**, not a dictionary keyed by record name. A dictionary would silently collapse two versions of the
/// same record — which the backend is exactly what the replay tests need to be able to return, so a keyed map would
/// have made those tests pass without exercising anything.
private actor XDZone: PrivateCloudZone {
    private var items: [CloudCiphertextItem] = []

    func save(_ incoming: [CloudCiphertextItem]) async throws {
        items.append(contentsOf: incoming)
    }

    func changes(since token: String?) async throws -> (items: [CloudCiphertextItem], token: String?) {
        // Deliberately unsorted: a real backend makes no ordering promise, and the merge must not rely on one.
        (items, "cursor")
    }

    /// Replaces what is stored, so a test can present an older version of a record alongside a newer one, or in either
    /// order.
    func overwrite(_ incoming: [CloudCiphertextItem]) {
        items = incoming
    }
}

/// The node backend, built over the same zone, so a test can prove the two backends behave alike.
private func xdNodeBackend(over zone: XDZone) -> NodeCiphertextBackend {
    NodeCiphertextBackend(
        upload: { envelopes in
            try await zone.save(envelopes.map {
                CloudCiphertextItem(
                    recordName: $0.id, kind: $0.kind.rawValue,
                    payload: $0.payload, logicalVersion: $0.logicalVersion
                )
            })
        },
        download: { _ in
            let (stored, token) = try await zone.changes(since: nil)
            let envelopes = stored.compactMap { item -> SyncEnvelope? in
                guard let kind = SyncEnvelope.Kind(rawValue: item.kind) else { return nil }
                return SyncEnvelope(
                    id: item.recordName, kind: kind, payload: item.payload, logicalVersion: item.logicalVersion
                )
            }
            return SyncDownload(envelopes: envelopes, cursor: token)
        }
    )
}

@Suite("Cross-device OTP: independent receiving and sync durability")
struct CrossDeviceTests {
    /// The Mac's copy does not depend on the phone. A device that has never seen the other write still reads the value
    /// from the shared store, and nothing in the path consults the other device's liveness or reachability — which is
    /// what makes "the Mac receives while the iPhone is off" a structural property rather than a coincidence of timing.
    @Test func aPeersWriteIsReadableWithoutAnyReferenceToTheOtherDevice() async throws {
        let now: Int64 = 1_000
        let phone = DeviceKeyPair(deviceID: "iPhone")
        let mac = DeviceKeyPair(deviceID: "Mac")
        let key = SyncGroupKey.create(groupID: "g1")
        let ledger = xdLedger([phone, mac], now: now)
        let zone = XDZone()

        // The phone stores a code while the Mac is not running at all.
        let phoneStore = EncryptedSyncStore(backend: CloudKitSyncBackend(zone: zone))
        let record = try EncryptedRecord.seal(
            plaintext: Data("code-482913".utf8),
            header: xdHeader(group: "g1", record: "otp-1", type: "otp", version: 1, sender: "iPhone", seq: 1, epoch: 0),
            groupKey: key, sender: phone
        )
        try await phoneStore.push(records: [record])

        // A second store, as the Mac would open it, reads it. No device-liveness input is passed because there is none
        // to pass: the ledger answers membership and the group key answers decryption.
        let macStore = EncryptedSyncStore(backend: CloudKitSyncBackend(zone: zone))
        let pulled = try await macStore.pull(groupKey: key, ledger: ledger, nowMs: now)
        #expect(pulled.records.count == 1)
        #expect(pulled.records[0].plaintext == Data("code-482913".utf8))
    }

    /// iCloud being unreachable must not be a data-loss path. The node backend over the same store logic must carry the
    /// same record, which is what makes "no hard delivery or latency SLA" (§7.3) survivable rather than fatal.
    @Test func theNodeBackendCarriesWhatTheCloudBackendWould() async throws {
        let now: Int64 = 2_000
        let mac = DeviceKeyPair(deviceID: "Mac")
        let key = SyncGroupKey.create(groupID: "g1")
        let ledger = xdLedger([mac], now: now)
        let zone = XDZone()

        let cloud = EncryptedSyncStore(backend: CloudKitSyncBackend(zone: zone))
        let viaCloud = try EncryptedRecord.seal(
            plaintext: Data("via-cloud".utf8),
            header: xdHeader(group: "g1", record: "r-cloud", version: 1, sender: "Mac", seq: 1, epoch: 0),
            groupKey: key, sender: mac
        )
        try await cloud.push(records: [viaCloud])

        let node = EncryptedSyncStore(backend: xdNodeBackend(over: zone))
        let viaNode = try EncryptedRecord.seal(
            plaintext: Data("via-node".utf8),
            header: xdHeader(group: "g1", record: "r-node", version: 1, sender: "Mac", seq: 1, epoch: 0),
            groupKey: key, sender: mac
        )
        try await node.push(records: [viaNode])

        // Either backend reads both records: neither is a privileged path, and neither is required for the other's data.
        let pulled = try await cloud.pull(groupKey: key, ledger: ledger, nowMs: now)
        #expect(pulled.records.count == 2)
        #expect(pulled.records.contains { $0.plaintext == Data("via-cloud".utf8) })
        #expect(pulled.records.contains { $0.plaintext == Data("via-node".utf8) })
    }

    /// A backend that returns an older version of a record must not roll the newer one back. This is the replay case
    /// from the *pull* side: the envelope is authentic, so signature checking does not catch it — only the logical
    /// version does, and a store trusting "what the backend returned last" would accept it.
    @Test func anOlderVersionFromTheBackendCannotRollBackANewerOne() async throws {
        let now: Int64 = 3_000
        let mac = DeviceKeyPair(deviceID: "Mac")
        let key = SyncGroupKey.create(groupID: "g1")
        let ledger = xdLedger([mac], now: now)
        let zone = XDZone()

        let store = EncryptedSyncStore(backend: CloudKitSyncBackend(zone: zone))
        let v1 = try EncryptedRecord.seal(
            plaintext: Data("first".utf8),
            header: xdHeader(group: "g1", record: "r1", version: 1, sender: "Mac", seq: 1, epoch: 0),
            groupKey: key, sender: mac
        )
        try await store.push(records: [v1])
        let v2 = try EncryptedRecord.seal(
            plaintext: Data("second".utf8),
            header: xdHeader(group: "g1", record: "r1", version: 2, sender: "Mac", seq: 2, epoch: 0),
            groupKey: key, sender: mac
        )
        try await store.push(records: [v2])

        // The backend now serves the older version alongside the newer one, as a lagging replica or a hostile mirror
        // would. The merge must keep version 2.
        let v1Item = CloudCiphertextItem(
            recordName: "r1", kind: SyncEnvelope.Kind.record.rawValue,
            payload: (try JSONEncoder().encode(v1)), logicalVersion: 1
        )
        let v2Item = CloudCiphertextItem(
            recordName: "r1", kind: SyncEnvelope.Kind.record.rawValue,
            payload: (try JSONEncoder().encode(v2)), logicalVersion: 2
        )
        await zone.overwrite([v1Item, v2Item])

        let pulled = try await store.pull(groupKey: key, ledger: ledger, nowMs: now)
        #expect(pulled.records.count == 1, "one record, merged")
        #expect(
            pulled.records[0].plaintext == Data("second".utf8),
            "a lower version was allowed to win, so the backend could roll a reader back"
        )

        // And with the pair presented in the other order, which a real backend may do: the answer must not change. A
        // merge that depended on arrival order would be a backend-controllable outcome.
        await zone.overwrite([v2Item, v1Item])
        let reversed = try await store.pull(groupKey: key, ledger: ledger, nowMs: now)
        #expect(reversed.records[0].plaintext == Data("second".utf8))
    }

    /// A tombstone must survive a later pull that also carries the pre-deletion version. Without the tombstone rule the
    /// deleted record reappears, and on this product that means a deleted code becomes available again.
    @Test func aTombstoneIsNotResurrectedByARecordAtTheSameVersion() async throws {
        let now: Int64 = 4_000
        let mac = DeviceKeyPair(deviceID: "Mac")
        let key = SyncGroupKey.create(groupID: "g1")
        let ledger = xdLedger([mac], now: now)
        let zone = XDZone()

        let store = EncryptedSyncStore(backend: CloudKitSyncBackend(zone: zone))
        let live = try EncryptedRecord.seal(
            plaintext: Data("secret".utf8),
            header: xdHeader(group: "g1", record: "r1", version: 3, sender: "Mac", seq: 1, epoch: 0),
            groupKey: key, sender: mac
        )
        let tombstone = try EncryptedRecord.seal(
            plaintext: Data(),
            header: xdHeader(group: "g1", record: "r1", version: 3, sender: "Mac", seq: 2, epoch: 0, tombstone: true),
            groupKey: key, sender: mac
        )
        await zone.overwrite([
            CloudCiphertextItem(
                recordName: "r1", kind: SyncEnvelope.Kind.record.rawValue,
                payload: (try JSONEncoder().encode(live)), logicalVersion: 3
            ),
            CloudCiphertextItem(
                recordName: "r1", kind: SyncEnvelope.Kind.record.rawValue,
                payload: (try JSONEncoder().encode(tombstone)), logicalVersion: 3
            ),
        ])

        // Both arrival orders are asserted. The first order alone does not test the rule: a merge that merely accepted
        // "anything at or above the current version" would keep the tombstone when it arrives second and lose it when
        // it arrives first. A negative control that removed the tie-break rule passed the single-order version of this
        // test, which is why the reverse order is here.
        for (order, pair) in [
            ("live then tombstone", [live, tombstone]),
            ("tombstone then live", [tombstone, live]),
        ] {
            // `encode` throws, and a closure passed to `map` cannot propagate from inside the call, so the encoding
            // happens first and the mapping afterwards.
            let items = try pair.map {
                CloudCiphertextItem(
                    recordName: "r1", kind: SyncEnvelope.Kind.record.rawValue,
                    payload: (try JSONEncoder().encode($0)), logicalVersion: 3
                )
            }
            await zone.overwrite(items)
            let pulled = try await store.pull(groupKey: key, ledger: ledger, nowMs: now)
            #expect(pulled.records.count == 1, "one record, merged (order: \(order))")
            #expect(pulled.records[0].isTombstone, "a tombstone lost to a live record at the same version (order: \(order))")
            #expect(pulled.records[0].plaintext == nil, "a deleted code came back (order: \(order))")
        }
    }

    /// A revoked device's envelope must be dropped by the pull path, not only refused at seal time. A peer that was
    /// revoked after writing could otherwise still deliver, which is the case revocation exists for.
    @Test func aRevokedDeviceIsDroppedByThePullPath() async throws {
        let now: Int64 = 5_000
        let mac = DeviceKeyPair(deviceID: "Mac")
        let phone = DeviceKeyPair(deviceID: "iPhone")
        let key = SyncGroupKey.create(groupID: "g1")
        let zone = XDZone()

        // Both devices are members when the phone writes.
        var ledger = xdLedger([mac, phone], now: now)
        let store = EncryptedSyncStore(backend: CloudKitSyncBackend(zone: zone))
        let fromPhone = try EncryptedRecord.seal(
            plaintext: Data("from-phone".utf8),
            header: xdHeader(group: "g1", record: "r1", type: "otp", version: 1, sender: "iPhone", seq: 1, epoch: 0),
            groupKey: key, sender: phone
        )
        try await store.push(records: [fromPhone])

        // The phone is then revoked, and the Mac pulls. The mutation happens outside the expectation: `#expect`
        // expands its argument in a closure, where the captured value is immutable.
        let wasRevoked = ledger.revoke("iPhone", atMs: now + 1)
        #expect(wasRevoked)
        let pulled = try await store.pull(groupKey: key, ledger: ledger, nowMs: now + 2)
        #expect(pulled.records.isEmpty, "a revoked device's record survived the pull")
    }
}