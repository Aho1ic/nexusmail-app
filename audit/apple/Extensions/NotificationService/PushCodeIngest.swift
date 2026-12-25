import Foundation
import NexusFeatures
import NexusMailEngine

/// Stores a code that arrives by push while the app is not running, so the notification carries "复制验证码" and the
/// keyboard offers the code above a code field, without opening the app. The store is encrypted and readable only
/// while the phone is unlocked; on a locked phone this stores nothing and the notification keeps its neutral text.
@MainActor
enum PushCodeIngest {
    /// The notification's copy reference, in the shape the app's action handler reads; nil when nothing was stored.
    static func store(_ arrival: PersonalPushContent.Arrival) async -> [String: String]? {
        let age = max(0, Int64(Date().timeIntervalSince1970 * 1000) - arrival.header.dateMs) / 1000
        PersonalMailDiagnostics.note("push.arrival.\(arrival.entry.provider)", "size=\(arrival.header.sizeBytes) body=\(arrival.detail != nil) code=\(arrival.detail?.otpCode != nil) profile=\(arrival.entry.profileID != nil) age=\(age)s")
        guard let detail = arrival.detail, detail.otpCode != nil,
              let profileID = arrival.entry.profileID else { return nil }
        // Whom the person has written to is not known here; the warning errs towards AutoFill offering less.
        let warning = detail.codeWarning()
        guard let message = try? MessageOTPReference(detail: detail, impersonationSuspected: warning != nil) else {
            PersonalMailDiagnostics.note("push.ingest", "no message reference"); return nil
        }
        // The same lifetime rule as the app's catch-up: a late push does not give an old code a fresh five minutes.
        guard let remaining = PersonalMailNotificationPolicy.catchUp(
            [arrival.header], nowMs: Int64(Date().timeIntervalSince1970 * 1000)
        ).first?.remainingMs else {
            PersonalMailDiagnostics.note("push.ingest", "too old"); return nil
        }
        let accountID = arrival.entry.accountID
        let ingest = PersonalOTPIngest()
        // Identical to the app's locator, so whichever process stores second finds the first one's record.
        let locator = PersonalOTPIngest.messageLocator(
            profileID: profileID, accountID: accountID, folder: "INBOX", uidValidity: arrival.uidValidity, uid: arrival.header.uid
        )
        let ingested = await ingest.ingestCode(
            message, body: GoMailEngine.otpScanText(detail), isHistorical: false, providerTTLMs: remaining,
            profileID: profileID, messageLocator: locator
        )
        // Waited for here, up to its three seconds: once the notification is out the system may end this process, and the
        // keyboard would never offer the code.
        if ingested.recordID != nil, !ingested.recordTrusted, warning == nil, detail.signatureCheck != 0 {
            _ = await ingest.vouch(forSignerOf: detail, messageLocator: locator, profileID: profileID)
        }
        PersonalMailDiagnostics.note("push.ingest", "\(Self.describe(ingested.outcome)) record=\(ingested.recordID != nil)")
        guard let recordID = ingested.recordID else { return nil }
        // The code widget offers it too, for as long as the code lives (a locked phone cannot read the file),
        // unless it carries a warning the widget has no room for.
        if let code = detail.otpCode, warning == nil {
            PersonalWidgetCode.record(
                code: code, from: detail.from,
                reference: PersonalNotificationReference(profileID: profileID, accountID: accountID, recordID: recordID),
                lifetime: TimeInterval(remaining) / 1000
            )
        }
        return ["profile": profileID, "account": accountID, "record": recordID]
    }

    private static func describe(_ outcome: PersonalOTPIngest.Outcome) -> String {
        switch outcome {
        case .stored(let records, let published): return "stored records=\(records) published=\(published)"
        case .skipped(let reason): return "skipped \(reason)"
        case .unmappedSender: return "unmapped sender"
        }
    }
}
