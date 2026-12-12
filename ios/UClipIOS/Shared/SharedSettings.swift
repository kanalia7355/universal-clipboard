import Foundation

/// Shared settings persisted in the App Group so both the main iOS app
/// and the UClipKeyboard extension stay in sync automatically.
final class SharedSettings {
    static let appGroupID = "group.dev.narasaka.uclip"
    static let shared = SharedSettings()

    private let defaults: UserDefaults

    private enum Key {
        static let peerURL = "uclip_peer_url"
        static let authToken = "uclip_auth_token"
        static let autoPullOnAppOpen = "uclip_auto_pull_on_open"
        static let autoPushOnKeyboardOpen = "uclip_auto_push_keyboard"
        static let autoSwitchBackAfterPaste = "uclip_auto_switch_back"
        static let lastSyncedText = "uclip_last_synced_text"
    }

    init() {
        self.defaults = UserDefaults(suiteName: Self.appGroupID) ?? .standard
    }

    /// Direct Tailscale IP or MagicDNS URL of your Linux machine (no Mac bridge required).
    var peerURL: String {
        get { defaults.string(forKey: Key.peerURL) ?? "http://100.76.70.69:8377" }
        set { defaults.set(newValue, forKey: Key.peerURL) }
    }

    /// Optional bearer token (leave blank when both devices share the same Tailscale user).
    var authToken: String {
        get { defaults.string(forKey: Key.authToken) ?? "" }
        set { defaults.set(newValue, forKey: Key.authToken) }
    }

    var autoPullOnAppOpen: Bool {
        get { defaults.object(forKey: Key.autoPullOnAppOpen) as? Bool ?? true }
        set { defaults.set(newValue, forKey: Key.autoPullOnAppOpen) }
    }

    /// When enabled, opening UClipKeyboard automatically sends any new iOS clipboard text to Linux.
    var autoPushOnKeyboardOpen: Bool {
        get { defaults.object(forKey: Key.autoPushOnKeyboardOpen) as? Bool ?? true }
        set { defaults.set(newValue, forKey: Key.autoPushOnKeyboardOpen) }
    }

    /// When enabled, tapping "Paste from Linux" inserts text and immediately switches back to your normal keyboard.
    var autoSwitchBackAfterPaste: Bool {
        get { defaults.object(forKey: Key.autoSwitchBackAfterPaste) as? Bool ?? true }
        set { defaults.set(newValue, forKey: Key.autoSwitchBackAfterPaste) }
    }

    var lastSyncedText: String {
        get { defaults.string(forKey: Key.lastSyncedText) ?? "" }
        set { defaults.set(newValue, forKey: Key.lastSyncedText) }
    }
}
