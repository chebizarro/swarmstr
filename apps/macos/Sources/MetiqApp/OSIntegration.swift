import Speech
import AVFoundation
import AppKit
import MetiqKit
import Observation
import ServiceManagement
import SwiftUI
import UserNotifications

struct NotificationRoute: Equatable, Hashable, Sendable {
    enum Section: String, Sendable { case inbox, session }
    let profile: UUID
    let section: Section
    let session: String?

    init?(profile: UUID, section: Section, session: String? = nil) {
        switch section {
        case .inbox: guard session == nil else { return nil }
        case .session:
            guard let session, !session.isEmpty, session.utf8.count <= 512,
                  !session.unicodeScalars.contains(where: CharacterSet.controlCharacters.contains) else { return nil }
        }
        self.profile = profile
        self.section = section
        self.session = session
    }

    init?(_ fields: [AnyHashable: Any]) {
        guard let raw = fields["profile"] as? String, let profile = UUID(uuidString: raw),
              let rawSection = fields["section"] as? String, let section = Section(rawValue: rawSection),
              Set(fields.keys) == (section == .inbox ? ["profile", "section"] : ["profile", "section", "session"])
        else { return nil }
        self.init(profile: profile, section: section, session: fields["session"] as? String)
    }

    var fields: [String: String] {
        var result = ["profile": profile.uuidString, "section": section.rawValue]
        result["session"] = session
        return result
    }

    @MainActor func destination(in context: DaemonContext?) -> WorkspaceDestination? {
        guard let context, context.profile.id == profile, context.phase == .connected else { return nil }
        switch section {
        case .inbox:
            return context.availability(.feature_approvals_read) == .available ? .init(.route_overview) : nil
        case .session:
            guard let session, context.availability(.feature_sessions) == .available,
                  context.availability(.feature_history) == .available,
                  context.sessions.contains(where: { $0.id == session }) else { return nil }
            return .init(session: session)
        }
    }
}

enum DesktopIcon: String {
    case disconnected = "Disconnected", connecting = "Connecting", ready = "Ready", active = "Active", attention = "Attention"

    @MainActor init(context: DaemonContext?) {
        switch context?.phase {
        case .loading, .reconnecting, .pairing: self = .connecting
        case .connected:
            self = context?.approvals.isEmpty == false ? .attention : context?.hasActiveRuns == true ? .active : .ready
        case .locked, .denied, .unsupported: self = .attention
        default: self = .disconnected
        }
    }

    var symbol: String {
        switch self {
        case .disconnected: "bolt.slash"
        case .connecting: "arrow.trianglehead.clockwise"
        case .ready: "checkmark.circle"
        case .active: "bolt.circle"
        case .attention: "exclamationmark.circle"
        }
    }
}

@MainActor @Observable final class OSIntegration: NSObject, UNUserNotificationCenterDelegate {
    private(set) var notificationPermission = false
    private(set) var loginStatus = SMAppService.Status.notRegistered
    private(set) var settingsMessage: String?
    @ObservationIgnored var openWindow: (() -> Void)?
    struct LinkRequest: Equatable {
        let id = UUID()
        let link: DesktopLink?
    }
    private(set) var linkRequest: LinkRequest?
    private(set) var receivedLink = false
    private(set) var hotkeyDigit = 0
    private(set) var hotkeyStatus: String?
    @ObservationIgnored private lazy var hotkey = DesktopHotkey { [weak self] in self?.openQuickEntry() }
    private(set) var talkHotkeyDigit = 0
    private(set) var talkHotkeyStatus: String?
    @ObservationIgnored var talkContext: (() -> TalkMode?)?
    @ObservationIgnored private weak var heldTalk: TalkMode?
    @ObservationIgnored private lazy var talkHotkey = DesktopHotkey(talkAction: { [weak self] pressed in
        guard let self else { return }
        if pressed {
            if let target = self.talkContext?(), target.ready {
                self.heldTalk = target
                target.setGlobalPressed(true)
            }
        } else {
            self.heldTalk?.setGlobalPressed(false)
            self.heldTalk = nil
        }
    })
    let wake = WakeListener()
    private(set) var wakeOptIn = false
    private(set) var wakePermissionMessage: String?
    private var permissionRequest = UUID()
    private var wakeContext: (() -> DaemonContext?)?
    private var wakeObservation = UUID()
    private var wakeTarget: UUID?
    private var screenLocked = true
    private var sessionActive = false
    private(set) var wakeRevision = UUID()

    func startWake(_ selected: @escaping () -> DaemonContext?) {
        wakeContext = selected
        let screen = DistributedNotificationCenter.default()
        screen.addObserver(self, selector: #selector(didLock), name: .init("com.apple.screenIsLocked"), object: nil, suspensionBehavior: .deliverImmediately)
        screen.addObserver(self, selector: #selector(didUnlock), name: .init("com.apple.screenIsUnlocked"), object: nil, suspensionBehavior: .deliverImmediately)
        let session = NSWorkspace.shared.notificationCenter
        session.addObserver(self, selector: #selector(didDeactivateSession), name: NSWorkspace.sessionDidResignActiveNotification, object: nil)
        session.addObserver(self, selector: #selector(didActivateSession), name: NSWorkspace.sessionDidBecomeActiveNotification, object: nil)
        readScreenState()
        watchWakeContext()
        if UserDefaults.standard.bool(forKey: "WakeWordEnabled") {
            wakeOptIn = true
            wake.setEnabled((!AppleWakeDetector.canRecognizeOnDevice || SFSpeechRecognizer.authorizationStatus() == .authorized) &&
                            AVCaptureDevice.authorizationStatus(for: .audio) == .authorized)
            if !wake.enabled { wakePermissionMessage = "Check microphone and speech permissions, then turn wake word off and on." }
        }
    }

    private func readScreenState() {
        let state = CGSessionCopyCurrentDictionary() as? [String: Any]
        sessionActive = state?[kCGSessionOnConsoleKey as String] as? Bool == true &&
                        state?[kCGSessionLoginDoneKey as String] as? Bool == true
        screenLocked = state == nil || (state?["CGSSessionScreenIsLocked"] as? Bool == true)
        wake.setLocked(screenLocked || !sessionActive)
    }

    @objc private func didLock() { screenLocked = true; wake.setLocked(true) }
    @objc private func didUnlock() { screenLocked = false; wake.setLocked(!sessionActive) }
    @objc private func didDeactivateSession() { sessionActive = false; wake.setLocked(true) }
    @objc private func didActivateSession() { readScreenState() }

    func configureWake(_ enabled: Bool) {
        wakeOptIn = enabled
        wakePermissionMessage = nil
        let request = UUID()
        permissionRequest = request
        UserDefaults.standard.set(enabled, forKey: "WakeWordEnabled")
        if !enabled { wake.setEnabled(false); return }
        Task { [weak self] in
            guard let self, self.permissionRequest == request else { return }
            let speech: SFSpeechRecognizerAuthorizationStatus
            if AppleWakeDetector.canRecognizeOnDevice {
                speech = await withCheckedContinuation { continuation in
                    SFSpeechRecognizer.requestAuthorization { continuation.resume(returning: $0) }
                }
            } else { speech = .authorized }
            guard self.permissionRequest == request else { return }
            let allowed = speech == .authorized ? await AVCaptureDevice.requestAccess(for: .audio) : false
            guard self.permissionRequest == request else { return }
            if !allowed { self.wakePermissionMessage = "Allow microphone and speech recognition in System Settings to use wake word." }
            self.wake.setEnabled(allowed)
        }
    }

    private func watchWakeContext() {
        guard let wakeContext else { return }
        let observation = wakeObservation
        let target = withObservationTracking {
            guard let context = wakeContext(), context.fence != nil, !context.talk.open,
                  context.availability(.feature_wake_word) == .available,
                  context.availability(.feature_talk_relay) == .available else { return nil as DaemonContext? }
            return context
        } onChange: { [weak self] in
            Task { @MainActor in
                guard let self, self.wakeObservation == observation else { return }
                self.watchWakeContext()
            }
        }
        wake.bind(target?.fence) { [weak self, weak target, origin = target?.fence] in
            guard let self, let target, let origin, target.fence == origin,
                  self.wakeContext?() === target, !self.screenLocked, self.sessionActive else { return }
            target.talk.start()
            self.wakeTarget = origin.profile
            self.quickEntry = false
            self.pending = nil
            self.wakeRevision = UUID()
            NSApp.activate()
            self.openWindow?()
            Task { [weak self] in
                do {
                    let reply = try await target.surfaceCall(.init(.feature_wake_word, .method_wake),
                      params: ["source": .string("voice"), "text": .string("Desktop wake word")], fence: origin)
                    guard reply["woken"]?.bool == true else { throw GatewayFailure.protocolViolation }
                } catch {
                    self?.wakePermissionMessage = "The daemon did not confirm wake."
                }
            }
        }
    }

    func takeWakeTarget() -> UUID? {
        defer { wakeTarget = nil }
        return wakeTarget
    }

    func stopWake() {
        permissionRequest = UUID()
        wakeObservation = UUID()
        wakeContext = nil
        wake.setEnabled(false)
        DistributedNotificationCenter.default().removeObserver(self)
        NSWorkspace.shared.notificationCenter.removeObserver(self)
    }

    private(set) var quickEntry = false

    func openLink(_ raw: String) {
        guard Self.allows(.feature_deep_links) else { return }
        receivedLink = true
        linkRequest = LinkRequest(link: DesktopLink(raw))
        NSApp.activate()
        openWindow?()
    }

    func finishLink(_ id: UUID) {
        if linkRequest?.id == id { linkRequest = nil }
    }

    func configureHotkey(_ digit: Int) {
        guard Self.allows(.feature_quick_entry) else { return }
        hotkeyDigit = (0...9).contains(digit) ? digit : 0
        UserDefaults.standard.set(hotkeyDigit, forKey: "QuickEntryGlobalDigit")
        hotkeyStatus = hotkey.configure(hotkeyDigit)
    }

    func configureTalkHotkey(_ digit: Int) {
        talkHotkeyDigit = (0...9).contains(digit) ? digit : 0
        UserDefaults.standard.set(talkHotkeyDigit, forKey: "TalkGlobalDigit")
        talkHotkeyStatus = talkHotkey.configure(talkHotkeyDigit)
    }

    func stopHotkey() { hotkey.stop(); talkHotkey.stop() }
    private(set) var pending: NotificationRoute?
    private(set) var revision = UUID()
    private var center: UNUserNotificationCenter? {
        guard Bundle.main.bundleURL.pathExtension == "app" else { return nil }
        return UNUserNotificationCenter.current()
    }

    static func allows(_ feature: DesktopContract.Feature) -> Bool {
        FeatureAvailability(feature, grant: nil) == .available
    }

    func start() {
        refreshLogin()
        configureHotkey(UserDefaults.standard.integer(forKey: "QuickEntryGlobalDigit"))
        configureTalkHotkey(UserDefaults.standard.integer(forKey: "TalkGlobalDigit"))
        guard Self.allows(.feature_notification_routing), let center else { return }
        center.delegate = self
        center.setNotificationCategories(Set(NotificationRoute.Section.allCategories))
        Task {
            notificationPermission = await withCheckedContinuation { continuation in
                center.getNotificationSettings { settings in
                    let status = settings.authorizationStatus
                    continuation.resume(returning: status == .authorized || status == .provisional)
                }
            }
        }
    }

    func enableNotifications() async {
        guard Self.allows(.feature_notification_routing), let center else { return }
        notificationPermission = await withCheckedContinuation { continuation in
            center.requestAuthorization(options: [.alert, .sound]) { granted, error in
                continuation.resume(returning: granted && error == nil)
            }
        }
        settingsMessage = notificationPermission ? nil : "Notifications were not enabled. Check System Settings."
    }

    func refreshLogin() {
        if Bundle.main.bundleURL.pathExtension == "app" { loginStatus = SMAppService.mainApp.status }
    }

    func setLogin(_ enable: Bool) {
        guard Self.allows(.feature_app_autostart), Bundle.main.bundleURL.pathExtension == "app" else { return }
        do {
            if enable { try SMAppService.mainApp.register() }
            else { try SMAppService.mainApp.unregister() }
            settingsMessage = nil
        } catch { settingsMessage = "Could not change the app login item. Check System Settings." }
        refreshLogin()
    }

    func notify(_ route: NotificationRoute) {
        guard Self.allows(.feature_notification_routing), notificationPermission, !NSApp.isActive, let center else { return }
        let content = UNMutableNotificationContent()
        content.title = route.section == .inbox ? "Approval Requested" : "Session Updated"
        content.body = route.section == .inbox ? "Open Metiq to review the request." : "Open Metiq to view the session."
        content.categoryIdentifier = route.section.rawValue
        content.userInfo = route.fields
        // Coalesce per profile and section; the identifier never contains session content.
        let identifier = "\(route.profile.uuidString)/\(route.section.rawValue)"
        center.add(UNNotificationRequest(identifier: identifier, content: content, trigger: nil))
    }

    func open(_ route: NotificationRoute) {
        quickEntry = false
        pending = route
        revision = UUID()
        NSApp.activate()
        openWindow?()
    }

    func openQuickEntry() {
        pending = nil
        quickEntry = true
        revision = UUID()
        NSApp.activate()
        openWindow?()
    }

    func takeQuickEntry() -> Bool {
        defer { quickEntry = false }
        return quickEntry
    }

    func takeRoute() -> NotificationRoute? {
        defer { pending = nil }
        return pending
    }

    nonisolated func userNotificationCenter(_ center: UNUserNotificationCenter,
        didReceive response: UNNotificationResponse) async {
        guard Self.isNavigationAction(response.actionIdentifier),
              let route = NotificationRoute(response.notification.request.content.userInfo) else { return }
        await open(route)
    }

    nonisolated static func isNavigationAction(_ action: String) -> Bool {
        action == UNNotificationDefaultActionIdentifier || action == "open-route"
    }
}

private extension NotificationRoute.Section {
    static var allCategories: [UNNotificationCategory] {
        [Self.inbox, .session].map { section in
            UNNotificationCategory(identifier: section.rawValue, actions: [
                UNNotificationAction(identifier: "open-route",
                    title: section == .inbox ? "Review Request" : "Open Session", options: [.foreground])
            ], intentIdentifiers: [])
        }
    }
}

struct OSIntegrationSettings: View {
    let integration: OSIntegration
    var body: some View {
        if OSIntegration.allows(.feature_app_autostart) {
            Toggle("Open Metiq at Login", isOn: Binding(
                get: { integration.loginStatus == .enabled || integration.loginStatus == .requiresApproval },
                set: { integration.setLogin($0) }))
            Text("This opens the desktop app only. The local daemon has its own service settings.")
                .foregroundStyle(.secondary)
            if integration.loginStatus == .requiresApproval {
                Button("Open Login Items Settings") { SMAppService.openSystemSettingsLoginItems() }
            }
        }
        if OSIntegration.allows(.feature_notification_routing), !integration.notificationPermission {
            Button("Enable Notifications") { Task { await integration.enableNotifications() } }
        }
        if let message = integration.settingsMessage { Text(message).foregroundStyle(.secondary) }
    }
}
