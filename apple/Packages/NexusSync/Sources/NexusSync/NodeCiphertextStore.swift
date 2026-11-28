import Foundation

/// The opaque unit every sync backend stores and transfers. The payload is the
/// JSON encoding of an `EncryptedRecord` or a `WrappedGroupKey`; a backend treats
/// it as bytes and can never read plaintext from it (§7.3 "cloud/node only store
/// wrapped keys and ciphertext").
public struct SyncEnvelope: Sendable, Equatable, Codable {
    public enum Kind: String, Sendable, Codable { case record, wrappedKey }

    public let id: String
    public let kind: Kind
    public let payload: Data
    public let logicalVersion: UInt64

    public init(id: String, kind: Kind, payload: Data, logicalVersion: UInt64) {
        self.id = id
        self.kind = kind
        self.payload = payload
        self.logicalVersion = logicalVersion
    }
}

/// A page of envelopes plus an opaque continuation cursor.
public struct SyncDownload: Sendable, Equatable {
    public let envelopes: [SyncEnvelope]
    public let cursor: String?

    public init(envelopes: [SyncEnvelope], cursor: String?) {
        self.envelopes = envelopes
        self.cursor = cursor
    }
}

/// The transport boundary. Implementations move opaque envelopes to and from a
/// cloud private database or a self-hosted node; none of them can inspect
/// plaintext because the payload is already sealed.
public protocol CiphertextBackend: Sendable {
    func upload(_ envelopes: [SyncEnvelope]) async throws
    func download(since cursor: String?) async throws -> SyncDownload
}

/// A record decoded, verified and merged by the store. A tombstone carries no
/// plaintext.
public struct DecodedSyncRecord: Sendable, Equatable {
    public let header: SyncRecordHeader
    public let plaintext: Data?

    public var isTombstone: Bool { header.tombstone }

    public init(header: SyncRecordHeader, plaintext: Data?) {
        self.header = header
        self.plaintext = plaintext
    }
}

/// Serialisation and conflict resolution shared by every store. The merge trusts
/// only the signed logical version and tombstone flag — never a store-provided
/// timestamp (§7.3 "do not let the cloud's updated_at overwrite local").
public enum SyncReconciler {
    static let maxPayloadBytes = 256 * 1024

    public static func envelope(for record: EncryptedRecord) -> SyncEnvelope {
        let payload = (try? JSONEncoder().encode(record)) ?? Data()
        return SyncEnvelope(
            id: record.header.recordID, kind: .record, payload: payload,
            logicalVersion: record.header.logicalVersion
        )
    }

    public static func envelope(for wrapped: WrappedGroupKey) -> SyncEnvelope {
        let payload = (try? JSONEncoder().encode(wrapped)) ?? Data()
        return SyncEnvelope(
            id: "\(wrapped.groupID).\(wrapped.epoch).\(wrapped.recipientDeviceID)",
            kind: .wrappedKey, payload: payload, logicalVersion: wrapped.epoch
        )
    }

    static func decodeRecord(_ envelope: SyncEnvelope) -> EncryptedRecord? {
        guard envelope.kind == .record, envelope.payload.count <= maxPayloadBytes else { return nil }
        return try? JSONDecoder().decode(EncryptedRecord.self, from: envelope.payload)
    }

    static func decodeWrappedKey(_ envelope: SyncEnvelope) -> WrappedGroupKey? {
        guard envelope.kind == .wrappedKey, envelope.payload.count <= maxPayloadBytes else { return nil }
        return try? JSONDecoder().decode(WrappedGroupKey.self, from: envelope.payload)
    }

    /// Resolves a conflict between a stored decode and an incoming one. A higher
    /// logical version always wins; at equal version a tombstone wins so a delete
    /// is not resurrected by a concurrent edit.
    static func prefers(_ incoming: DecodedSyncRecord, over existing: DecodedSyncRecord) -> Bool {
        if incoming.header.logicalVersion != existing.header.logicalVersion {
            return incoming.header.logicalVersion > existing.header.logicalVersion
        }
        return incoming.header.tombstone && !existing.header.tombstone
    }
}

/// The result of pulling from a backend: verified, de-duplicated records plus the
/// wrapped keys addressed to this device, and the continuation cursor.
public struct SyncPullResult: Sendable, Equatable {
    public let records: [DecodedSyncRecord]
    public let wrappedKeys: [WrappedGroupKey]
    public let cursor: String?
}

/// The store logic every backend shares: push seals already, pull decodes and
/// verifies every record against the group key and membership ledger, dropping
/// anything that fails closed, then merges by the signed version/tombstone rule.
public actor EncryptedSyncStore {
    private let backend: CiphertextBackend

    public init(backend: CiphertextBackend) {
        self.backend = backend
    }

    public func push(records: [EncryptedRecord]) async throws {
        guard !records.isEmpty else { return }
        try await backend.upload(records.map(SyncReconciler.envelope(for:)))
    }

    public func pushWrappedKeys(_ keys: [WrappedGroupKey]) async throws {
        guard !keys.isEmpty else { return }
        try await backend.upload(keys.map(SyncReconciler.envelope(for:)))
    }

    public func pull(
        groupKey: SyncGroupKey, ledger: DeviceMembershipLedger, nowMs: Int64, since cursor: String? = nil
    ) async throws -> SyncPullResult {
        let download = try await backend.download(since: cursor)
        var merged: [String: DecodedSyncRecord] = [:]
        var wrapped: [WrappedGroupKey] = []
        for envelope in download.envelopes {
            switch envelope.kind {
            case .record:
                guard let record = SyncReconciler.decodeRecord(envelope),
                      record.header.groupID == groupKey.groupID,
                      let plaintext = try? record.open(groupKey: groupKey, ledger: ledger, nowMs: nowMs)
                else { continue }
                let decoded = DecodedSyncRecord(
                    header: record.header, plaintext: record.header.tombstone ? nil : plaintext
                )
                if let existing = merged[record.header.recordID],
                   !SyncReconciler.prefers(decoded, over: existing) {
                    continue
                }
                merged[record.header.recordID] = decoded
            case .wrappedKey:
                if let key = SyncReconciler.decodeWrappedKey(envelope) { wrapped.append(key) }
            }
        }
        let records = merged.values.sorted { $0.header.recordID < $1.header.recordID }
        return SyncPullResult(records: records, wrappedKeys: wrapped, cursor: download.cursor)
    }
}

/// Backend for a self-hosted node's `/api/device/v1/records` endpoint. It adapts
/// an injected transport (URLSession in production, a fake in tests) and enforces
/// the opaque-envelope invariant: it refuses to upload anything that is not a
/// recognised ciphertext envelope or that exceeds the payload bound.
public struct NodeCiphertextBackend: CiphertextBackend {
    public typealias Upload = @Sendable ([SyncEnvelope]) async throws -> Void
    public typealias Download = @Sendable (String?) async throws -> SyncDownload

    private let uploadFn: Upload
    private let downloadFn: Download

    public init(upload: @escaping Upload, download: @escaping Download) {
        self.uploadFn = upload
        self.downloadFn = download
    }

    public func upload(_ envelopes: [SyncEnvelope]) async throws {
        for envelope in envelopes where envelope.payload.count > SyncReconciler.maxPayloadBytes {
            throw SyncCryptoError.malformed
        }
        try await uploadFn(envelopes)
    }

    public func download(since cursor: String?) async throws -> SyncDownload {
        try await downloadFn(cursor)
    }
}
