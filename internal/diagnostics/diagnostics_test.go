package diagnostics

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"bridge/internal/posture"
	"bridge/internal/protocol"
	"bridge/internal/streams"
)

type fake struct {
	mu                  sync.Mutex
	inventory, personal bool
	kinds               []protocol.PostureKind
	service             string
	sawPersonal         bool
	block               chan struct{}
	started             chan struct{}
}

func newFake() *fake { return &fake{inventory: true} }

func (f *fake) runner() *Runner {
	return New(Env{
		Gate: func() (bool, bool) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.inventory, f.personal
		},
		Health: func(context.Context) protocol.AgentHealth {
			if f.block != nil {
				f.started <- struct{}{}
				<-f.block
			}
			return protocol.AgentHealth{Version: "1.2.3"}
		},
		CollectInventory: func(context.Context) (protocol.InventoryCollected, error) {
			return protocol.InventoryCollected{Sent: true, Hash: "abc"}, nil
		},
		CollectPosture: func(_ context.Context, kinds []protocol.PostureKind) []protocol.PostureCollectedKind {
			f.kinds = kinds
			return nil
		},
		ReadUpdates: func(context.Context) (any, error) { return nil, posture.ErrUnavailable },
		Processes: func(_ context.Context, personal bool) (*protocol.ProcessSnapshot, error) {
			f.sawPersonal = personal
			return &protocol.ProcessSnapshot{}, nil
		},
		Service: func(ctx context.Context, name string) (*protocol.ServiceStatus, error) {
			f.service = name
			if name == "slow" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &protocol.ServiceStatus{Name: name}, nil
		},
	})
}

func run(t *testing.T, r *Runner, name string, params string) protocol.DiagnosticAnswer {
	t.Helper()
	msg := map[string]any{"name": name}
	if params != "" {
		msg["params"] = json.RawMessage(params)
	}
	data, _ := json.Marshal(msg)
	return r.Handle(context.Background(), data).(protocol.DiagnosticAnswer)
}

func TestUnknownName(t *testing.T) {
	r := newFake().runner()
	if a := run(t, r, "disk.wipe", ""); a.OK || a.Code != protocol.CodeDiagnosticUnknown {
		t.Fatalf("%+v", a)
	}
	if a := r.Handle(context.Background(), json.RawMessage(`"agent.health"`)).(protocol.DiagnosticAnswer); a.OK || a.Code != streams.CodeInvalid {
		t.Fatalf("unreadable: %+v", a)
	}
}

func TestParams(t *testing.T) {
	f := newFake()
	r := f.runner()
	for _, tc := range []struct {
		name, params string
		ok           bool
	}{
		{protocol.DiagnosticServiceStatus, `{"name":"nginx.service"}`, true},
		{protocol.DiagnosticServiceStatus, `{"name":"  Spooler  "}`, true},
		{protocol.DiagnosticServiceStatus, `{"name":"-H"}`, true},
		{protocol.DiagnosticServiceStatus, `{"name":"Δίκτυο"}`, true},
		{protocol.DiagnosticServiceStatus, ``, false},
		{protocol.DiagnosticServiceStatus, `{}`, false},
		{protocol.DiagnosticServiceStatus, `{"name":"   "}`, false},
		{protocol.DiagnosticServiceStatus, `{"name":"a\nb"}`, false},
		{protocol.DiagnosticServiceStatus, `{"name":"a\u0000b"}`, false},
		{protocol.DiagnosticServiceStatus, `{"name":"a\u007fb"}`, false},
		{protocol.DiagnosticServiceStatus, `{"name":"` + strings.Repeat("a", 256) + `"}`, false},
		{protocol.DiagnosticServiceStatus, `{"name":"` + strings.Repeat("ά", 255) + `"}`, true},
		{protocol.DiagnosticServiceStatus, `{"name":7}`, false},
		{protocol.DiagnosticPostureCollect, ``, true},
		{protocol.DiagnosticPostureCollect, `{}`, true},
		{protocol.DiagnosticPostureCollect, `null`, true},
		{protocol.DiagnosticPostureCollect, `{"kinds":["updates","firewall"]}`, true},
		{protocol.DiagnosticPostureCollect, `{"kinds":["updates","cookies"]}`, false},
		{protocol.DiagnosticPostureCollect, `{"kinds":"updates"}`, false},
		{protocol.DiagnosticAgentHealth, `{"anything":1}`, true},
	} {
		a := run(t, r, tc.name, tc.params)
		if a.OK != tc.ok || (!tc.ok && a.Code != streams.CodeInvalid) {
			t.Errorf("%s %s: %+v", tc.name, tc.params, a)
		}
	}
	run(t, r, protocol.DiagnosticServiceStatus, `{"name":"  Spooler  "}`)
	if f.service != "Spooler" {
		t.Errorf("name %q, want it trimmed", f.service)
	}
	run(t, r, protocol.DiagnosticPostureCollect, `{"kinds":["updates","firewall","updates"]}`)
	if len(f.kinds) != 2 || f.kinds[0] != protocol.PostureUpdates || f.kinds[1] != protocol.PostureFirewall {
		t.Errorf("kinds %v", f.kinds)
	}
}

func TestGate(t *testing.T) {
	f := newFake()
	f.inventory = false
	r := f.runner()
	if a := run(t, r, protocol.DiagnosticAgentHealth, ""); !a.OK {
		t.Fatalf("health with the inventory off: %+v", a)
	}
	for _, name := range []string{protocol.DiagnosticInventoryCollect, protocol.DiagnosticPostureCollect, protocol.DiagnosticProcessSnapshot, protocol.DiagnosticUpdatesCheck} {
		if a := run(t, r, name, ""); a.OK || a.Code != streams.CodeFeatureOff {
			t.Errorf("%s: %+v", name, a)
		}
	}
	if a := run(t, r, protocol.DiagnosticServiceStatus, `{"name":"sshd"}`); a.OK || a.Code != streams.CodeFeatureOff {
		t.Errorf("service.status: %+v", a)
	}

	f.inventory = true
	run(t, r, protocol.DiagnosticProcessSnapshot, "")
	if f.sawPersonal {
		t.Error("users asked for without inventory_personal")
	}
	f.personal = true
	run(t, r, protocol.DiagnosticProcessSnapshot, "")
	if !f.sawPersonal {
		t.Error("users not asked for with inventory_personal")
	}
}

func TestResults(t *testing.T) {
	r := newFake().runner()
	a := run(t, r, protocol.DiagnosticInventoryCollect, "")
	if got, ok := a.Result.(protocol.InventoryCollected); !a.OK || !ok || !got.Sent || got.Hash != "abc" {
		t.Fatalf("inventory.collect: %+v", a)
	}
	if a := run(t, r, protocol.DiagnosticUpdatesCheck, ""); a.OK || a.Code != streams.CodeUnavailable {
		t.Fatalf("updates.check unavailable: %+v", a)
	}
	data, _ := json.Marshal(run(t, r, protocol.DiagnosticAgentHealth, ""))
	if !strings.Contains(string(data), `"ok":true`) || !strings.Contains(string(data), `"version":"1.2.3"`) {
		t.Fatalf("health on the wire: %s", data)
	}
}

func TestTimeout(t *testing.T) {
	r := newFake().runner()
	var asked []time.Duration
	r.timeout = func(d time.Duration) time.Duration {
		asked = append(asked, d)
		return 50 * time.Millisecond
	}
	start := time.Now()
	a := run(t, r, protocol.DiagnosticServiceStatus, `{"name":"slow"}`)
	if a.OK || a.Code != streams.CodeTimeout {
		t.Fatalf("%+v", a)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("took %s", took)
	}
	run(t, r, protocol.DiagnosticUpdatesCheck, "")
	if len(asked) != 2 || asked[0] != protocol.DiagnosticTimeout || asked[1] != protocol.UpdatesCheckTimeout {
		t.Fatalf("timeouts %v", asked)
	}
}

func TestLimit(t *testing.T) {
	f := newFake()
	f.block, f.started = make(chan struct{}), make(chan struct{}, protocol.DiagnosticsAtOnce)
	r := f.runner()
	var wg sync.WaitGroup
	answers := make([]protocol.DiagnosticAnswer, protocol.DiagnosticsAtOnce)
	for i := range protocol.DiagnosticsAtOnce {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i] = run(t, r, protocol.DiagnosticAgentHealth, "")
		}()
	}
	for range protocol.DiagnosticsAtOnce {
		<-f.started
	}
	if a := run(t, r, protocol.DiagnosticInventoryCollect, ""); a.OK || a.Code != streams.CodeLimit {
		t.Fatalf("one too many: %+v", a)
	}
	close(f.block)
	wg.Wait()
	for _, a := range answers {
		if !a.OK {
			t.Fatalf("%+v", a)
		}
	}
	f.block = nil
	if a := run(t, r, protocol.DiagnosticInventoryCollect, ""); !a.OK {
		t.Fatalf("after the others ended: %+v", a)
	}
}
