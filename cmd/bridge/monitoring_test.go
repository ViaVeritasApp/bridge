package main

import (
	"testing"
	"time"

	"bridge/internal/config"
	"bridge/internal/inventory"
	"bridge/internal/metrics"
)

func TestMonitoringKeepsNothingItsSwitchesTurnedOff(t *testing.T) {
	config.SetInstallDir(t.TempDir())
	t.Cleanup(func() { config.SetInstallDir("") })
	cfg := config.Defaults()
	cfg.Features = map[config.Feature]bool{config.FeatureMetrics: true, config.FeatureInventory: true, config.FeatureInventoryPersonal: true}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	live := config.NewLive(cfg)
	m := newMonitoring(live)
	m.inv, m.invHash = &inventory.Inventory{Personal: &inventory.Personal{}}, "h1"
	m.buffer.Add(metrics.Sample{T: 1})

	cfg.Features = map[config.Feature]bool{config.FeatureMetrics: false, config.FeatureInventory: true, config.FeatureInventoryPersonal: false}
	time.Sleep(10 * time.Millisecond)
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	live.Reload()
	if m.buffer.Len() != 0 {
		t.Error("samples taken while metrics ran are still kept")
	}
	if m.inv != nil {
		t.Error("the inventory naming its users is still kept")
	}
	select {
	case <-m.recheck:
	default:
		t.Error("the inventory isn't collected again")
	}

	// Collected just before the switch went off, it isn't sent: it is collected again.
	m.inv, m.invHash = &inventory.Inventory{Personal: &inventory.Personal{}}, "h2"
	m.sendInventory()
	select {
	case <-m.recheck:
	default:
		t.Error("an inventory naming its users was let through")
	}
	m.buffer.Add(metrics.Sample{T: 2})
	m.flush()
	if m.buffer.Len() != 0 {
		t.Error("a sample waits to be sent while metrics is off")
	}
}
