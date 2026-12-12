import SwiftUI
import UIKit
import UniformTypeIdentifiers

@main
struct UClipIOSApp: App {
    var body: some Scene {
        WindowGroup {
            ContentView()
        }
    }
}

struct ContentView: View {
    @Environment(\.scenePhase) private var scenePhase

    @State private var peerURL: String = SharedSettings.shared.peerURL
    @State private var authToken: String = SharedSettings.shared.authToken
    @State private var autoPullOnOpen: Bool = SharedSettings.shared.autoPullOnAppOpen
    @State private var autoPushOnKeyboard: Bool = SharedSettings.shared.autoPushOnKeyboardOpen
    @State private var autoSwitchBack: Bool = SharedSettings.shared.autoSwitchBackAfterPaste

    @State private var statusText: String = "Ready (direct iOS ↔ Linux over Tailscale)"
    @State private var remoteText: String = ""
    @State private var remoteOrigin: String = ""
    @State private var busy: Bool = false

    private var client: ClipboardSyncClient {
        ClipboardSyncClient(baseURLString: peerURL, bearerToken: authToken)
    }

    var body: some View {
        NavigationStack {
            List {
                Section("Direct Text Sync (No Mac Required)") {
                    Button {
                        Task { await pullFromLinux() }
                    } label: {
                        Label("Pull Latest Text from Linux", systemImage: "arrow.down.doc.fill")
                    }
                    .disabled(busy)

                    // Native PasteButton sends iPhone clipboard text to Linux without the iOS paste popup.
                    PasteButton(supportedContentTypes: [.plainText, .utf8PlainText]) { providers in
                        Task { await pushProviders(providers) }
                    }
                    .buttonBorderShape(.roundedRectangle)
                }

                Section("Latest Synced Text") {
                    Text(statusText)
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                    if !remoteText.isEmpty {
                        VStack(alignment: .leading, spacing: 4) {
                            if !remoteOrigin.isEmpty {
                                Text("From \(remoteOrigin)")
                                    .font(.caption)
                                    .foregroundStyle(.secondary)
                            }
                            Text(remoteText)
                                .font(.body)
                                .textSelection(.enabled)
                                .lineLimit(8)
                        }
                    }
                }

                Section("Linux Peer (Tailscale)") {
                    TextField("Linux URL (e.g. http://100.76.70.69:8377)", text: $peerURL)
                        .keyboardType(.URL)
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()
                        .onChange(of: peerURL) { _, v in SharedSettings.shared.peerURL = v }

                    SecureField("Auth Token (optional on same Tailnet)", text: $authToken)
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()
                        .onChange(of: authToken) { _, v in SharedSettings.shared.authToken = v }

                    Toggle("Auto-pull when opening app", isOn: $autoPullOnOpen)
                        .onChange(of: autoPullOnOpen) { _, v in SharedSettings.shared.autoPullOnAppOpen = v }
                }

                Section("Custom Keyboard (UClipKeyboard)") {
                    Toggle("Auto-send iPhone clipboard when keyboard opens", isOn: $autoPushOnKeyboard)
                        .onChange(of: autoPushOnKeyboard) { _, v in SharedSettings.shared.autoPushOnKeyboardOpen = v }

                    Toggle("Switch back to Apple keyboard after pasting", isOn: $autoSwitchBack)
                        .onChange(of: autoSwitchBack) { _, v in SharedSettings.shared.autoSwitchBackAfterPaste = v }

                    VStack(alignment: .leading, spacing: 6) {
                        Text("One-time iOS Setup:")
                            .font(.subheadline.weight(.semibold))
                        Text("1. Settings → General → Keyboard → Keyboards → Add New Keyboard → uclip")
                        Text("2. Tap uclip → enable Allow Full Access (required for Tailscale & clipboard).")
                        Text("3. Optional: Settings → Apps → uclip → Paste from Other Apps → Allow (removes paste prompt).")
                    }
                    .font(.footnote)
                    .foregroundStyle(.secondary)
                }
            }
            .navigationTitle("uclip")
        }
        .onChange(of: scenePhase) { _, phase in
            if phase == .active && autoPullOnOpen {
                Task { await pullFromLinux() }
            }
        }
    }

    @MainActor
    private func pullFromLinux() async {
        busy = true
        defer { busy = false }
        statusText = "Pulling from Linux..."
        do {
            let clip = try await client.fetchLatestText()
            guard clip.hasText, let text = clip.text, !text.isEmpty else {
                statusText = "Linux clipboard is empty."
                return
            }
            UIPasteboard.general.string = text
            SharedSettings.shared.lastSyncedText = text
            remoteText = text
            remoteOrigin = clip.origin ?? clip.device ?? "Linux"
            statusText = "Copied \(text.count) chars to iPhone clipboard."
        } catch {
            statusText = "Pull failed: \(error.localizedDescription)"
        }
    }

    @MainActor
    private func pushProviders(_ providers: [NSItemProvider]) async {
        guard let provider = providers.first else { return }
        busy = true
        defer { busy = false }
        statusText = "Sending to Linux..."
        do {
            let data = try await loadTextData(provider: provider)
            guard let data, let text = String(data: data, encoding: .utf8), !text.isEmpty else {
                statusText = "No text found in clipboard."
                return
            }
            try await client.pushText(text)
            SharedSettings.shared.lastSyncedText = text
            remoteText = text
            remoteOrigin = UIDevice.current.name
            statusText = "Sent \(text.count) chars to Linux!"
        } catch {
            statusText = "Send failed: \(error.localizedDescription)"
        }
    }

    private func loadTextData(provider: NSItemProvider) async throws -> Data? {
        for typeID in [UTType.utf8PlainText.identifier, UTType.plainText.identifier] {
            if provider.hasItemConformingToTypeIdentifier(typeID) {
                return try await withCheckedThrowingContinuation { cont in
                    provider.loadDataRepresentation(forTypeIdentifier: typeID) { data, err in
                        if let err { cont.resume(throwing: err) }
                        else { cont.resume(returning: data) }
                    }
                }
            }
        }
        return nil
    }
}
