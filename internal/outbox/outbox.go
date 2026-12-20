// Package outbox keeps what the bridge reports to ViaVeritas (its events, its
// inventory, its posture and its metrics) until the gateway acks it, and
// sends it on each connection. Reports go in order (events, the inventory,
// posture, then metrics oldest first), at most MaxUnacked or MaxUnackedBytes
// of them unacked at once. A report's id is a UUIDv7 made when it is formed,
// and its id and body stay as they are until it is acked: `ok` and `dropped`
// forget it, `retry` sends it again after the wait the gateway gave, and one
// unacked for ResendAfter goes again, as does every unacked report on the next
// connection.
//
// What waits is what the bridge kept before: the events on disk
// (internal/telemetry), one report of them in flight; the newest inventory;
// the newest posture of each kind; and up to metrics.Keep samples, metrics.Batch
// a report.
package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"bridge/internal/logx"
	"bridge/internal/metrics"
	"bridge/internal/protocol"
	"bridge/internal/telemetry"
)

const (
	// MaxUnacked and MaxUnackedBytes bound the reports sent and not answered.
	MaxUnacked      = 16
	MaxUnackedBytes = 4 << 20
	// ResendAfter is how long a report waits for its ack before it goes again.
	ResendAfter = 60 * time.Second
	// retryAtLeast is the least wait after a retry that named none.
	retryAtLeast = time.Second
)

// ErrTooLarge is a report that can't fit in one frame, which is never sent.
var ErrTooLarge = errors.New("the report is over the gateway's frame limit")

// Events is where the events wait: telemetry.Default.
type Events interface {
	Pending() []telemetry.Event
	Drop(ids []string)
	Notify() <-chan struct{}
}

type report struct {
	id, kind string
	frame    []byte
	// size is its data's bytes, as the gateway counts them.
	size int
	// personal: it names people (inventory_personal).
	personal bool
	// posture is a posture report's kind; hash what its inventory or posture hashed to.
	posture string
	hash    string
	events  []string
	samples int
	// sentAt is when it went on this connection; zero while it waits.
	sentAt    time.Time
	notBefore time.Time
}

type orphan struct {
	size   int
	sentAt time.Time
}

// Outbox holds the reports. The zero value isn't usable: use New.
type Outbox struct {
	events Events
	now    func() time.Time

	mu        sync.Mutex
	pending   *report
	inventory *report
	posture   []*report
	metrics   []*report
	samples   []metrics.Sample
	// paused holds a kind back after a retry.
	paused map[string]time.Time
	// orphans were in flight when something newer took their place: they count
	// as unacked until their ack comes, the connection ends or ResendAfter passes.
	orphans map[string]orphan
	wake    chan struct{}
}

// New is an outbox reporting events.
func New(events Events) *Outbox {
	return &Outbox{events: events, now: time.Now, paused: map[string]time.Time{}, orphans: map[string]orphan{}, wake: make(chan struct{}, 1)}
}

func (o *Outbox) poke() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

// form makes a report of data, with a new id.
func (o *Outbox) form(kind string, data any) (*report, error) {
	raw, err := protocol.Marshal(data)
	if err != nil {
		return nil, err
	}
	id := protocol.NewUUIDv7(o.now()).String()
	frame, err := protocol.Encode(protocol.Message{Type: protocol.TypeReport, ID: id, Kind: kind, Data: raw})
	if err != nil {
		return nil, err
	}
	if len(frame) > protocol.MaxFrame {
		return nil, fmt.Errorf("%w (%d bytes)", ErrTooLarge, len(frame))
	}
	return &report{id: id, kind: kind, frame: frame, size: len(raw)}, nil
}

// retire stops waiting for r: one in flight still counts until it is answered. o.mu is held.
func (o *Outbox) retire(r *report) {
	if r != nil && !r.sentAt.IsZero() {
		o.orphans[r.id] = orphan{size: r.size, sentAt: r.sentAt}
	}
}

// Inventory keeps the newest inventory to report; the one already waiting
// stays as it is when it has the same hash.
func (o *Outbox) Inventory(hash string, inventory any, personal bool) error {
	o.mu.Lock()
	same := o.inventory != nil && o.inventory.hash == hash
	o.mu.Unlock()
	if same {
		return nil
	}
	r, err := o.form(protocol.ReportInventory, map[string]any{"hash": hash, "inventory": inventory})
	if err != nil {
		return err
	}
	r.hash, r.personal = hash, personal
	o.mu.Lock()
	o.retire(o.inventory)
	o.inventory = r
	o.mu.Unlock()
	o.poke()
	return nil
}

// Posture keeps the newest of a kind of posture to report; the one already
// waiting stays as it is when it has the same hash.
func (o *Outbox) Posture(p protocol.Posture, personal bool) error {
	kind := string(p.Kind)
	o.mu.Lock()
	for _, r := range o.posture {
		if r.posture == kind && r.hash == p.Hash {
			o.mu.Unlock()
			return nil
		}
	}
	o.mu.Unlock()
	r, err := o.form(protocol.ReportPosture, p)
	if err != nil {
		return err
	}
	r.posture, r.hash, r.personal = kind, p.Hash, personal
	o.mu.Lock()
	kept := o.posture[:0]
	for _, old := range o.posture {
		if old.posture == kind {
			o.retire(old)
			continue
		}
		kept = append(kept, old)
	}
	o.posture = append(kept, r)
	o.mu.Unlock()
	o.poke()
	return nil
}

// Sample keeps a metrics sample to report. Past metrics.Keep the oldest go
// first: samples not in a report yet, then reports not in flight.
func (o *Outbox) Sample(s metrics.Sample) {
	o.mu.Lock()
	o.samples = append(o.samples, s)
	for o.queuedSamples() > metrics.Keep {
		if len(o.samples) > 1 {
			o.samples = o.samples[1:]
			continue
		}
		i := 0
		for i < len(o.metrics) && !o.metrics[i].sentAt.IsZero() {
			i++
		}
		if i == len(o.metrics) {
			o.samples = o.samples[:0]
			break
		}
		o.metrics = append(o.metrics[:i], o.metrics[i+1:]...)
	}
	o.mu.Unlock()
	o.poke()
}

// queuedSamples counts the samples that wait, in reports or not. o.mu is held.
func (o *Outbox) queuedSamples() int {
	n := len(o.samples)
	for _, r := range o.metrics {
		n += r.samples
	}
	return n
}

// QueuedSamples is how many samples wait to be acked.
func (o *Outbox) QueuedSamples() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.queuedSamples()
}

// DropMetrics forgets every sample: metrics was switched off.
func (o *Outbox) DropMetrics() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.samples = nil
	for _, r := range o.metrics {
		o.retire(r)
	}
	o.metrics = nil
}

// DropInventory forgets the inventory and the posture waiting, or only what
// names people: the inventory, or inventory_personal, was switched off.
func (o *Outbox) DropInventory(personalOnly bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.inventory != nil && (!personalOnly || o.inventory.personal) {
		o.retire(o.inventory)
		o.inventory = nil
	}
	kept := o.posture[:0]
	for _, r := range o.posture {
		if !personalOnly || r.personal {
			o.retire(r)
			continue
		}
		kept = append(kept, r)
	}
	o.posture = kept
}

// Ack takes a report_ack.
func (o *Outbox) Ack(id string, data json.RawMessage) {
	var a protocol.ReportAck
	if json.Unmarshal(data, &a) != nil {
		return
	}
	var forget []string
	o.mu.Lock()
	if _, ok := o.orphans[id]; ok {
		delete(o.orphans, id)
		o.mu.Unlock()
		o.poke()
		return
	}
	r := o.find(id)
	if r == nil {
		o.mu.Unlock()
		return
	}
	switch a.Status {
	case protocol.StatusOK, protocol.StatusDropped:
		o.remove(r)
		forget = r.events
		if a.Status == protocol.StatusDropped {
			logx.Debug("outbox", "ViaVeritas didn't keep a %s report", r.kind)
		}
	case protocol.StatusRetry:
		wait := max(time.Duration(a.AfterMS)*time.Millisecond, retryAtLeast)
		at := o.now().Add(wait)
		r.sentAt, r.notBefore = time.Time{}, at
		if at.After(o.paused[r.kind]) {
			o.paused[r.kind] = at
		}
	default:
		o.mu.Unlock()
		return
	}
	o.mu.Unlock()
	if len(forget) > 0 && o.events != nil {
		o.events.Drop(forget)
	}
	o.poke()
}

// find is the report of id. o.mu is held.
func (o *Outbox) find(id string) *report {
	for _, r := range o.all() {
		if r.id == id {
			return r
		}
	}
	return nil
}

// all is every report, in the order they go. o.mu is held.
func (o *Outbox) all() []*report {
	var out []*report
	if o.pending != nil {
		out = append(out, o.pending)
	}
	if o.inventory != nil {
		out = append(out, o.inventory)
	}
	out = append(out, o.posture...)
	return append(out, o.metrics...)
}

// remove forgets r. o.mu is held.
func (o *Outbox) remove(r *report) {
	switch {
	case o.pending == r:
		o.pending = nil
	case o.inventory == r:
		o.inventory = nil
	default:
		for i, p := range o.posture {
			if p == r {
				o.posture = append(o.posture[:i], o.posture[i+1:]...)
				return
			}
		}
		for i, m := range o.metrics {
			if m == r {
				o.metrics = append(o.metrics[:i], o.metrics[i+1:]...)
				return
			}
		}
	}
}

// Run sends the reports on one connection until ctx ends: every unacked
// report again first, then each as it comes. send queues a frame on the
// connection.
func (o *Outbox) Run(ctx context.Context, send func(frame []byte) error) {
	o.mu.Lock()
	for _, r := range o.all() {
		r.sentAt = time.Time{}
	}
	clear(o.orphans)
	o.mu.Unlock()

	var notify <-chan struct{}
	if o.events != nil {
		notify = o.events.Notify()
	}
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		wait, ok := o.pump(ctx, send)
		if !ok {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		if wait > 0 {
			timer.Reset(wait)
		}
		select {
		case <-ctx.Done():
			return
		case <-o.wake:
		case <-notify:
		case <-timer.C:
		}
	}
}

// pump sends what may go now, and answers how long until something else may
// (0: nothing waits on time); false once the connection can't take frames.
func (o *Outbox) pump(ctx context.Context, send func([]byte) error) (time.Duration, bool) {
	for ctx.Err() == nil {
		o.mu.Lock()
		r, wait := o.next(o.now())
		if r == nil {
			o.mu.Unlock()
			return wait, true
		}
		r.sentAt = o.now()
		frame := r.frame
		o.mu.Unlock()
		if err := send(frame); err != nil {
			o.mu.Lock()
			r.sentAt = time.Time{}
			o.mu.Unlock()
			return 0, false
		}
	}
	return 0, false
}

// next is the report to send now, or nil and how long until one may go. o.mu is held.
func (o *Outbox) next(now time.Time) (*report, time.Duration) {
	var wait time.Duration
	soonest := func(at time.Time) {
		if d := at.Sub(now); d > 0 && (wait == 0 || d < wait) {
			wait = d
		}
	}
	count, bytes := 0, 0
	for id, or := range o.orphans {
		if now.Sub(or.sentAt) >= ResendAfter {
			delete(o.orphans, id)
			continue
		}
		count, bytes = count+1, bytes+or.size
		soonest(or.sentAt.Add(ResendAfter))
	}
	for _, r := range o.all() {
		if !r.sentAt.IsZero() {
			count, bytes = count+1, bytes+r.size
		}
	}
	held := func(kind string) bool {
		if until, ok := o.paused[kind]; ok {
			if until.After(now) {
				soonest(until)
				return true
			}
			delete(o.paused, kind)
		}
		return false
	}

	if o.pending == nil && !held(protocol.ReportEvents) {
		o.pending = o.formEvents()
	}
	for _, r := range o.all() {
		if r.sentAt.IsZero() {
			continue
		}
		due := r.sentAt.Add(ResendAfter)
		if !due.After(now) {
			return r, 0
		}
		soonest(due)
	}
	for _, r := range o.all() {
		switch {
		case !r.sentAt.IsZero():
		case r.notBefore.After(now):
			soonest(r.notBefore)
		case held(r.kind):
		case count+1 > MaxUnacked || bytes+r.size > MaxUnackedBytes:
			return nil, wait
		default:
			return r, 0
		}
	}
	if len(o.samples) == 0 || held(protocol.ReportMetrics) || count+1 > MaxUnacked {
		return nil, wait
	}
	r := o.formMetrics()
	if r == nil || bytes+r.size > MaxUnackedBytes {
		return nil, wait
	}
	o.metrics = append(o.metrics, r)
	return r, 0
}

// formEvents is a report of the oldest events waiting, telemetry.Batch at
// most, fewer when they don't fit in a frame; an event too large alone is
// dropped. o.mu is held.
func (o *Outbox) formEvents() *report {
	if o.events == nil {
		return nil
	}
	for {
		events := o.events.Pending()
		if len(events) == 0 {
			return nil
		}
		n := min(len(events), telemetry.Batch)
		for {
			r, err := o.form(protocol.ReportEvents, map[string]any{"items": events[:n]})
			if err == nil {
				for _, ev := range events[:n] {
					r.events = append(r.events, ev.ID)
				}
				return r
			}
			if !errors.Is(err, ErrTooLarge) || n == 1 {
				logx.Warn("outbox", "the %s event was dropped: %v", events[0].Kind, err)
				o.events.Drop([]string{events[0].ID})
				break
			}
			n /= 2
		}
	}
}

// formMetrics is a report of the oldest samples, metrics.Batch at most, fewer
// when they don't fit in a frame; a sample too large alone is dropped. o.mu is held.
func (o *Outbox) formMetrics() *report {
	for len(o.samples) > 0 {
		n := min(len(o.samples), metrics.Batch)
		for {
			r, err := o.form(protocol.ReportMetrics, map[string]any{"samples": o.samples[:n]})
			if err == nil {
				r.samples = n
				o.samples = o.samples[n:]
				return r
			}
			if !errors.Is(err, ErrTooLarge) || n == 1 {
				logx.Warn("outbox", "a sample was dropped: %v", err)
				o.samples = o.samples[1:]
				break
			}
			n /= 2
		}
	}
	return nil
}
