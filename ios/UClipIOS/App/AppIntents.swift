import AppIntents
import UIKit

@available(iOS 16.0, *)
struct PullLinuxClipboardIntent: AppIntent {
    static var title: LocalizedStringResource = "Pull Text from Linux"
    static var description = IntentDescription("Copies the latest text from your Linux clipboard directly to your iPhone over Tailscale.")
    static var openAppWhenRun: Bool = false

    func perform() async throws -> some IntentResult & ProvidesDialog {
        let client = ClipboardSyncClient.fromSettings()
        let clip = try await client.fetchLatestText()
        guard clip.hasText, let text = clip.text, !text.isEmpty else {
            return .result(dialog: "Linux clipboard is empty.")
        }
        await MainActor.run {
            UIPasteboard.general.string = text
            SharedSettings.shared.lastSyncedText = text
        }
        return .result(dialog: "Copied \(text.count) chars from \(clip.origin ?? "Linux").")
    }
}

@available(iOS 16.0, *)
struct PushIOSClipboardIntent: AppIntent {
    static var title: LocalizedStringResource = "Send iPhone Text to Linux"
    static var description = IntentDescription("Sends your current iPhone clipboard text directly to Linux over Tailscale.")
    static var openAppWhenRun: Bool = false

    func perform() async throws -> some IntentResult & ProvidesDialog {
        let text: String? = await MainActor.run {
            UIPasteboard.general.string
        }
        guard let text, !text.isEmpty else {
            return .result(dialog: "iPhone clipboard has no text.")
        }
        let client = ClipboardSyncClient.fromSettings()
        try await client.pushText(text)
        await MainActor.run {
            SharedSettings.shared.lastSyncedText = text
        }
        return .result(dialog: "Sent \(text.count) chars to Linux.")
    }
}

@available(iOS 16.0, *)
struct UClipShortcutsProvider: AppShortcutsProvider {
    static var appShortcuts: [AppShortcut] {
        AppShortcut(
            intent: PullLinuxClipboardIntent(),
            phrases: ["Pull clipboard in \(.applicationName)"],
            shortTitle: "Pull from Linux",
            systemImageName: "arrow.down.doc"
        )
        AppShortcut(
            intent: PushIOSClipboardIntent(),
            phrases: ["Send clipboard in \(.applicationName)"],
            shortTitle: "Send to Linux",
            systemImageName: "arrow.up.doc"
        )
    }
}
