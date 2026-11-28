import Testing
import Foundation
@testable import NexusCore

@Suite("Profile Isolation Tests")
struct ProfileTests {
    @Test func profileIDsAreUniqueAndStronglyTyped() {
        let p1 = ProfileID()
        let p2 = ProfileID()
        #expect(p1 != p2)
        #expect(!p1.rawValue.isEmpty)
        #expect(p1.description == p1.rawValue)

        let profile = Profile(name: "Work Mail", kind: .localA)
        #expect(profile.kind == .localA)
        #expect(profile.isActive == true)
    }
}

@Suite("Outbox State Machine Tests")
struct OutboxStateMachineTests {
    @Test func legalOutboxDispatchFlow() throws {
        var state = OutboxState.draftSaved
        #expect(!state.canAutoDispatch)

        state = try state.transition(to: .queued)
        #expect(state.canAutoDispatch)

        state = try state.transition(to: .sending)
        #expect(!state.canAutoDispatch)

        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        state = try state.transition(to: .sent(sentAtMs: nowMs))
        #expect(!state.canAutoDispatch)
    }

    @Test func queuedDoesNotEqualSentAndCannotJumpDirectly() {
        let queued = OutboxState.queued
        let sent = OutboxState.sent(sentAtMs: 1000)
        #expect(queued != sent)
        #expect(!queued.canTransition(to: sent))

        #expect(throws: StateTransitionError.self) {
            _ = try queued.transition(to: sent)
        }
    }

    @Test func smtpUnknownRequiresManualInterventionAndPreventsAutoDispatch() throws {
        var state = OutboxState.queued
        state = try state.transition(to: .sending)

        // Connection dropped during DATA phase
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        state = try state.transition(to: .resultUnknown(lastAttemptMs: nowMs))

        // Invariant: MUST NOT automatically dispatch to avoid duplicate emails
        #expect(!state.canAutoDispatch)
        #expect(!state.canTransition(to: .sending))

        // Only manual user re-queueing or confirmation can clear unknown state
        state = try state.transition(to: .queued)
        #expect(state == .queued)
    }

    @Test func retryWaitingLoop() throws {
        var state = OutboxState.queued
        state = try state.transition(to: .sending)

        state = try state.transition(to: .retryWaiting(attempt: 1, nextRetryAtMs: 2000))
        #expect(state.canAutoDispatch)

        state = try state.transition(to: .sending)
        state = try state.transition(to: .sent(sentAtMs: 3000))
        #expect(state == .sent(sentAtMs: 3000))
    }
}

@Suite("TempMailbox State Machine & DEC Rules Tests")
struct TempMailboxStateMachineTests {
    @Test func initialTempMailboxAcceptsMessages() {
        let baseTime: Int64 = 1_000_000
        let mailbox = TempMailboxModel(
            address: "temp@example.com",
            createdAtMs: baseTime
        )

        #expect(mailbox.status == .receiving)
        #expect(mailbox.acceptedMessageCount == 0)
        #expect(mailbox.maxMessages == 3)
        #expect(mailbox.acceptUntilMs == baseTime + 30 * 60 * 1000)
        #expect(mailbox.readUntilMs == baseTime + 40 * 60 * 1000)
        #expect(mailbox.canAcceptInbound(at: baseTime + 1000))
    }

    @Test func thirdMessageClosesReceptionImmediatelyConformingToDEC08() {
        let baseTime: Int64 = 1_000_000
        var mailbox = TempMailboxModel(
            address: "temp@example.com",
            createdAtMs: baseTime
        )

        // Msg 1
        mailbox.recordInboundAccepted(at: baseTime + 10_000)
        #expect(mailbox.status == .receiving)
        #expect(mailbox.canAcceptInbound(at: baseTime + 11_000))

        // Msg 2
        mailbox.recordInboundAccepted(at: baseTime + 20_000)
        #expect(mailbox.status == .receiving)
        #expect(mailbox.canAcceptInbound(at: baseTime + 21_000))

        // Msg 3: Triggers closing rule (DEC-08)
        let thirdMsgArrival = baseTime + 30_000
        mailbox.recordInboundAccepted(at: thirdMsgArrival)

        #expect(mailbox.status == .closedReadOnly)
        #expect(mailbox.acceptedMessageCount == 3)
        #expect(!mailbox.canAcceptInbound(at: baseTime + 31_000))

        // Read window adjusted to third arrival + 10 minutes (DEC-08)
        let expectedReadUntil = thirdMsgArrival + 10 * 60 * 1000
        #expect(mailbox.readUntilMs == expectedReadUntil)
        #expect(mailbox.canRead(at: thirdMsgArrival + 1000, isEnforcingLease: false))
    }

    @Test func offlineReadLeaseBoundedTo60SecondsConformingToDEC22() {
        let baseTime: Int64 = 1_000_000
        var mailbox = TempMailboxModel(
            address: "temp@example.com",
            createdAtMs: baseTime
        )

        // Initial lease capped at 60s
        #expect(mailbox.offlineReadLeaseUntilMs == baseTime + 60_000)

        // 30s after creation: can read with lease enforcement
        #expect(mailbox.canRead(at: baseTime + 30_000, isEnforcingLease: true))

        // 61s after creation: lease expired! Cannot read without revalidation
        #expect(!mailbox.canRead(at: baseTime + 61_000, isEnforcingLease: true))

        // Network revalidation succeeds: refresh lease
        mailbox.refreshOfflineReadLease(at: baseTime + 62_000)
        #expect(mailbox.offlineReadLeaseUntilMs == baseTime + 62_000 + 60_000)
        #expect(mailbox.canRead(at: baseTime + 63_000, isEnforcingLease: true))
    }

    @Test func offlineLeaseCappedByReadUntilWhenReadWindowIsShort() {
        let baseTime: Int64 = 1_000_000
        let shortReadUntil = baseTime + 20_000 // Only 20s left to read
        let mailbox = TempMailboxModel(
            address: "temp@example.com",
            createdAtMs: baseTime,
            readUntilMs: shortReadUntil
        )

        // Lease cannot exceed readUntilMs even if 60s requested
        #expect(mailbox.offlineReadLeaseUntilMs == shortReadUntil)
    }

    @Test func expiredMailboxCannotAcceptOrRead() {
        let baseTime: Int64 = 1_000_000
        var mailbox = TempMailboxModel(
            address: "temp@example.com",
            createdAtMs: baseTime
        )

        // Check after readUntilMs
        let farFuture = baseTime + 50 * 60 * 1000
        mailbox.checkExpiration(at: farFuture)

        #expect(mailbox.status == .expired)
        #expect(!mailbox.canAcceptInbound(at: farFuture))
        #expect(!mailbox.canRead(at: farFuture, isEnforcingLease: false))
    }
}

@Suite("Subscription State Tests")
struct SubscriptionStateTests {
    @Test func activeSubscriptionGrantsEntitlementOnlyBeforeExpiry() {
        let now: Int64 = 100_000
        let active = SubscriptionState.active(planVersion: "pro_v1", expiresAtMs: now + 50_000)
        #expect(active.hasPaidEntitlements(at: now))
        #expect(!active.hasPaidEntitlements(at: now + 60_000))
    }

    @Test func billingRetryAndRevokedNeverGrantEntitlements() {
        let now: Int64 = 100_000
        let retry = SubscriptionState.billingRetry(sinceMs: now - 1000)
        let revoked = SubscriptionState.revoked(revokedAtMs: now - 1000)
        let expired = SubscriptionState.expired
        let free = SubscriptionState.free

        #expect(!retry.hasPaidEntitlements(at: now))
        #expect(!revoked.hasPaidEntitlements(at: now))
        #expect(!expired.hasPaidEntitlements(at: now))
        #expect(!free.hasPaidEntitlements(at: now))
    }
}

@Suite("PlatformError Tests")
struct PlatformErrorTests {
    @Test func errorCodesMatchOpenAPIConventions() {
        let quotaErr = PlatformError(code: .dailyQuotaExhausted, message: "Quota exhausted", httpStatus: 429)
        #expect(quotaErr.code.rawValue == "daily_quota_exhausted")
        #expect(quotaErr.httpStatus == 429)
        #expect(quotaErr.isTransient == false) // Quota exhaustion resets at UTC midnight; not transient

        let rateLimitedErr = PlatformError(code: .rateLimited, message: "Too many requests", httpStatus: 429)
        #expect(rateLimitedErr.isTransient == true)

        let leaseErr = PlatformError(code: .offlineLeaseExpired, message: "Lease expired", httpStatus: 403)
        #expect(leaseErr.code.rawValue == "offline_lease_expired")
        #expect(leaseErr.isTransient == false)

        let notFoundErr = PlatformError(code: .resourceNotFound, message: "Not found", httpStatus: 404)
        #expect(notFoundErr.isTransient == false)
    }
}
