import Foundation
import NexusCore

public enum OfflineOpKind: Hashable, Sendable, Codable {
    case setFlagRead(Bool)
    case setFlagStarred(Bool)
    case deleteMessage
    case moveMessage(targetFolder: String)
}

public struct OfflineOp: Hashable, Sendable, Identifiable, Codable {
    public let id: String
    public let profileId: ProfileID
    public let accountId: AccountID
    public let resourceKey: String // "folder:uid"
    public var kind: OfflineOpKind
    public let createdAtMs: Int64
    public var retryCount: Int

    public init(
        id: String = UUID().uuidString.lowercased(),
        profileId: ProfileID,
        accountId: AccountID,
        resourceKey: String,
        kind: OfflineOpKind,
        createdAtMs: Int64 = Int64(Date().timeIntervalSince1970 * 1000),
        retryCount: Int = 0
    ) {
        self.id = id
        self.profileId = profileId
        self.accountId = accountId
        self.resourceKey = resourceKey
        self.kind = kind
        self.createdAtMs = createdAtMs
        self.retryCount = retryCount
    }
}

/// Thread-safe in-memory/persistent offline operation queue implementing intent merging per §5.3.
public actor OfflineOperationQueue {
    private var queue: [OfflineOp] = []
    private var isDraining = false

    public init() {}

    /// Enqueues an operation, atomically coalescing conflicting or redundant operations on the same resource.
    public func enqueue(_ op: OfflineOp) {
        // Coalescing logic (§5.3):
        // 1. If op is deleteMessage, purge any pending flag updates for this resource and append delete.
        if case .deleteMessage = op.kind {
            queue.removeAll { $0.resourceKey == op.resourceKey && $0.profileId == op.profileId }
            queue.append(op)
            return
        }

        // 2. If op is setFlagRead, update existing pending read flag to latest desired state instead of toggling.
        if case .setFlagRead(let newRead) = op.kind {
            if let idx = queue.firstIndex(where: {
                $0.resourceKey == op.resourceKey && $0.profileId == op.profileId && isReadFlagKind($0.kind)
            }) {
                queue[idx].kind = .setFlagRead(newRead)
                return
            }
        }

        // 3. If op is setFlagStarred, update existing pending starred flag to latest desired state.
        if case .setFlagStarred(let newStarred) = op.kind {
            if let idx = queue.firstIndex(where: {
                $0.resourceKey == op.resourceKey && $0.profileId == op.profileId && isStarredFlagKind($0.kind)
            }) {
                queue[idx].kind = .setFlagStarred(newStarred)
                return
            }
        }

        queue.append(op)
    }

    public var count: Int {
        queue.count
    }

    public func peekAll() -> [OfflineOp] {
        queue
    }

    /// Drains operations through a handler upon reconnection.
    ///
    /// The handler suspends on the network and the actor keeps accepting `enqueue` while it does, so the queue
    /// is not rebuilt from a snapshot at the end. Each operation is looked up again before it is sent (a delete
    /// or a profile clear may have removed it, an enqueue may have coalesced a newer intent into it), and it is
    /// removed afterwards only if it is still exactly what was sent. Anything enqueued during the pass stays
    /// for the next one. A drain started while another is running returns at once: two passes over the same
    /// snapshot would send the same move or delete twice.
    public func drain(handler: @Sendable (OfflineOp) async throws -> Void) async throws {
        guard !isDraining else { return }
        isDraining = true
        defer { isDraining = false }

        for id in queue.map(\.id) {
            guard let op = queue.first(where: { $0.id == id }) else { continue }
            do {
                try await handler(op)
                if let index = queue.firstIndex(where: { $0.id == id }), queue[index].kind == op.kind {
                    queue.remove(at: index)
                }
            } catch {
                if let index = queue.firstIndex(where: { $0.id == id }) {
                    queue[index].retryCount += 1
                }
            }
        }
    }

    public func clear(for profileId: ProfileID) {
        queue.removeAll { $0.profileId == profileId }
    }

    private func isReadFlagKind(_ kind: OfflineOpKind) -> Bool {
        if case .setFlagRead = kind { return true }
        return false
    }

    private func isStarredFlagKind(_ kind: OfflineOpKind) -> Bool {
        if case .setFlagStarred = kind { return true }
        return false
    }
}
