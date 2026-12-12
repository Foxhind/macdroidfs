import AppKit
import Foundation
import Network
import Observation

/// Triggers macOS Local Network authorization from the main app bundle using
/// Network.framework and monitors whether access was granted or denied.
@MainActor
@Observable
final class LocalNetworkMonitor {
    enum Status: Equatable {
        case checking
        case allowed
        case denied
    }

    private enum BrowserEvent: Sendable {
        case ready
        case waitingDenied
        case failedDenied
        case other
    }

    private(set) var status: Status = .checking

    @ObservationIgnored private var browser: NWBrowser?
    @ObservationIgnored private var denyTask: Task<Void, Never>?
    @ObservationIgnored private var generation: UInt64 = 0
    @ObservationIgnored private let queue = DispatchQueue(label: "io.github.foxhind.MacDroidFS.local-network")

    func start() {
        guard browser == nil else { return }
        let gen = generation
        let browser = NWBrowser(
            for: .bonjour(type: "_adb-tls-connect._tcp", domain: nil),
            using: NWParameters()
        )
        browser.stateUpdateHandler = { [weak self] state in
            let event = Self.classify(state)
            Task { @MainActor [weak self] in
                self?.handle(event, generation: gen)
            }
        }
        browser.start(queue: queue)
        self.browser = browser
    }

    func refresh() {
        guard status != .allowed else { return }
        stop()
        generation &+= 1
        status = .checking
        start()
    }

    func stop() {
        denyTask?.cancel()
        denyTask = nil
        browser?.cancel()
        browser = nil
    }

    func openSystemSettings() {
        guard let url = URL(string: "x-apple.systempreferences:com.apple.preference.security?Privacy_LocalNetwork") else {
            return
        }
        NSWorkspace.shared.open(url)
    }

    private nonisolated static func classify(_ state: NWBrowser.State) -> BrowserEvent {
        switch state {
        case .ready:
            return .ready
        case .waiting(let error) where isPolicyDenied(error):
            return .waitingDenied
        case .failed(let error) where isPolicyDenied(error):
            return .failedDenied
        default:
            return .other
        }
    }

    private nonisolated static func isPolicyDenied(_ error: NWError) -> Bool {
        switch error {
        case .dns(let code):
            return code == -65570 // kDNSServiceErr_PolicyDenied
        case .posix(let code):
            return code == .EPERM
        default:
            return false
        }
    }

    private func handle(_ event: BrowserEvent, generation gen: UInt64) {
        guard gen == generation else { return }
        switch event {
        case .ready:
            denyTask?.cancel()
            denyTask = nil
            status = .allowed
        case .failedDenied:
            denyTask?.cancel()
            denyTask = nil
            status = .denied
        case .waitingDenied:
            guard status != .denied, denyTask == nil else { return }
            denyTask = Task { [weak self] in
                try? await Task.sleep(for: .seconds(2))
                guard !Task.isCancelled else { return }
                self?.markDenied(generation: gen)
            }
        case .other:
            break
        }
    }

    private func markDenied(generation gen: UInt64) {
        guard gen == generation, status != .allowed else { return }
        status = .denied
        denyTask = nil
    }
}
