package main

import (
	"context"
	"testing"
	"time"

	"bridge/internal/config"
	"bridge/internal/inventory"
	"bridge/internal/metrics"
	"bridge/internal/outbox"
	"bridge/internal/protocol"
)

// reported is what the outbox sends on a connection within a little while.
func reported(t *testing.T, box *outbox.Outbox) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var kinds []string
	box.Run(ctx, func(frame []byte) error {
		m, err := protocol.Decode(frame)
		if err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, m.Kind)
		return nil
	})
	return kinds
}

func TestMonitoringKeepsNothingItsSwitchesTurnedOff(t *testing.T) {
	config.SetInstallDir(t.TempDir())
	t.Cleanup(func() { config.SetInstallDir("") })
	cfg := config.Defaults()
	cfg.Features = map[config.Feature]bool{config.FeatureMetrics: true, config.FeatureInventory: true, config.FeatureInventoryPersonal: true}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	live := config.NewLive(cfg)
	box := outbox.New(nil)
	m := newMonitoring(live, box)
	m.inv, m.invHash = &inventory.Inventory{Personal: &inventory.Personal{}}, "h1"
	if sent, err := m.sendInventory(); !sent || err != nil {
		t.Fatalf("the inventory wasn't reported: %v", err)
	}
	box.Sample(metrics.Sample{T: 1})

	cfg.Features = map[config.Feature]bool{config.FeatureMetrics: false, config.FeatureInventory: true, config.FeatureInventoryPersonal: false}
	time.Sleep(10 * time.Millisecond)
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	live.Reload()
	if box.QueuedSamples() != 0 {
		t.Error("samples taken while metrics ran are still kept")
	}
	if m.inv != nil {
		t.Error("the inventory naming its users is still kept")
	}
	if got := reported(t, box); len(got) != 0 {
		t.Errorf("still reported after the switches went off: %v", got)
	}
	select {
	case <-m.recheck:
	default:
		t.Error("the inventory isn't collected again")
	}

	// Collected just before the switch went off, it isn't reported: it is collected again.
	m.inv, m.invHash = &inventory.Inventory{Personal: &inventory.Personal{}}, "h2"
	m.sendInventory()
	select {
	case <-m.recheck:
	default:
		t.Error("an inventory naming its users was let through")
	}
	if got := reported(t, box); len(got) != 0 {
		t.Errorf("reported %v", got)
	}
}
