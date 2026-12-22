package main

import (
	"context"
	"runtime"
	"time"

	"bridge/internal/config"
	"bridge/internal/diagnostics"
	"bridge/internal/gateway"
	"bridge/internal/protocol"
	"bridge/internal/selfupdate"
	"bridge/internal/telemetry"
	"bridge/internal/terminal"
)

// processStarted is close enough to when the process started: package
// variables are set before main runs.
var processStarted = time.Now().UTC()

// registerDiagnostics answers the diagnostics ViaVeritas asks for.
func registerDiagnostics(live *config.Live, m *monitoring, updater *selfupdate.Manager) {
	runner := diagnostics.New(diagnostics.Env{
		Gate: func() (bool, bool) {
			cfg := live.Get()
			return cfg.Effective(config.FeatureInventory), cfg.Effective(config.FeatureInventoryPersonal)
		},
		Health: func(context.Context) protocol.AgentHealth { return agentHealth(live.Get(), m, updater) },
		CollectInventory: func(ctx context.Context) (protocol.InventoryCollected, error) {
			hash := m.collectInventory(ctx, live.Get())
			if err := ctx.Err(); err != nil {
				return protocol.InventoryCollected{}, err
			}
			sent, err := m.sendInventory()
			return protocol.InventoryCollected{Sent: sent, Hash: hash}, err
		},
		CollectPosture: m.posture.CollectNow,
		ReadUpdates: func(ctx context.Context) (any, error) {
			return m.posture.Read(ctx, protocol.PostureUpdates)
		},
	})
	gateway.Handle(protocol.EventDiagnostic, runner.Handle)
}

func agentHealth(cfg config.Config, m *monitoring, updater *selfupdate.Manager) protocol.AgentHealth {
	h := protocol.AgentHealth{
		Version:    config.DefaultVersion,
		Protocol:   config.Protocol,
		OS:         runtime.GOOS,
		Arch:       config.ReleaseArch(),
		StartedAt:  processStarted,
		Reconnects: gateway.Reconnects(),
		RunAs:      string(terminal.RunsAs()),
		Features:   map[string]bool{},
		Queued:     protocol.HealthQueued{Metrics: m.reports.QueuedSamples(), Telemetry: len(telemetry.Default.Pending())},
	}
	if st := gateway.CurrentStatus(); st.Connected {
		if since, err := time.Parse(time.RFC3339, st.Since); err == nil {
			h.ConnectedSince = &since
		}
	}
	for _, f := range config.Features {
		h.Features[string(f)] = cfg.Effective(f)
	}
	if updater != nil {
		if st := updater.Status(); st.Phase != selfupdate.PhaseIdle {
			h.Update = &protocol.HealthUpdate{Phase: st.Phase, Version: st.To}
		}
	}
	return h
}
