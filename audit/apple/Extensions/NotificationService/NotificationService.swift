import Foundation
import UserNotifications
import NexusFeatures

/// Turns a wake push ("有新邮件", no mail data) into the newest message's sender and subject, read straight from the
/// provider with the credential already on this phone, and stores a verification code it carries so the notification
/// can copy it and the keyboard can offer it. Runs even when the app was swiped away. Anything that fails or runs out
/// of time leaves the neutral text.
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
        delivery.work = Task { @MainActor in
            let settings = await UNUserNotificationCenter.current().notificationSettings()
            let unlockedOnly = settings.showPreviewsSetting == .whenAuthenticated
            // Well inside the extension's ~30 s. A provider this phone cannot reach (Gmail without its proxy) gives up
            // here, and the neutral text, which already names the mailbox, goes out instead of waiting longer.
            let arrival = await withTaskGroup(of: PersonalPushContent.Arrival?.self) { group in
                group.addTask { await PersonalPushContent.newestArrival(accountID: accountID) }
                group.addTask { try? await Task.sleep(for: .seconds(12)); return nil }
                let first = await group.next() ?? nil
                group.cancelAll()
                return first
            }
            guard let arrival, !Task.isCancelled else {
                PersonalMailDiagnostics.note("push.unresolved", "cancelled=\(Task.isCancelled)")
                delivery.finish(with: nil); return
            }
            // The user's rules apply here too. Without the filtering entitlement a push cannot be withheld, so a
            // muted or blocked mail shows only the neutral text, silently, and quiet hours drop the sound.
            let rules = (try? PersonalKeychainMailRules().load()) ?? PersonalMailRules()
            let decision = rules.delivery(accountID: arrival.entry.accountID, sender: arrival.header.from, subject: arrival.header.subject)
            // The app's catch-up skips what was handled here, so the same mail is not announced twice, silenced or not.
            PersonalPushAnnouncements().record(
                accountID: arrival.entry.accountID, .init(uidValidity: arrival.uidValidity, uid: arrival.header.uid)
            )
            if decision == .silent {
                delivery.finish(with: nil, quiet: true); return
            }
            let reference = await PushCodeIngest.store(arrival)
            // The message's key, so the app takes this notification back once the mail is read on any device.
            var info = reference ?? [:]
            info[PersonalMailNotificationKey.userInfoKey] = PersonalMailNotificationKey.make(
                accountID: arrival.entry.accountID, uidValidity: arrival.uidValidity, uid: arrival.header.uid
            )
            delivery.finish(
                with: PersonalPushContent.text(for: arrival, previewsOnlyWhenUnlocked: unlockedOnly, copyable: reference != nil),
                userInfo: info, quiet: decision == .quiet
            )
        }
    }

    override func serviceExtensionTimeWillExpire() {
        delivery.work?.cancel()
        delivery.finish(with: nil)
    }
}

/// The handler must be called exactly once, from whichever of the work and the expiry callback comes first.
private final class Delivery: @unchecked Sendable {
    private let lock = NSLock()
    private var content: UNMutableNotificationContent?
    private var handler: ((UNNotificationContent) -> Void)?
    var work: Task<Void, Never>?

    func start(content: UNMutableNotificationContent, handler: @escaping (UNNotificationContent) -> Void) {
        lock.withLock { self.content = content; self.handler = handler }
    }

    func finish(with text: PersonalPushContent.Text?, userInfo: [String: String]? = nil, quiet: Bool = false) {
        let (content, handler) = lock.withLock { () -> (UNMutableNotificationContent?, ((UNNotificationContent) -> Void)?) in
            defer { self.handler = nil }
            return (self.content, self.handler)
        }
        guard let content, let handler else { return }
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
