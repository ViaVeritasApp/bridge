package main

import (
	"context"
	"encoding/json"
	"errors"

	"bridge/internal/gateway"
	"bridge/internal/logx"
	"bridge/internal/protocol"
	"bridge/internal/terminal"
)

// registerSettings answers ViaVeritas asking to open one of the computer's
// settings for whoever is signed in at it.
func registerSettings() {
	gateway.Handle(protocol.EventSettings, func(_ context.Context, data json.RawMessage) any {
		var s protocol.Settings
		if err := json.Unmarshal(data, &s); err != nil || s.Pane != protocol.SettingsFullDiskAccess {
			return protocol.SettingsAnswer{Code: protocol.CodeSettingsUnknown, Message: "this computer has no such setting"}
		}
		if err := terminal.OpenFullDiskAccess(); err != nil {
			if errors.Is(err, terminal.ErrNoSuchSetting) {
				return protocol.SettingsAnswer{Code: protocol.CodeSettingsUnknown, Message: "this computer has no such setting"}
			}
			if errors.Is(err, terminal.ErrNobody) {
				return protocol.SettingsAnswer{Code: protocol.CodeSettingsNobody, Message: "nobody is signed in at this computer to see it"}
			}
			logx.Warn("settings", "Full Disk Access wasn't opened: %v", err)
			return protocol.SettingsAnswer{Code: protocol.CodeSettingsFailed, Message: "the computer didn't open it"}
		}
		logx.Info("settings", "opened Full Disk Access for ViaVeritas")
		return protocol.SettingsAnswer{OK: true}
	})
}
