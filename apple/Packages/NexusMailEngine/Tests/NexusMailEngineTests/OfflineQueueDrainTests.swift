import Testing
import Foundation
import NexusCore
@testable import NexusMailEngine

/// The queue is drained while the user keeps acting: a handler suspends on the network, and the actor accepts
/// new intents in the meantime. A drain may remove only what it actually sent.
@Suite("Offline operation queue drain")
struct OfflineQueueDrainTests {
    private let profile = ProfileID(rawValue: "profile")
    private let account = AccountID(rawValue: "account")

    private func op(_ resource: String, _ kind: OfflineOpKind) -> OfflineOp {
        OfflineOp(profileId: profile, accountId: account, resourceKey: resource, kind: kind)
    }

    @Test func anOperationEnqueuedWhileDrainingSurvivesTheDrain() async throws {
        let queue = OfflineOperationQueue()
        await queue.enqueue(op("INBOX:1", .setFlagRead(true)))
        try await queue.drain { _ in
            // The user stars another message while the first operation is being sent.
            await queue.enqueue(op("INBOX:2", .setFlagStarred(true)))
        }
        let left = await queue.peekAll()
        #expect(left.map(\.resourceKey) == ["INBOX:2"])
        #expect(left.first?.kind == .setFlagStarred(true))
    }

    @Test func aNewerIntentCoalescedIntoAnInFlightOperationIsStillSent() async throws {
        let queue = OfflineOperationQueue()
        await queue.enqueue(op("INBOX:1", .setFlagRead(true)))
        final class Sent: @unchecked Sendable { var kinds: [OfflineOpKind] = [] }
        let sent = Sent()
        try await queue.drain { operation in
            sent.kinds.append(operation.kind)
            // Marked unread again while "read" is on the wire: the newer intent replaces the queued one.
            if sent.kinds.count == 1 { await queue.enqueue(op("INBOX:1", .setFlagRead(false))) }
        }
        #expect(sent.kinds == [.setFlagRead(true)])
        let left = await queue.peekAll()
        #expect(left.map(\.kind) == [.setFlagRead(false)], "the unsent newer intent was dropped")

        try await queue.drain { operation in sent.kinds.append(operation.kind) }
        #expect(sent.kinds == [.setFlagRead(true), .setFlagRead(false)])
        #expect(await queue.count == 0)
    }

    @Test func aFailedOperationStaysWithItsRetryCountAndTheRestAreRemoved() async throws {
        let queue = OfflineOperationQueue()
        await queue.enqueue(op("INBOX:1", .setFlagRead(true)))
        await queue.enqueue(op("INBOX:2", .deleteMessage))
        struct Refused: Error {}
        try await queue.drain { operation in
            if operation.resourceKey == "INBOX:2" { throw Refused() }
        }
        let left = await queue.peekAll()
        #expect(left.map(\.resourceKey) == ["INBOX:2"])
        #expect(left.first?.retryCount == 1)
    }

    @Test func anOperationRemovedWhileDrainingIsNotResurrected() async throws {
        let queue = OfflineOperationQueue()
        await queue.enqueue(op("INBOX:1", .setFlagRead(true)))
        await queue.enqueue(op("INBOX:2", .setFlagStarred(true)))
        struct Offline: Error {}
        let removedProfile = profile
        try await queue.drain { _ in
            // The profile is removed while the first send is suspended, and that send then fails.
            await queue.clear(for: removedProfile)
            throw Offline()
        }
        #expect(await queue.count == 0)
    }

    @Test func aSecondDrainStartedDuringADrainDoesNotSendTheSameOperationTwice() async throws {
        let queue = OfflineOperationQueue()
        await queue.enqueue(op("INBOX:1", .moveMessage(targetFolder: "Archive")))
        final class Count: @unchecked Sendable { var sends = 0 }
        let count = Count()
        try await queue.drain { _ in
            count.sends += 1
            try await queue.drain { _ in count.sends += 1 }
        }
        #expect(count.sends == 1)
        #expect(await queue.count == 0)
    }
}
