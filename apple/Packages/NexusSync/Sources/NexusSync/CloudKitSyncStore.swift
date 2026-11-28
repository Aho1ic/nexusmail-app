import Foundation

/// A minimal private-database zone the CloudKit sync backend talks to. CloudKit's
/// CKDatabase is adapted to this at the app layer, behind the iCloud entitlement
/// and a real account; tests supply an in-memory conformance. The item is opaque:
/// it carries only the sealed envelope payload, never plaintext.
public struct CloudCiphertextItem: Sendable, Equatable, Codable {
    public let recordName: String
    public let kind: String
    public let payload: Data
    public let logicalVersion: UInt64

    public init(recordName: String, kind: String, payload: Data, logicalVersion: UInt64) {
        self.recordName = recordName
        self.kind = kind
        self.payload = payload
        self.logicalVersion = logicalVersion
    }
}

public protocol PrivateCloudZone: Sendable {
    func save(_ items: [CloudCiphertextItem]) async throws
    func changes(since token: String?) async throws -> (items: [CloudCiphertextItem], token: String?)
}

/// Backend for the user's iCloud private database. iCloud has no hard delivery or
/// latency SLA (§7.3): when the zone is unreachable the device keeps working from
/// its own data and this backend never silently redirects to an official server.
/// It relies only on the signed logical version inside each envelope and ignores
/// any server-side ordering the zone reports, so a cloud timestamp cannot overwrite
/// a newer local record.
public struct CloudKitSyncBackend: CiphertextBackend {
    private let zone: PrivateCloudZone

    public init(zone: PrivateCloudZone) {
        self.zone = zone
    }

    public func upload(_ envelopes: [SyncEnvelope]) async throws {
        for envelope in envelopes where envelope.payload.count > SyncReconciler.maxPayloadBytes {
            throw SyncCryptoError.malformed
        }
        let items = envelopes.map {
            CloudCiphertextItem(
                recordName: $0.id, kind: $0.kind.rawValue,
                payload: $0.payload, logicalVersion: $0.logicalVersion
            )
        }
        try await zone.save(items)
    }

    public func download(since cursor: String?) async throws -> SyncDownload {
        let (items, token) = try await zone.changes(since: cursor)
        let envelopes = items.compactMap { item -> SyncEnvelope? in
            guard let kind = SyncEnvelope.Kind(rawValue: item.kind) else { return nil }
            return SyncEnvelope(
                id: item.recordName, kind: kind, payload: item.payload, logicalVersion: item.logicalVersion
            )
        }
        return SyncDownload(envelopes: envelopes, cursor: token)
    }
}
