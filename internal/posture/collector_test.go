package posture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"bridge/internal/protocol"
)

type fakeSwitches struct {
	mu           sync.Mutex
	on, personal bool
}

func (f *fakeSwitches) gate() (bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.on, f.personal
}

func (f *fakeSwitches) set(on, personal bool) {
	f.mu.Lock()
	f.on, f.personal = on, personal
	f.mu.Unlock()
}

type fakeSocket struct {
	mu   sync.Mutex
	down bool
	got  []protocol.Posture
}

func (s *fakeSocket) emit(p protocol.Posture, _ bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return errors.New("not connected")
	}
	s.got = append(s.got, p)
	return nil
}

func (s *fakeSocket) take() []protocol.Posture {
	s.mu.Lock()
	defer s.mu.Unlock()
	got := s.got
	s.got = nil
	return got
}

func kinds(got []protocol.Posture) []protocol.PostureKind {
	var out []protocol.PostureKind
	for _, p := range got {
		out = append(out, p.Kind)
	}
	return out
}

func testCollector(on, personal bool, k map[protocol.PostureKind]CollectFunc) (*Collector, *fakeSwitches, *fakeSocket) {
	sw := &fakeSwitches{on: on, personal: personal}
	sock := &fakeSocket{}
	return newCollector(sw.gate, sock.emit, k), sw, sock
}

func TestSendsOnlyWhatChanged(t *testing.T) {
	version := "1"
	c, _, sock := testCollector(true, false, map[protocol.PostureKind]CollectFunc{
		protocol.PostureFirewall: func(context.Context, bool) (any, error) {
			return &Firewall{Enabled: true, Product: "nftables" + version}, nil
		},
	})
	ctx := context.Background()
	c.collect(ctx, protocol.PostureFirewall)
	c.collect(ctx, protocol.PostureFirewall)
	got := sock.take()
	if len(got) != 1 {
		t.Fatalf("sent %d, want 1", len(got))
	}
	p := got[0]
	var fw Firewall
	if err := json.Unmarshal(p.Data, &fw); err != nil || fw.Product != "nftables1" || p.Kind != protocol.PostureFirewall || len(p.Hash) != 64 || p.CollectedAt.IsZero() {
		t.Fatalf("posture %+v %v", p, err)
	}
	version = "2"
	c.collect(ctx, protocol.PostureFirewall)
	if got := sock.take(); len(got) != 1 || got[0].Hash == p.Hash {
		t.Fatalf("a change wasn't sent: %+v", got)
	}

	// Reconnecting sends the latest again, even unchanged.
	c.Connected()
	if got := sock.take(); len(got) != 1 {
		t.Fatalf("reconnect sent %d", len(got))
	}
}

func TestKeptUntilTheSocketIsBack(t *testing.T) {
	c, _, sock := testCollector(true, false, map[protocol.PostureKind]CollectFunc{
		protocol.PostureSecurity: func(context.Context, bool) (any, error) { return &Security{Antivirus: []Antivirus{}}, nil },
	})
	sock.down = true
	c.collect(context.Background(), protocol.PostureSecurity)
	sock.down = false
	c.collect(context.Background(), protocol.PostureSecurity)
	if got := sock.take(); len(got) != 1 {
		t.Fatalf("an unsent posture wasn't sent once it could: %d", len(got))
	}
}

func TestGate(t *testing.T) {
	var calls []protocol.PostureKind
	var personalSeen []bool
	collect := func(kind protocol.PostureKind) CollectFunc {
		return func(_ context.Context, personal bool) (any, error) {
			calls = append(calls, kind)
			personalSeen = append(personalSeen, personal)
			if kind == protocol.PostureAccounts {
				return &Accounts{Accounts: []Account{{Name: "alice"}}}, nil
			}
			return &Processes{Total: 1, Processes: []Process{{PID: 1, Name: "init", User: "root"}}}, nil
		}
	}
	c, sw, sock := testCollector(false, true, map[protocol.PostureKind]CollectFunc{
		protocol.PostureProcesses: collect(protocol.PostureProcesses),
		protocol.PostureAccounts:  collect(protocol.PostureAccounts),
	})
	ctx := context.Background()

	c.collect(ctx, protocol.PostureProcesses)
	if len(calls) != 0 || len(sock.take()) != 0 {
		t.Fatal("collected with the inventory off")
	}

	sw.set(true, false)
	c.Changed()
	c.collect(ctx, protocol.PostureAccounts)
	if len(calls) != 0 {
		t.Fatal("accounts collected without inventory_personal")
	}
	c.collect(ctx, protocol.PostureProcesses)
	got := sock.take()
	if len(got) != 1 || strings.Contains(string(got[0].Data), "root") || personalSeen[0] {
		t.Fatalf("processes without inventory_personal: %s (personal %v)", got[0].Data, personalSeen)
	}

	sw.set(true, true)
	c.Changed()
	c.collect(ctx, protocol.PostureProcesses)
	c.collect(ctx, protocol.PostureAccounts)
	got = sock.take()
	if len(got) != 2 || !strings.Contains(string(got[0].Data), `"user":"root"`) || got[1].Kind != protocol.PostureAccounts {
		t.Fatalf("with inventory_personal: %v", kinds(got))
	}

	// Personal off: what named people isn't sent again, not even on reconnect.
	sw.set(true, false)
	c.Changed()
	c.Connected()
	if got := sock.take(); len(got) != 0 {
		t.Fatalf("sent after inventory_personal went off: %v", kinds(got))
	}
	c.collect(ctx, protocol.PostureProcesses)
	c.collect(ctx, protocol.PostureAccounts)
	got = sock.take()
	if len(got) != 1 || got[0].Kind != protocol.PostureProcesses || strings.Contains(string(got[0].Data), "root") {
		t.Fatalf("after inventory_personal went off: %v", kinds(got))
	}

	// Inventory off: nothing kept, nothing sent.
	sw.set(false, false)
	c.Changed()
	c.Connected()
	if got := sock.take(); len(got) != 0 {
		t.Fatalf("sent with the inventory off: %v", kinds(got))
	}
}

func TestPersonalOffWhileCollecting(t *testing.T) {
	var c *Collector
	var sw *fakeSwitches
	c, sw, sock := testCollector(true, true, map[protocol.PostureKind]CollectFunc{
		protocol.PostureAccounts: func(context.Context, bool) (any, error) {
			sw.set(true, false)
			return &Accounts{Accounts: []Account{{Name: "alice"}}}, nil
		},
	})
	c.collect(context.Background(), protocol.PostureAccounts)
	if got := sock.take(); len(got) != 0 {
		t.Fatal("accounts sent after inventory_personal went off during their collection")
	}
}

func TestTruncation(t *testing.T) {
	var list []Package
	for i := range 20000 {
		list = append(list, Package{Name: fmt.Sprintf("package-with-a-long-name-%06d", i), Version: "1.2.3-4ubuntu5.6", Source: "dpkg"})
	}
	c, _, sock := testCollector(true, false, map[protocol.PostureKind]CollectFunc{
		protocol.PostureSoftware: func(context.Context, bool) (any, error) { return &Software{Software: list}, nil },
		protocol.PostureSensors: func(context.Context, bool) (any, error) {
			return &Sensors{Sensors: []Sensor{{Name: strings.Repeat("x", MaxData), Kind: "fan"}}}, nil
		},
	})
	c.collect(context.Background(), protocol.PostureSoftware)
	c.collect(context.Background(), protocol.PostureSensors)
	got := sock.take()
	if len(got) != 1 {
		t.Fatalf("sent %v", kinds(got))
	}
	if len(got[0].Data) > MaxData {
		t.Fatalf("%d bytes", len(got[0].Data))
	}
	var sw Software
	if err := json.Unmarshal(got[0].Data, &sw); err != nil || !sw.Truncated || len(sw.Software) == 0 || len(sw.Software) >= len(list) {
		t.Fatalf("truncated %v, %d kept, %v", sw.Truncated, len(sw.Software), err)
	}
	sw.Software = append(sw.Software, list[len(sw.Software)])
	if b, _ := json.Marshal(sw); len(b) <= MaxData {
		t.Fatal("cut more than it had to")
	}
}

func TestUnavailableIsNotSent(t *testing.T) {
	c, _, sock := testCollector(true, true, map[protocol.PostureKind]CollectFunc{
		protocol.PostureDisks: func(context.Context, bool) (any, error) { return nil, ErrUnavailable },
	})
	c.collect(context.Background(), protocol.PostureDisks)
	if got := sock.take(); len(got) != 0 {
		t.Fatal("sent an unavailable kind")
	}
}

func TestRunStaggersAFirstRound(t *testing.T) {
	var mu sync.Mutex
	var order []protocol.PostureKind
	k := map[protocol.PostureKind]CollectFunc{}
	for _, cd := range cadences {
		k[cd.kind] = func(context.Context, bool) (any, error) {
			mu.Lock()
			order = append(order, cd.kind)
			mu.Unlock()
			return &Sensors{Sensors: []Sensor{}}, nil
		}
	}
	c, _, sock := testCollector(true, true, k)
	c.first, c.gap = 10*time.Millisecond, 5*time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go c.Run(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(order)
		mu.Unlock()
		if n == len(cadences) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	mu.Lock()
	defer mu.Unlock()
	if len(order) != len(cadences) {
		t.Fatalf("collected %v", order)
	}
	for i, cd := range cadences {
		if order[i] != cd.kind {
			t.Fatalf("order %v", order)
		}
	}
	if got := sock.take(); len(got) != len(cadences) {
		t.Fatalf("sent %d", len(got))
	}
}
