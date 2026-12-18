package diagnostics

import (
	"context"
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"bridge/internal/protocol"
)

func TestSnapshot(t *testing.T) {
	if testing.Short() {
		t.Skip("reads every process on this computer")
	}
	ctx, cancel := context.WithTimeout(context.Background(), protocol.DiagnosticTimeout)
	defer cancel()
	start := time.Now()
	snap, err := Snapshot(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d processes in %s", snap.Total, time.Since(start))
	if snap.Total == 0 || len(snap.Processes) == 0 || len(snap.Processes) > protocol.SnapshotMaxProcesses {
		t.Fatalf("total %d, listed %d", snap.Total, len(snap.Processes))
	}
	if snap.Truncated != (snap.Total > protocol.SnapshotMaxProcesses) {
		t.Fatalf("truncated %v with %d", snap.Truncated, snap.Total)
	}
	var self *protocol.SnapshotProcess
	for i, p := range snap.Processes {
		if p.User != "" {
			t.Fatalf("a user without inventory_personal: %+v", p)
		}
		if p.Status == "" {
			t.Fatalf("no status: %+v", p)
		}
		if i > 0 {
			prev := snap.Processes[i-1]
			if prev.CPUPercent < p.CPUPercent || prev.CPUPercent == p.CPUPercent && prev.RSS < p.RSS {
				t.Fatalf("not the busiest first at %d: %+v then %+v", i, prev, p)
			}
		}
		if p.PID == int32(os.Getpid()) {
			self = &snap.Processes[i]
		}
	}
	if self == nil {
		t.Fatal("this process isn't listed")
	}
	if self.Name == "" || self.PPID != int32(os.Getppid()) || self.Threads < 1 || self.RSS == 0 || self.StartedAt == nil || self.Status == "unknown" && runtime.GOOS != "windows" {
		t.Fatalf("this process: %+v", *self)
	}
	data, _ := json.Marshal(snap)
	for _, field := range []string{`"pid"`, `"ppid"`, `"name"`, `"cpu_percent"`, `"rss"`, `"threads"`, `"started_at"`, `"status"`, `"total"`, `"truncated"`} {
		if !strings.Contains(string(data), field) {
			t.Fatalf("no %s in %s", field, data[:200])
		}
	}
	for _, field := range []string{`"cmdline"`, `"command"`, `"args"`} {
		if strings.Contains(string(data), field) {
			t.Fatalf("%s in the snapshot", field)
		}
	}

	snap, err = Snapshot(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range snap.Processes {
		if p.PID == int32(os.Getpid()) && p.User == "" {
			t.Fatalf("no user with inventory_personal: %+v", p)
		}
	}
}

func TestSnapshotEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Snapshot(ctx, false); err == nil {
		t.Fatal("a cancelled snapshot answered")
	}
}
