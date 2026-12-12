import ServiceManagement
import SwiftUI

/// The Settings window (⌘,).
struct SettingsView: View {
    @Environment(AppSettings.self) private var settings
    @Environment(LocalNetworkMonitor.self) private var localNetwork

    var body: some View {
        @Bindable var settings = settings
        Form {
            Section {
                Toggle("Launch at login", isOn: $settings.launchAtLogin)
                if settings.launchAtLoginStatus == .requiresApproval {
                    HStack {
                        Text("Allow MacDroidFS in System Settings to finish turning this on.")
                            .font(.callout)
                            .foregroundStyle(.secondary)
                        Button("Open Login Items") { SMAppService.openSystemSettingsLoginItems() }
                    }
                }
                if let error = settings.launchAtLoginError {
                    Text(error)
                        .font(.callout)
                        .foregroundStyle(.red)
                }
            }
            Section {
                Toggle("Show icon in menu bar", isOn: $settings.showMenuBarIcon)
                Toggle("Show icon in Dock", isOn: Binding(
                    get: { settings.dockIconVisible },
                    set: { settings.showDockIcon = $0 }
                ))
                .disabled(!settings.canHideDockIcon)
            } footer: {
                if !settings.canHideDockIcon {
                    Text("The Dock icon can be hidden only while the menu bar icon is shown.")
                        .font(.callout)
                        .foregroundStyle(.secondary)
                }
            }
            Section {
                LabeledContent("Local network access") {
                    switch localNetwork.status {
                    case .allowed:
                        Text("Allowed")
                            .foregroundStyle(.green)
                    case .denied:
                        Text("Not Allowed")
                            .foregroundStyle(.orange)
                    case .checking:
                        Text("Checking…")
                            .foregroundStyle(.secondary)
                    }
                }
                if localNetwork.status == .denied {
                    HStack {
                        Text("Allow MacDroidFS in System Settings to discover ADB devices over Wi-Fi.")
                            .font(.callout)
                            .foregroundStyle(.secondary)
                        Spacer()
                        Button("Open Local Network Settings") { localNetwork.openSystemSettings() }
                    }
                }
            }
        }
        .formStyle(.grouped)
        .frame(width: 440)
        .fixedSize(horizontal: false, vertical: true)
        .onAppear {
            settings.refreshLaunchAtLogin()
            localNetwork.refresh()
        }
    }
}
