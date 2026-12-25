import AppKit
import SwiftUI
import MetiqKit
import OSLog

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
    private var terminating = false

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

    func applicationDidFinishLaunching(_ notification: Notification) { store?.start() }
    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { false }

    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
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
        WindowGroup("Metiq", id: "main") {
            if let store = delegate.store { MainWindow(store: store) }
            else { ContentUnavailableView("Cannot Open Profiles", systemImage: "folder.badge.questionmark") }
        }
        .defaultSize(width: 960, height: 640)
        Settings {
            if let store = delegate.store { ProfileSettings(store: store).frame(width: 530) }
        }
        #if METIQ_EXPERIMENTAL_RELAY_CHAT
        Window("Experimental Relay Chat", id: "relay-chat") {
            if let store = delegate.store { RelayChatWindow(identity: store.identity).id(store.profileID) }
        }
        #endif
        MenuBarExtra("Metiq", systemImage: "bubble.left.and.bubble.right") {
            if let store = delegate.store {
                let connected = store.contexts.values.filter { $0.phase == .connected }.count
                Text(store.contexts.count > 1 ? "\(connected) of \(store.contexts.count) daemons connected" : store.phase.rawValue)
            } else { Text("Profiles Unavailable") }
            Button("Open Workspace") { activate("main") }
#if METIQ_EXPERIMENTAL_RELAY_CHAT
            Button("Experimental Relay Chat…") { activate("relay-chat") }
#endif
            SettingsLink { Text("Settings…") }.keyboardShortcut(",")
            Divider()
            Button("Quit Metiq") { NSApp.terminate(nil) }.keyboardShortcut("q")
        }
    }

    private func activate(_ window: String) {
        NSApp.activate()
        openWindow(id: window)
    }
}
