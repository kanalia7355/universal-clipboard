import SwiftUI

struct KeyboardView: View {
    @ObservedObject var viewModel: KeyboardViewModel
    let showGlobeKey: Bool
    let onInsertText: (String) -> Void
    let onDeleteBackward: () -> Void
    let onInsertNewline: () -> Void
    let onInsertSpace: () -> Void
    let onNextKeyboard: () -> Void

    var body: some View {
        VStack(spacing: 10) {
            // Top bar: live Tailscale connection status + refresh
            HStack(spacing: 8) {
                Circle()
                    .fill(viewModel.isConnected ? Color.green : Color.orange)
                    .frame(width: 8, height: 8)
                Text(viewModel.statusMessage)
                    .font(.caption.weight(.medium))
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
                Spacer()
                Button {
                    Task { await viewModel.refreshAndAutoPush() }
                } label: {
                    Image(systemName: "arrow.clockwise")
                        .font(.subheadline.weight(.semibold))
                        .padding(6)
                }
                .disabled(viewModel.isBusy || !viewModel.hasFullAccess)
            }
            .padding(.horizontal, 12)
            .padding(.top, 8)

            if !viewModel.hasFullAccess {
                VStack(spacing: 6) {
                    Image(systemName: "lock.shield")
                        .font(.title2)
                        .foregroundStyle(.orange)
                    Text("Allow Full Access Required")
                        .font(.subheadline.weight(.semibold))
                    Text("Settings → General → Keyboard → Keyboards → uclip → Allow Full Access")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .multilineTextAlignment(.center)
                }
                .frame(maxWidth: .infinity, maxHeight: .infinity)
                .padding(.horizontal, 16)
            } else {
                // Primary 1-tap Paste card (Linux -> iOS direct insertion via textDocumentProxy)
                Button {
                    if !viewModel.remoteText.isEmpty {
                        onInsertText(viewModel.remoteText)
                    }
                } label: {
                    VStack(alignment: .leading, spacing: 4) {
                        HStack {
                            Label(
                                viewModel.remoteOrigin.isEmpty ? "Paste from Linux" : "Paste from \(viewModel.remoteOrigin)",
                                systemImage: "doc.on.clipboard.fill"
                            )
                            .font(.caption.weight(.semibold))
                            .foregroundStyle(.blue)
                            Spacer()
                            if !viewModel.remoteText.isEmpty {
                                Text("\(viewModel.remoteText.count) chars")
                                    .font(.caption2)
                                    .foregroundStyle(.secondary)
                            }
                        }
                        Text(viewModel.remoteText.isEmpty ? "Copy text on Linux — it appears here live." : viewModel.remoteText)
                            .font(.subheadline)
                            .foregroundStyle(viewModel.remoteText.isEmpty ? .secondary : .primary)
                            .lineLimit(3)
                            .multilineTextAlignment(.leading)
                            .frame(maxWidth: .infinity, alignment: .leading)
                    }
                    .padding(12)
                    .frame(maxWidth: .infinity, minHeight: 84, alignment: .topLeading)
                    .background(Color(UIColor.secondarySystemBackground))
                    .clipShape(RoundedRectangle(cornerRadius: 12))
                }
                .buttonStyle(.plain)
                .disabled(viewModel.remoteText.isEmpty)
                .padding(.horizontal, 10)

                // Send iPhone clipboard -> Linux button
                Button {
                    Task { await viewModel.sendLocalClipboardNow() }
                } label: {
                    Label("Send iPhone Clipboard → Linux", systemImage: "arrow.up.circle.fill")
                        .font(.subheadline.weight(.semibold))
                        .frame(maxWidth: .infinity)
                        .padding(.vertical, 10)
                        .background(Color.blue)
                        .foregroundStyle(.white)
                        .clipShape(RoundedRectangle(cornerRadius: 10))
                }
                .buttonStyle(.plain)
                .disabled(viewModel.isBusy)
                .padding(.horizontal, 10)
            }

            Spacer(minLength: 0)

            // Bottom utility key row
            HStack(spacing: 8) {
                if showGlobeKey {
                    keyButton(systemImage: "globe", width: 46, action: onNextKeyboard)
                }
                Button(action: onInsertSpace) {
                    Text("space")
                        .font(.subheadline)
                        .frame(maxWidth: .infinity, minHeight: 38)
                        .background(Color(UIColor.tertiarySystemBackground))
                        .clipShape(RoundedRectangle(cornerRadius: 8))
                }
                .buttonStyle(.plain)

                keyButton(systemImage: "delete.left", width: 50, action: onDeleteBackward)
                keyButton(systemImage: "return", width: 58, action: onInsertNewline)
            }
            .padding(.horizontal, 10)
            .padding(.bottom, 8)
        }
        .background(Color(UIColor.systemGroupedBackground))
    }

    private func keyButton(systemImage: String, width: CGFloat, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            Image(systemName: systemImage)
                .font(.subheadline.weight(.medium))
                .frame(width: width, height: 38)
                .background(Color(UIColor.tertiarySystemBackground))
                .clipShape(RoundedRectangle(cornerRadius: 8))
        }
        .buttonStyle(.plain)
    }
}
