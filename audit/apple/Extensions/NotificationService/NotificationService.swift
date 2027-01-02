import Foundation
import UserNotifications
import NexusFeatures

/// Turns a wake push ("有新邮件", no mail data) into the new message's sender and subject, read straight from the
/// provider with the credential already on this phone, and stores a verification code it carries so the notification
/// can copy it and the keyboard can offer it. Runs even when the app was swiped away. A wake without new mail makes no
/// sound and announces nothing (`PersonalPushContent.nothingNew`); one for mail that rings nobody (`PushBell`) makes none
/// either and says what came (`PersonalPushContent.quiet`). Anything that fails or runs out of time leaves the
/// neutral text. Whatever goes out carries the unread number for the app's icon (`PushedMailCounter`).
final class NotificationService: UNNotificationServiceExtension {
    private let delivery = Delivery()

    override func didReceive(
        _ request: UNNotificationRequest, withContentHandler contentHandler: @escaping (UNNotificationContent) -> Void
    ) {
        let content = (request.content.mutableCopy() as? UNMutableNotificationContent) ?? UNMutableNotificationContent()
        if content.title.isEmpty { content.title = PersonalPushContent.fallbackTitle }
        if content.body.isEmpty { content.body = PersonalPushContent.fallbackBody }
        let accountID = PersonalPushContent.accountID(in: request.content.userInfo)
        if let mailbox = PersonalPushContent.mailboxLabel(accountID: accountID) { content.subtitle = mailbox }
        delivery.start(content: content, handler: contentHandler)
        let delivery = delivery
        let identifier = request.identifier
        delivery.work = Task { @MainActor in
            // An unreadable preference counts as on, the default.
            let preferences = (try? PersonalKeychainPushPreferences().load()) ?? PersonalPushPreferences()
            // Before anything can run out of time: with "新邮件通知" off every way out is neutral and silent.
            if !preferences.mailNotifications { delivery.prepare(nil, quiet: true) }
            let rules = (try? PersonalKeychainMailRules().load()) ?? PersonalMailRules()
            let bells = PushBell(rules: rules, preferences: preferences, people: { try? PersonalKeychainMailPeople().load() })
            let isQuietUnread = bells.isQuietUnread(accountID: accountID)
            if isQuietUnread { delivery.prepare(nil, quiet: true) }
            let isElsewhere = PersonalPushContent.isElsewhere(accountID: accountID)
            // A mailbox this phone does not have is not one that could not be read.
            let counter = PushedMailCounter(accountID: isElsewhere ? nil : accountID, rules: rules)
            if preferences.iconNumber { delivery.count { counter.number() } }
            if isElsewhere {
                PersonalMailDiagnostics.note("push.elsewhere")
                let line = PersonalPushContent.elsewhere
                delivery.finish(with: line.text, userInfo: line.userInfo, quiet: true); return
            }
            let settings = await UNUserNotificationCenter.current().notificationSettings()
            let unlockedOnly = settings.showPreviewsSetting == .whenAuthenticated
            let started = ContinuousClock.now
            let announcements = PersonalPushAnnouncements()
            let marks = announcements.marks()
            // The first display does not wait for the body (D03). When the whole arrival (header and body, for the code) is
            // not in within the budget, the header goes out without the code, and the app or the next sync fills in the
            // rest. Nothing at all within the budget leaves the neutral text, which already names the mailbox.
            let finding = await PushFirstDisplay.finding { tell in
                await PersonalPushContent.newestArrival(
                    accountID: accountID, announced: marks, rings: { bells.rings($0, $1) }, onWindow: { counter.saw($0) }, onFound: tell
                )
            }
            let elapsed = ContinuousClock.now - started
            PersonalMailDiagnostics.note(
                "push.first-display",
                "ms=\(Int(elapsed / .milliseconds(1))) body=\(finding?.arrival?.detail != nil) header=\(finding?.arrival != nil)"
            )
            guard let finding, !Task.isCancelled else {
                PersonalMailDiagnostics.note("push.unresolved", "cancelled=\(Task.isCancelled)")
                delivery.finish(with: nil, quiet: isQuietUnread); return
            }
            guard let found = finding.arrival else {
                PersonalMailDiagnostics.note("push.wake", "new=false known=empty-inbox")
                let line = PersonalPushContent.nothingNew(nil, displayed: nil)
                delivery.finish(with: line.text, userInfo: line.userInfo, quiet: true); return
            }
            PersonalMailDiagnostics.note(
                "push.wake.\(found.entry.provider)", found.diagnostics(mark: marks[found.entry.accountID]), accountID: found.entry.accountID
            )
            // The app may be receiving beside this wake, or another push be at work, and have told of the mail since the marks were
            // read above.
            let arrival = found.renewed(by: announcements.marks()[found.entry.accountID], rings: { bells.rings($0, $1) })
            if arrival.isRepeated || arrival.header.uid != found.header.uid {
                PersonalMailDiagnostics.note("push.overlap", "repeated=\(arrival.isRepeated)", accountID: arrival.entry.accountID)
            }
            // The other one may have told of its mail by the header alone: AutoFill gets the code this one has read. Nothing waits for it.
            if arrival.header.uid != found.header.uid { Task { _ = await PushCodeIngest.store(found) } }
            // The app's catch-up skips what was announced here, so the same mail is not announced twice, silenced or not; and
            // what a wake passed by is no news to a later one.
            announcements.record(accountID: arrival.entry.accountID, arrival.mark)
            let ruled = bells.byRules(arrival)
            guard arrival.isNew else {
                let displayed = preferences.mailNotifications ? await Self.displayed(identifier) : nil
                let line = PersonalPushContent.nothingNew(arrival, displayed: displayed)
                delivery.prepare(line.text, userInfo: line.userInfo, quiet: true)
                // Mail that was read as it came in makes no alert, but AutoFill still gets its code.
                if arrival.detail != nil, ruled.delivery != .silent { _ = await PushCodeIngest.store(arrival) }
                delivery.finish(with: line.text, userInfo: line.userInfo, quiet: true); return
            }
            // The user's rules apply here too. Without the filtering entitlement a push cannot be withheld, so a
            // muted or blocked mail shows only the neutral text, silently, and quiet hours drop the sound.
            let bell = bells.bell(ruled), log = PersonalKeychainMailBellLog(writer: .extension)
            // Written beside the rest, and finished once the notification is out: nothing waits for it.
            log.add(bells.record(of: arrival, bell))
            defer {
                PersonalMailDiagnostics.note("push.bell", bells.diagnostics(bell, accountID: arrival.entry.accountID), accountID: arrival.entry.accountID)
                log.settle()
            }
            // The app takes this notification back once the mail is read on any device: the neutral line of a silenced
            // one too.
            let byOwnRule = bells.ruled(arrival), messageKey = arrival.userInfo.merging(byOwnRule.mark) { $1 }
            if bell.delivery == .silent {
                delivery.prepare(nil, userInfo: messageKey, quiet: true)
                // "新邮件通知" is about alerts: AutoFill still gets the code.
                if ruled.delivery != .silent { _ = await PushCodeIngest.store(arrival) }
                delivery.finish(with: nil, userInfo: messageKey, quiet: true); return
            }
            let text = { (copyable: Bool) in
                PersonalPushContent.text(
                    for: arrival, previewsOnlyWhenUnlocked: unlockedOnly, copyable: copyable, showsSubject: preferences.showsSubject, ruled: byOwnRule.words
                )
            }
            if bell.delivery == .list {
                // Mail that rings nobody. An alert that rang stands here still, and this one does not take its place.
                let displayed = await Self.displayed(identifier)
                let shown = { (reference: [String: String]?) in
                    PersonalPushContent.quiet(arrival, displayed: displayed, text: text(reference != nil), reference: reference)
                }
                let first = shown(nil)
                delivery.prepare(first.text, userInfo: first.userInfo, quiet: true)
                // Of a sender whose mail never rings the code is stored all the same.
                let stored = await PushCodeIngest.store(arrival)
                let last = shown(preferences.codeNotifications ? stored : nil)
                delivery.finish(with: last.text, userInfo: last.userInfo, quiet: true); return
            }
            let isQuiet = bell.delivery == .quiet || arrival.isRepeated
            // The mail's own notification, without the code, is ready now: should the system end the extension while
            // the code is being stored, that goes out instead of the neutral text (2026-12-01 R82).
            delivery.prepare(text(false), userInfo: messageKey, quiet: isQuiet)
            // The code is stored for AutoFill whatever the notification preferences say; the notification carries its
            // copy action only while "验证码通知" is on, as the app's own notifications do (2026-12-01 R75).
            let stored = await PushCodeIngest.store(arrival)
            let reference = preferences.codeNotifications ? stored : nil
            let info = (reference ?? [:]).merging(messageKey) { _, key in key }
            delivery.finish(with: text(reference != nil), userInfo: info, quiet: isQuiet)
        }
    }

    /// This mailbox's last alert, when Notification Center still shows it. The pushes of a mailbox share a collapse id,
    /// which is their identifier, so this push is about to take its place.
    @MainActor private static func displayed(_ identifier: String) async -> PersonalPushContent.Displayed? {
        await UNUserNotificationCenter.current().deliveredNotifications()
            .first { $0.request.identifier == identifier }.map { PersonalPushContent.Displayed($0.request.content, deliveredAt: $0.date) }
    }

    override func serviceExtensionTimeWillExpire() {
        delivery.work?.cancel()
        delivery.finishPrepared()
    }
}

/// The handler must be called exactly once, from whichever of the work and the expiry callback comes first.
private final class Delivery: @unchecked Sendable {
    private let lock = NSLock()
    private var content: UNMutableNotificationContent?
    private var handler: ((UNNotificationContent) -> Void)?
    var work: Task<Void, Never>?
    private var prepared: (text: PersonalPushContent.Text?, userInfo: [String: String]?, quiet: Bool)?
    private var number: (@Sendable () -> Int?)?

    func start(content: UNMutableNotificationContent, handler: @escaping (UNNotificationContent) -> Void) {
        lock.withLock { self.content = content; self.handler = handler }
    }

    /// What the expiry delivers instead of the neutral text with its sound, once that is known.
    func prepare(_ text: PersonalPushContent.Text?, userInfo: [String: String]? = nil, quiet: Bool) {
        lock.withLock { prepared = (text, userInfo, quiet) }
    }

    /// Where the icon's number comes from. It is asked on the way out, whichever that is: the app may be counting meanwhile.
    func count(_ number: @escaping @Sendable () -> Int?) {
        lock.withLock { self.number = number }
    }

    /// The expiry: the prepared notification if there is one, the neutral text otherwise.
    func finishPrepared() {
        let ready = lock.withLock { prepared }
        if let ready {
            finish(with: ready.text, userInfo: ready.userInfo, quiet: ready.quiet)
        } else {
            finish(with: nil)
        }
    }

    func finish(with text: PersonalPushContent.Text?, userInfo: [String: String]? = nil, quiet: Bool = false) {
        let (content, handler) = lock.withLock { () -> (UNMutableNotificationContent?, ((UNNotificationContent) -> Void)?) in
            defer { self.handler = nil }
            return (self.content, self.handler)
        }
        guard let content, let handler else { return }
        // Without one the icon keeps what it has.
        if let number = lock.withLock({ self.number })?() { content.badge = NSNumber(value: number) }
        if quiet {
            content.sound = nil
            content.interruptionLevel = .passive
        }
        if let text {
            content.title = text.title
            content.body = text.body
            if let category = text.category { content.categoryIdentifier = category }
        }
        if let userInfo {
            // Kept beside `nx`, which tells the app a foreground push was a wake signal.
            var info = content.userInfo
            for (key, value) in userInfo { info[key] = value }
            content.userInfo = info
        }
        handler(content)
    }
}
