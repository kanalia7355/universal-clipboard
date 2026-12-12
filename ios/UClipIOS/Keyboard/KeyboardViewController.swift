import SwiftUI
import UIKit

@MainActor
final class KeyboardViewModel: ObservableObject {
    @Published var hasFullAccess: Bool = false
    @Published var remoteText: String = ""
    @Published var remoteOrigin: String = ""
    @Published var statusMessage: String = "Connecting..."
    @Published var isConnected: Bool = false
    @Published var isBusy: Bool = false

    private var streamTask: Task<Void, Never>?

    func onAppear(fullAccess: Bool) {
        self.hasFullAccess = fullAccess
        guard fullAccess else {
            statusMessage = "Enable Allow Full Access in Settings → Keyboard → uclip"
            isConnected = false
            return
        }

        Task {
            await refreshAndAutoPush()
        }
        startLiveStream()
    }

    func onDisappear() {
        streamTask?.cancel()
        streamTask = nil
    }

    func refreshAndAutoPush() async {
        guard hasFullAccess else { return }
        isBusy = true
        defer { isBusy = false }

        let client = ClipboardSyncClient.fromSettings()
        do {
            let clip = try await client.fetchLatestText()
            isConnected = true
            if clip.hasText, let txt = clip.text, !txt.isEmpty {
                remoteText = txt
                remoteOrigin = clip.origin ?? clip.device ?? "Linux"
                statusMessage = "Live • \(remoteOrigin)"
            } else {
                remoteText = ""
                remoteOrigin = clip.device ?? "Linux"
                statusMessage = "Connected to \(remoteOrigin) (empty)"
            }

            // If user copied new text on iPhone, automatically sync it straight to Linux.
            if SharedSettings.shared.autoPushOnKeyboardOpen {
                await autoPushIfLocalChanged(client: client, currentRemote: remoteText)
            }
        } catch {
            isConnected = false
            statusMessage = "Offline: \(error.localizedDescription)"
        }
    }

    func sendLocalClipboardNow() async {
        guard hasFullAccess else { return }
        guard let local = UIPasteboard.general.string, !local.isEmpty else {
            statusMessage = "iPhone clipboard is empty"
            return
        }
        isBusy = true
        defer { isBusy = false }
        let client = ClipboardSyncClient.fromSettings()
        do {
            try await client.pushText(local)
            SharedSettings.shared.lastSyncedText = local
            remoteText = local
            remoteOrigin = UIDevice.current.name
            isConnected = true
            statusMessage = "Sent \(local.count) chars → Linux!"
        } catch {
            statusMessage = "Send failed: \(error.localizedDescription)"
        }
    }

    private func autoPushIfLocalChanged(client: ClipboardSyncClient, currentRemote: String) async {
        guard UIPasteboard.general.hasStrings,
              let local = UIPasteboard.general.string,
              !local.isEmpty else { return }

        if local == SharedSettings.shared.lastSyncedText || local == currentRemote {
            return
        }
        do {
            try await client.pushText(local)
            SharedSettings.shared.lastSyncedText = local
            remoteText = local
            remoteOrigin = UIDevice.current.name
            statusMessage = "Auto-sent \(local.count) chars → Linux"
        } catch {
            // Keep remote clipboard visible even if auto-push fails.
        }
    }

    private func startLiveStream() {
        streamTask?.cancel()
        streamTask = Task {
            let client = ClipboardSyncClient.fromSettings()
            while !Task.isCancelled {
                do {
                    for try await clip in client.streamUpdates() {
                        if Task.isCancelled { break }
                        isConnected = true
                        if clip.hasText, let txt = clip.text, !txt.isEmpty {
                            remoteText = txt
                            remoteOrigin = clip.origin ?? clip.device ?? "Linux"
                            statusMessage = "Live • \(remoteOrigin)"
                        }
                    }
                } catch {
                    if Task.isCancelled { break }
                    isConnected = false
                }
                try? await Task.sleep(nanoseconds: 2_000_000_000)
            }
        }
    }
}

final class KeyboardViewController: UIInputViewController {
    private let viewModel = KeyboardViewModel()
    private var hostingController: UIHostingController<KeyboardView>?

    override func viewDidLoad() {
        super.viewDidLoad()

        let rootView = KeyboardView(
            viewModel: viewModel,
            showGlobeKey: true,
            onInsertText: { [weak self] text in
                guard let self else { return }
                self.textDocumentProxy.insertText(text)
                SharedSettings.shared.lastSyncedText = text
                if SharedSettings.shared.autoSwitchBackAfterPaste {
                    self.advanceToNextInputMode()
                }
            },
            onDeleteBackward: { [weak self] in
                self?.textDocumentProxy.deleteBackward()
            },
            onInsertNewline: { [weak self] in
                self?.textDocumentProxy.insertText("\n")
            },
            onInsertSpace: { [weak self] in
                self?.textDocumentProxy.insertText(" ")
            },
            onNextKeyboard: { [weak self] in
                self?.advanceToNextInputMode()
            }
        )

        let host = UIHostingController(rootView: rootView)
        host.view.backgroundColor = .clear
        host.view.translatesAutoresizingMaskIntoConstraints = false
        addChild(host)
        view.addSubview(host.view)
        host.didMove(toParent: self)

        NSLayoutConstraint.activate([
            host.view.leadingAnchor.constraint(equalTo: view.leadingAnchor),
            host.view.trailingAnchor.constraint(equalTo: view.trailingAnchor),
            host.view.topAnchor.constraint(equalTo: view.topAnchor),
            host.view.bottomAnchor.constraint(equalTo: view.bottomAnchor),
            host.view.heightAnchor.constraint(equalToConstant: 230)
        ])
        self.hostingController = host
    }

    override func viewWillAppear(_ animated: Bool) {
        super.viewWillAppear(animated)
        viewModel.onAppear(fullAccess: self.hasFullAccess)
    }

    override func viewWillDisappear(_ animated: Bool) {
        super.viewWillDisappear(animated)
        viewModel.onDisappear()
    }
}
