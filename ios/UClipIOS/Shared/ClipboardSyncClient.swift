import Foundation
import UIKit

struct RemoteTextClipboard: Decodable, Equatable {
    let hasText: Bool
    let text: String?
    let hash: String?
    let origin: String?
    let device: String?
    let timestamp: Int64?

    enum CodingKeys: String, CodingKey {
        case hasText = "has_text"
        case text
        case hash
        case origin
        case device
        case timestamp
    }
}

enum SyncError: LocalizedError {
    case invalidURL
    case httpStatus(Int)
    case emptyClipboard

    var errorDescription: String? {
        switch self {
        case .invalidURL: return "Invalid Linux peer URL"
        case .httpStatus(let code): return "Peer returned HTTP \(code)"
        case .emptyClipboard: return "Clipboard is empty"
        }
    }
}

/// Direct text-only clipboard sync client talking straight from iOS to Linux over Tailscale (no Mac bridge needed).
struct ClipboardSyncClient {
    let baseURLString: String
    let bearerToken: String

    static func fromSettings(_ settings: SharedSettings = .shared) -> ClipboardSyncClient {
        ClipboardSyncClient(baseURLString: settings.peerURL, bearerToken: settings.authToken)
    }

    private func makeURL(_ path: String) throws -> URL {
        let trimmed = baseURLString
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .trimmingCharacters(in: CharacterSet(charactersIn: "/"))
        guard let url = URL(string: trimmed + path) else {
            throw SyncError.invalidURL
        }
        return url
    }

    private func authorizedRequest(path: String, method: String = "GET", timeout: TimeInterval = 6) throws -> URLRequest {
        var req = URLRequest(url: try makeURL(path))
        req.httpMethod = method
        req.timeoutInterval = timeout
        if !bearerToken.isEmpty {
            req.setValue("Bearer \(bearerToken)", forHTTPHeaderField: "Authorization")
        }
        return req
    }

    /// Fetches the current text clipboard directly from the Linux peer.
    func fetchLatestText() async throws -> RemoteTextClipboard {
        let req = try authorizedRequest(path: "/v1/ios/latest.json", method: "GET", timeout: 5)
        let (data, response) = try await URLSession.shared.data(for: req)
        guard let http = response as? HTTPURLResponse, (200..<300).contains(http.statusCode) else {
            let code = (response as? HTTPURLResponse)?.statusCode ?? -1
            throw SyncError.httpStatus(code)
        }
        return try JSONDecoder().decode(RemoteTextClipboard.self, from: data)
    }

    /// Pushes plain UTF-8 text directly to Linux (and any other peers connected to it).
    func pushText(_ text: String, origin: String = UIDevice.current.name) async throws {
        guard !text.isEmpty, let body = text.data(using: .utf8) else {
            throw SyncError.emptyClipboard
        }
        var req = try authorizedRequest(path: "/v1/ios/push", method: "POST", timeout: 6)
        req.setValue("text/plain;charset=utf-8", forHTTPHeaderField: "Content-Type")
        req.setValue(origin, forHTTPHeaderField: "X-Uclip-Origin")
        req.httpBody = body

        let (_, response) = try await URLSession.shared.data(for: req)
        guard let http = response as? HTTPURLResponse, (200..<300).contains(http.statusCode) else {
            let code = (response as? HTTPURLResponse)?.statusCode ?? -1
            throw SyncError.httpStatus(code)
        }
    }

    /// Opens a live SSE stream (/v1/ios/stream) so UClipKeyboard updates immediately when you copy on Linux.
    func streamUpdates() -> AsyncThrowingStream<RemoteTextClipboard, Error> {
        AsyncThrowingStream { continuation in
            let task = Task {
                do {
                    var req = try authorizedRequest(path: "/v1/ios/stream", method: "GET", timeout: 300)
                    req.setValue("text/event-stream", forHTTPHeaderField: "Accept")
                    let (bytes, response) = try await URLSession.shared.bytes(for: req)
                    guard let http = response as? HTTPURLResponse, (200..<300).contains(http.statusCode) else {
                        let code = (response as? HTTPURLResponse)?.statusCode ?? -1
                        throw SyncError.httpStatus(code)
                    }
                    let decoder = JSONDecoder()
                    for try await line in bytes.lines {
                        if Task.isCancelled { break }
                        guard line.hasPrefix("data:") else { continue }
                        let jsonStr = line.dropFirst(5).trimmingCharacters(in: .whitespaces)
                        guard let data = jsonStr.data(using: .utf8),
                              let clip = try? decoder.decode(RemoteTextClipboard.self, from: data) else {
                            continue
                        }
                        continuation.yield(clip)
                    }
                    continuation.finish()
                } catch {
                    if !Task.isCancelled {
                        continuation.finish(throwing: error)
                    } else {
                        continuation.finish()
                    }
                }
            }
            continuation.onTermination = { _ in
                task.cancel()
            }
        }
    }
}
