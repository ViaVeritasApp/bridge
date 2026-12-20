package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"bridge/internal/metrics"
	"bridge/internal/protocol"
	"bridge/internal/telemetry"
)

type fakeEvents struct {
	mu     sync.Mutex
	events []telemetry.Event
	notify chan struct{}
}

func newEvents(n int) *fakeEvents {
	f := &fakeEvents{notify: make(chan struct{}, 1)}
	for i := 0; i < n; i++ {
		f.events = append(f.events, telemetry.Event{ID: fmt.Sprintf("ev-%d", i), Kind: telemetry.Started})
	}
	return f
}

func (f *fakeEvents) Pending() []telemetry.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]telemetry.Event(nil), f.events...)
}

func (f *fakeEvents) Drop(ids []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	gone := map[string]bool{}
	for _, id := range ids {
		gone[id] = true
	}
	kept := f.events[:0]
	for _, ev := range f.events {
		if !gone[ev.ID] {
			kept = append(kept, ev)
		}
	}
	f.events = kept
}

func (f *fakeEvents) Notify() <-chan struct{} { return f.notify }

type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

func newBox(events Events) (*Outbox, *clock) {
	o := New(events)
	c := &clock{at: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	o.now = c.now
	return o, c
}

// sent is a report as it went.
type sent struct {
	protocol.Message
	raw string
}

// pump sends what may go now and answers what went.
func pump(t *testing.T, o *Outbox) []sent {
	t.Helper()
	var out []sent
	_, ok := o.pump(context.Background(), func(frame []byte) error {
		m, err := protocol.Decode(frame)
		if err != nil || m.Type != protocol.TypeReport {
			t.Fatalf("not a report: %s", frame)
		}
		if _, ok := protocol.ParseUUID(m.ID); !ok {
			t.Fatalf("report id %q", m.ID)
		}
		out = append(out, sent{m, string(frame)})
		return nil
	})
	if !ok {
		t.Fatal("pump stopped")
	}
	return out
}

func ack(o *Outbox, id, status string, afterMS int64) {
	data, _ := json.Marshal(protocol.ReportAck{Status: status, AfterMS: afterMS})
	o.Ack(id, data)
}

func kinds(reports []sent) string {
	var k []string
	for _, r := range reports {
		k = append(k, r.Kind)
	}
	return strings.Join(k, ",")
}

func posture(kind, hash string) protocol.Posture {
	return protocol.Posture{Kind: protocol.PostureKind(kind), Hash: hash, CollectedAt: time.Unix(0, 0).UTC(), Data: json.RawMessage(`{"enabled":true}`)}
}

func TestReportsGoInOrder(t *testing.T) {
	o, _ := newBox(newEvents(1))
	o.Sample(metrics.Sample{T: 1})
	_ = o.Posture(posture("firewall", "a"), false)
	_ = o.Inventory("h1", map[string]any{"host": map[string]string{"os": "linux"}}, false)
	_ = o.Posture(posture("disks", "b"), false)
	got := pump(t, o)
	if k := kinds(got); k != "events,inventory,posture,posture,metrics" {
		t.Fatalf("sent %s", k)
	}
	var inv struct {
		Hash      string         `json:"hash"`
		Inventory map[string]any `json:"inventory"`
	}
	if json.Unmarshal(got[1].Data, &inv) != nil || inv.Hash != "h1" || inv.Inventory["host"] == nil {
		t.Errorf("inventory report %s", got[1].Data)
	}
	var p protocol.Posture
	if json.Unmarshal(got[2].Data, &p) != nil || p.Kind != "firewall" || p.Hash != "a" {
		t.Errorf("posture report %s", got[2].Data)
	}
	if again := pump(t, o); len(again) != 0 {
		t.Errorf("sent again before any ack: %s", kinds(again))
	}
}

// The reports have the shape of frames.json's examples.
func TestReportsMatchTheProtocolExamples(t *testing.T) {
	b, err := os.ReadFile("../protocol/testdata/frames.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Text []struct {
			Name  string          `json:"name"`
			Frame json.RawMessage `json:"frame"`
		} `json:"text"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	examples := map[string]protocol.Message{}
	for _, fr := range f.Text {
		if strings.HasPrefix(fr.Name, "report_") && !strings.HasPrefix(fr.Name, "report_ack") {
			m, _ := protocol.Decode(fr.Frame)
			examples[m.Kind] = m
		}
	}
	events := newEvents(0)
	ex := examples[protocol.ReportEvents]
	var items struct {
		Items []telemetry.Event `json:"items"`
	}
	_ = json.Unmarshal(ex.Data, &items)
	events.events = items.Items
	o, _ := newBox(events)
	var inv struct {
		Hash      string `json:"hash"`
		Inventory any    `json:"inventory"`
	}
	_ = json.Unmarshal(examples[protocol.ReportInventory].Data, &inv)
	_ = o.Inventory(inv.Hash, inv.Inventory, false)
	var p protocol.Posture
	_ = json.Unmarshal(examples[protocol.ReportPosture].Data, &p)
	_ = o.Posture(p, false)
	var ms struct {
		Samples []metrics.Sample `json:"samples"`
	}
	_ = json.Unmarshal(examples[protocol.ReportMetrics].Data, &ms)
	for _, s := range ms.Samples {
		o.Sample(s)
	}
	got := pump(t, o)
	if len(got) != 4 {
		t.Fatalf("sent %s", kinds(got))
	}
	for _, r := range got {
		want := examples[r.Kind]
		var a, b any
		_ = json.Unmarshal(r.Data, &a)
		_ = json.Unmarshal(want.Data, &b)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%s data %s, want %s", r.Kind, r.Data, want.Data)
		}
		var keys map[string]json.RawMessage
		_ = json.Unmarshal([]byte(r.raw), &keys)
		if len(keys) != 4 || keys["type"] == nil || keys["id"] == nil || keys["kind"] == nil || keys["data"] == nil {
			t.Errorf("%s frame %s", r.Kind, r.raw)
		}
	}
}

func TestAtMostSixteenUnacked(t *testing.T) {
	o, _ := newBox(nil)
	for i := 0; i < 20; i++ {
		_ = o.Posture(posture(fmt.Sprint("k", i), "h"), false)
	}
	got := pump(t, o)
	if len(got) != MaxUnacked {
		t.Fatalf("sent %d, want %d", len(got), MaxUnacked)
	}
	ack(o, got[0].ID, protocol.StatusOK, 0)
	ack(o, got[1].ID, protocol.StatusDropped, 0)
	if more := pump(t, o); len(more) != 2 {
		t.Fatalf("after two acks, sent %d", len(more))
	}
}

func TestMetricsGoOldestFirstInBatches(t *testing.T) {
	o, _ := newBox(nil)
	for i := 0; i < 2*metrics.Batch+1; i++ {
		o.Sample(metrics.Sample{T: int64(i)})
	}
	got := pump(t, o)
	if len(got) != 3 {
		t.Fatalf("sent %d reports", len(got))
	}
	for i, want := range []int{metrics.Batch, metrics.Batch, 1} {
		var r struct {
			Samples []metrics.Sample `json:"samples"`
		}
		_ = json.Unmarshal(got[i].Data, &r)
		if len(r.Samples) != want || r.Samples[0].T != int64(i*metrics.Batch) {
			t.Fatalf("report %d has %d samples from %d", i, len(r.Samples), r.Samples[0].T)
		}
	}
	ack(o, got[0].ID, protocol.StatusOK, 0)
	if n := o.QueuedSamples(); n != metrics.Batch+1 {
		t.Errorf("%d samples wait, want %d", n, metrics.Batch+1)
	}
}

func TestAtMostFourMiBUnacked(t *testing.T) {
	o, _ := newBox(nil)
	big := strings.Repeat("x", 900<<10)
	for i := 0; i < 6; i++ {
		_ = o.Posture(protocol.Posture{Kind: protocol.PostureKind(fmt.Sprint("k", i)), Hash: fmt.Sprint(i), Data: json.RawMessage(`"` + big + `"`)}, false)
	}
	got := pump(t, o)
	if len(got) != 4 {
		t.Fatalf("sent %d reports of 900 KiB, want 4", len(got))
	}
	ack(o, got[0].ID, protocol.StatusOK, 0)
	if more := pump(t, o); len(more) != 1 {
		t.Fatalf("after an ack, sent %d", len(more))
	}
}

func TestEventsOneReportInFlightForgottenOnAck(t *testing.T) {
	events := newEvents(telemetry.Batch + 3)
	o, _ := newBox(events)
	got := pump(t, o)
	if len(got) != 1 || got[0].Kind != protocol.ReportEvents {
		t.Fatalf("sent %s", kinds(got))
	}
	var items struct {
		Items []telemetry.Event `json:"items"`
	}
	_ = json.Unmarshal(got[0].Data, &items)
	if len(items.Items) != telemetry.Batch {
		t.Fatalf("%d events in a report", len(items.Items))
	}
	if len(pump(t, o)) != 0 {
		t.Fatal("a second events report went before the first was acked")
	}
	data, _ := json.Marshal(protocol.ReportAck{Status: protocol.StatusOK, Answer: json.RawMessage(`{"stored":50}`)})
	o.Ack(got[0].ID, data)
	if left := len(events.Pending()); left != 3 {
		t.Fatalf("%d events left, want 3", left)
	}
	next := pump(t, o)
	if len(next) != 1 || next[0].ID == got[0].ID {
		t.Fatalf("the rest went as %s", kinds(next))
	}
	ack(o, next[0].ID, protocol.StatusDropped, 0)
	if left := len(events.Pending()); left != 0 {
		t.Fatalf("%d events left after a dropped ack", left)
	}
}

func TestAnEventTooLargeIsDropped(t *testing.T) {
	events := newEvents(2)
	events.events[0].Detail = map[string]any{"trace": strings.Repeat("y", protocol.MaxFrame)}
	o, _ := newBox(events)
	got := pump(t, o)
	if len(got) != 1 || !strings.Contains(string(got[0].Data), "ev-1") || strings.Contains(string(got[0].Data), "ev-0") {
		t.Fatalf("sent %v", got)
	}
}

func TestRetryWaitsAndSendsTheSameReport(t *testing.T) {
	o, c := newBox(nil)
	_ = o.Inventory("h1", map[string]any{}, false)
	first := pump(t, o)
	ack(o, first[0].ID, protocol.StatusRetry, 5000)
	if got := pump(t, o); len(got) != 0 {
		t.Fatal("sent again before after_ms")
	}
	c.add(5 * time.Second)
	again := pump(t, o)
	if len(again) != 1 || again[0].raw != first[0].raw {
		t.Fatalf("sent again %v, want the same frame", again)
	}
}

func TestRetryHoldsItsKind(t *testing.T) {
	o, c := newBox(nil)
	o.Sample(metrics.Sample{T: 1})
	first := pump(t, o)
	ack(o, first[0].ID, protocol.StatusRetry, 2000)
	o.Sample(metrics.Sample{T: 2})
	_ = o.Inventory("h", map[string]any{}, false)
	if got := pump(t, o); kinds(got) != "inventory" {
		t.Fatalf("while metrics waits, sent %s", kinds(got))
	}
	c.add(2 * time.Second)
	if got := pump(t, o); kinds(got) != "metrics,metrics" || got[0].ID != first[0].ID {
		t.Fatalf("after the wait, sent %s", kinds(got))
	}
}

func TestUnackedForAMinuteGoesAgain(t *testing.T) {
	o, c := newBox(nil)
	_ = o.Posture(posture("firewall", "a"), false)
	first := pump(t, o)
	c.add(59 * time.Second)
	if len(pump(t, o)) != 0 {
		t.Fatal("sent again within the minute")
	}
	c.add(time.Second)
	again := pump(t, o)
	if len(again) != 1 || again[0].raw != first[0].raw {
		t.Fatalf("after a minute, sent %v", again)
	}
}

func TestEachConnectionSendsWhatIsUnacked(t *testing.T) {
	o, _ := newBox(nil)
	_ = o.Inventory("h1", map[string]any{}, false)
	o.Sample(metrics.Sample{T: 1})
	frames := make(chan string, 16)
	send := func(f []byte) error { frames <- string(f); return nil }
	run := func() []string {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { o.Run(ctx, send); close(done) }()
		var got []string
		for len(got) < 2 {
			select {
			case f := <-frames:
				got = append(got, f)
			case <-time.After(2 * time.Second):
				t.Fatalf("only %d frames", len(got))
			}
		}
		cancel()
		<-done
		return got
	}
	first, second := run(), run()
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("the next connection sent\n%v\nwant\n%v", second, first)
	}
}

func TestTheNewestInventoryAndPostureTakeTheirPlace(t *testing.T) {
	o, _ := newBox(nil)
	_ = o.Inventory("h1", map[string]any{}, false)
	_ = o.Posture(posture("firewall", "a"), false)
	first := pump(t, o)
	_ = o.Inventory("h1", map[string]any{"same": "hash"}, false)
	_ = o.Posture(posture("firewall", "a"), false)
	if got := pump(t, o); len(got) != 0 {
		t.Fatalf("the same hashes went again: %s", kinds(got))
	}
	_ = o.Inventory("h2", map[string]any{}, false)
	_ = o.Posture(posture("firewall", "b"), false)
	got := pump(t, o)
	if kinds(got) != "inventory,posture" || got[0].ID == first[0].ID || got[1].ID == first[1].ID {
		t.Fatalf("newer ones went as %v", got)
	}
	// The ones they replaced still count until their acks come.
	o.mu.Lock()
	orphans := len(o.orphans)
	o.mu.Unlock()
	if orphans != 2 {
		t.Fatalf("%d replaced reports counted", orphans)
	}
	ack(o, first[0].ID, protocol.StatusOK, 0)
	ack(o, got[0].ID, protocol.StatusOK, 0)
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.orphans) != 1 || o.inventory != nil {
		t.Fatalf("orphans %d, inventory %v", len(o.orphans), o.inventory)
	}
}

func TestSwitchedOffNothingWaits(t *testing.T) {
	o, _ := newBox(nil)
	_ = o.Inventory("h1", map[string]any{"personal": true}, true)
	_ = o.Posture(posture("accounts", "a"), true)
	_ = o.Posture(posture("firewall", "b"), false)
	o.Sample(metrics.Sample{T: 1})
	o.DropInventory(true)
	o.DropMetrics()
	got := pump(t, o)
	if kinds(got) != "posture" {
		t.Fatalf("sent %s", kinds(got))
	}
	var p protocol.Posture
	_ = json.Unmarshal(got[0].Data, &p)
	if p.Kind != "firewall" {
		t.Fatalf("sent %s posture", p.Kind)
	}
	o.DropInventory(false)
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.posture) != 0 || o.queuedSamples() != 0 {
		t.Fatal("something still waits")
	}
}

func TestSamplesKeepTheNewest(t *testing.T) {
	o, _ := newBox(nil)
	for i := 0; i < metrics.Keep+10; i++ {
		o.Sample(metrics.Sample{T: int64(i)})
	}
	if n := o.QueuedSamples(); n != metrics.Keep {
		t.Fatalf("%d samples kept", n)
	}
	o.mu.Lock()
	oldest := o.samples[0].T
	o.mu.Unlock()
	if oldest != 10 {
		t.Fatalf("the oldest kept is %d", oldest)
	}
}

func TestTooLargeIsRefused(t *testing.T) {
	o, _ := newBox(nil)
	if err := o.Inventory("h", strings.Repeat("z", protocol.MaxFrame), false); err == nil {
		t.Fatal("a report over the frame limit was kept")
	}
}
