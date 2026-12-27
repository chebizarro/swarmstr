import AppKit
import SwiftUI
import MetiqKit
import OSLog
import Sparkle

@main struct MetiqApp {
    @MainActor static func main() async {
        if CommandLine.arguments.dropFirst().first == "--isolated-smoke" {
            do { try await runSmoke(Array(CommandLine.arguments.dropFirst(2))) }
            catch {
                let message = "Metiq app smoke failed: \(error as? GatewayFailure ?? .protocolViolation)\n"
                FileHandle.standardError.write(Data(message.utf8))
                exit(1)
            }
            return
        }
        DesktopApp.main()
    }
}

@MainActor final class AppDelegate: NSObject, NSApplicationDelegate {
    let store: AppStore?
    let integration = OSIntegration()
    private var terminating = false
    private(set) var updater: SPUStandardUpdaterController?

    override init() {
        do {
            let url = try FileManager.default.url(for: .applicationSupportDirectory, in: .userDomainMask,
                                                  appropriateFor: nil, create: true)
                .appendingPathComponent("Metiq/Profiles", isDirectory: true)
            let profiles = try NativeProfileStore(directory: url)
            store = AppStore(profiles: DaemonProfiles(store: profiles) { profile in
                KeychainDeviceVault(service: "org.metiq.desktop.operator.\(profile.credentialRef.uuidString)", profile: profile.id)
            }, defaults: .standard, monitorNetwork: true,
               cacheRoot: url.deletingLastPathComponent().appending(path: "DesktopCache"),
               onboardingMetadata: url.deletingLastPathComponent())
        } catch { store = nil }
        super.init()
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        if Bundle.main.object(forInfoDictionaryKey: "SUFeedURL") is String,
           let key = Bundle.main.object(forInfoDictionaryKey: "SUPublicEDKey") as? String,
           Data(base64Encoded: key)?.count == 32 {
            updater = SPUStandardUpdaterController(startingUpdater: true, updaterDelegate: nil, userDriverDelegate: nil)
        }
        ServiceController.local.refreshInstalledHelpers()
        integration.talkContext = { [weak self] in self?.store?.selectedContext?.talk }
        integration.start()
        store?.integration = integration
        store?.start()
        integration.startWake { [weak self] in self?.store?.selectedContext }
    }

    func application(_ application: NSApplication, open urls: [URL]) {
        guard urls.count == 1, let url = urls.first else { return }
        integration.openLink(url.absoluteString)
    }

    func applicationDidBecomeActive(_ notification: Notification) { integration.refreshLogin() }
    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows visible: Bool) -> Bool {
        if !visible, let open = integration.openWindow { open(); return false }
        return true
    }

    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { false }

    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        integration.stopHotkey()
        integration.stopWake()
        guard let store else { return .terminateNow }
        guard !terminating else { return .terminateLater }
        terminating = true
        Task {
            let failed = await store.shutdown()
            if !failed.isEmpty {
                Logger(subsystem: "org.metiq.desktop", category: "shutdown").error("Capture cancellation delivery was not confirmed")
                let alert = NSAlert()
                alert.messageText = "Cancellation Delivery Unconfirmed"
                alert.informativeText = "The daemon did not confirm cancellation for \(failed.count) capture(s)."
                alert.runModal()
            }
            sender.reply(toApplicationShouldTerminate: true)
        }
        return .terminateLater
    }
}

struct DesktopApp: App {
    @NSApplicationDelegateAdaptor(AppDelegate.self) var delegate
    @Environment(\.openWindow) private var openWindow

    var body: some Scene {
        WindowGroup(HelperTrust.windowTitle, id: "main") {
            if let store = delegate.store { MainWindow(store: store, integration: delegate.integration)
                .onAppear { delegate.integration.openWindow = { [openWindow] in openWindow(id: "main") } } }
            else { ContentUnavailableView("Cannot Open Profiles", systemImage: "folder.badge.questionmark") }
        }
        .defaultSize(width: 960, height: 640)
        .commands {
            CommandGroup(after: .appInfo) {
                Button("Check for Updates…") { delegate.updater?.checkForUpdates(nil) }
                    .disabled(delegate.updater == nil)
            }
        }
        Settings {
            if let store = delegate.store { ProfileSettings(store: store, integration: delegate.integration).frame(width: 530) }
        }
        #if METIQ_EXPERIMENTAL_RELAY_CHAT
        Window("Experimental Relay Chat", id: "relay-chat") {
            if let store = delegate.store { RelayChatWindow(identity: store.identity).id(store.profileID) }
        }
        #endif
        MenuBarExtra(isInserted: .constant(OSIntegration.allows(.feature_status_item))) {
            let context = delegate.store?.selectedContext
            Text(DesktopIcon(context: context).rawValue)
            if delegate.integration.wake.listening { Text("Listening for Hey Metiq") }
            Button("Open Metiq") { activate("main") }
            if OSIntegration.allows(.feature_quick_entry) {
                Button("Quick Entry") {
                    delegate.integration.openQuickEntry()
                }.disabled(context?.availability(.feature_history) != .available)
            }
            if let context, context.availability(.feature_sessions) == .available,
               context.availability(.feature_history) == .available, !context.sessions.isEmpty {
                Menu("Recent Sessions") {
                    ForEach(Array(context.sessions.prefix(5).enumerated()), id: \.offset) { index, session in
                        Button("Session \(index + 1)") {
                            if let route = NotificationRoute(profile: context.profile.id, section: .session, session: session.id) {
                                delegate.integration.open(route)
                            }
                        }
                    }
                }
            }
            if let context, context.availability(.feature_approvals_read) == .available {
                Button("Inbox (\(context.approvals.count))") {
                    if let route = NotificationRoute(profile: context.profile.id, section: .inbox) {
                        delegate.integration.open(route)
                    }
                }
            }
            if OSIntegration.allows(.feature_daemon_service) {
                Button("Local Service: \(ServiceController.local.lastResult?.message ?? "Not Checked")") {
                    Task { await ServiceController.local.call(.status) }
                }.disabled(ServiceController.local.busy)
            }
            Divider()
            #if METIQ_EXPERIMENTAL_RELAY_CHAT
            Button("Experimental Relay Chat…") { activate("relay-chat") }
            #endif
            SettingsLink { Text("Settings…") }.keyboardShortcut(",")
            Button("Quit Metiq") { NSApp.terminate(nil) }.keyboardShortcut("q")
        } label: {
            let state = DesktopIcon(context: delegate.store?.selectedContext)
            if delegate.integration.wake.listening { Label("Metiq: Listening for Hey Metiq", systemImage: "mic.fill") }
            else { Label("Metiq: \(state.rawValue)", systemImage: state.symbol) }
        }
    }

    private func activate(_ window: String) {
        NSApp.activate()
        openWindow(id: window)
    }
}
