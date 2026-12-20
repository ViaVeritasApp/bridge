package posture

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"bridge/internal/logx"
	"bridge/internal/protocol"
)

// Cadences, in the order the first round goes: quick and telling kinds first,
// the heavy ones (every package, every disk's SMART) last.
var cadences = []struct {
	kind  protocol.PostureKind
	every time.Duration
}{
	{protocol.PostureProcesses, 5 * time.Minute},
	{protocol.PostureSensors, 5 * time.Minute},
	{protocol.PosturePorts, 15 * time.Minute},
	{protocol.PostureSecurity, 30 * time.Minute},
	{protocol.PostureFirewall, time.Hour},
	{protocol.PostureEncryption, time.Hour},
	{protocol.PostureAccounts, time.Hour},
	{protocol.PostureUpdates, time.Hour},
	{protocol.PostureDisks, 6 * time.Hour},
	{protocol.PostureSoftware, 4 * time.Hour},
}

const (
	// firstAfter is when the first kind is collected after the start, and
	// stagger the gap between the kinds of a first round.
	firstAfter = 30 * time.Second
	stagger    = 20 * time.Second
	// kindTimeout bounds one kind's collection, its commands together.
	kindTimeout = 3 * time.Minute
)

// CollectFunc collects one kind. personal says whether it may name people.
type CollectFunc func(ctx context.Context, personal bool) (any, error)

// Kinds is how this computer collects each kind.
func Kinds() map[protocol.PostureKind]CollectFunc {
	return map[protocol.PostureKind]CollectFunc{
		protocol.PostureProcesses:  func(ctx context.Context, personal bool) (any, error) { return processes(ctx, personal) },
		protocol.PosturePorts:      func(ctx context.Context, _ bool) (any, error) { return ports(ctx) },
		protocol.PostureSensors:    func(ctx context.Context, _ bool) (any, error) { return sensors(ctx) },
		protocol.PostureDisks:      func(ctx context.Context, _ bool) (any, error) { return disks(ctx) },
		protocol.PostureSoftware:   func(ctx context.Context, _ bool) (any, error) { return software(ctx) },
		protocol.PostureUpdates:    func(ctx context.Context, _ bool) (any, error) { return updates(ctx) },
		protocol.PostureSecurity:   func(ctx context.Context, _ bool) (any, error) { return security(ctx) },
		protocol.PostureFirewall:   func(ctx context.Context, _ bool) (any, error) { return firewall(ctx) },
		protocol.PostureEncryption: func(ctx context.Context, _ bool) (any, error) { return encryption(ctx) },
		protocol.PostureAccounts:   func(ctx context.Context, _ bool) (any, error) { return accounts(ctx) },
	}
}

// held is the latest collection of a kind.
type held struct {
	posture protocol.Posture
	// personal: it names people, so it goes only while inventory_personal runs.
	personal bool
}

// Collector collects each kind on its cadence and sends it when it changed
// since the last one sent. It collects only while gate says the inventory
// runs; accounts and process users only while personal is on too.
type Collector struct {
	gate  func() (on, personal bool)
	emit  func(p protocol.Posture, personal bool) error
	kinds map[protocol.PostureKind]CollectFunc
	first time.Duration
	gap   time.Duration

	mu     sync.Mutex
	last   map[protocol.PostureKind]*held
	sent   map[protocol.PostureKind]string
	due    map[protocol.PostureKind]time.Time
	on     bool
	people bool

	sending sync.Mutex
	wake    chan struct{}
}

// NewCollector collects with this computer's Kinds. emit reports one posture,
// saying whether it names people, and answers an error when it didn't go.
func NewCollector(gate func() (on, personal bool), emit func(p protocol.Posture, personal bool) error) *Collector {
	return newCollector(gate, emit, Kinds())
}

func newCollector(gate func() (on, personal bool), emit func(p protocol.Posture, personal bool) error, kinds map[protocol.PostureKind]CollectFunc) *Collector {
	c := &Collector{
		gate: gate, emit: emit, kinds: kinds, first: firstAfter, gap: stagger,
		last: map[protocol.PostureKind]*held{}, sent: map[protocol.PostureKind]string{},
		due: map[protocol.PostureKind]time.Time{}, wake: make(chan struct{}, 1),
	}
	c.on, c.people = gate()
	return c
}

// Run collects until ctx ends, starting with a staggered round.
func (c *Collector) Run(ctx context.Context) {
	c.mu.Lock()
	c.staggerAll(time.Now())
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var next time.Time
		for _, cd := range cadences {
			if d := c.due[cd.kind]; next.IsZero() || d.Before(next) {
				next = d
			}
		}
		c.mu.Unlock()
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-c.wake:
			timer.Stop()
			continue
		case <-timer.C:
		}
		for _, cd := range cadences {
			c.mu.Lock()
			ready := !c.due[cd.kind].After(time.Now())
			if ready {
				c.due[cd.kind] = time.Now().Add(cd.every)
			}
			c.mu.Unlock()
			if ready && ctx.Err() == nil {
				c.collect(ctx, cd.kind)
			}
		}
	}
}

// staggerAll makes every kind due again, a gap apart. c.mu is held.
func (c *Collector) staggerAll(now time.Time) {
	for i, cd := range cadences {
		c.due[cd.kind] = now.Add(c.first + time.Duration(i)*c.gap)
	}
}

func (c *Collector) poke() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Changed takes in a change of the switches: with the inventory off nothing is
// kept and nothing goes; switched on, a new round starts; inventory_personal
// switched either way has processes and accounts collected again at once, and
// what named people while it was on isn't sent once it is off.
func (c *Collector) Changed() {
	on, personal := c.gate()
	c.mu.Lock()
	switch {
	case !on:
		clear(c.last)
		clear(c.sent)
	case !c.on:
		c.staggerAll(time.Now())
	case personal != c.people:
		if !personal {
			for k, h := range c.last {
				if h.personal {
					delete(c.last, k)
				}
			}
		}
		c.due[protocol.PostureProcesses] = time.Now()
		c.due[protocol.PostureAccounts] = time.Now()
	}
	c.on, c.people = on, personal
	c.mu.Unlock()
	c.poke()
}

// Connected reports every kind again: ViaVeritas may have missed any while the bridge was away.
func (c *Collector) Connected() {
	c.mu.Lock()
	clear(c.sent)
	c.mu.Unlock()
	for _, cd := range cadences {
		c.send(cd.kind)
	}
}

// collect collects one kind now and sends it when it changed.
func (c *Collector) collect(ctx context.Context, kind protocol.PostureKind) protocol.PostureCollectedKind {
	out := protocol.PostureCollectedKind{Kind: kind}
	on, personal := c.gate()
	fn := c.kinds[kind]
	if !on || fn == nil || (kind == protocol.PostureAccounts && !personal) {
		out.Unavailable = true
		return out
	}
	cctx, cancel := context.WithTimeout(ctx, kindTimeout)
	v, err := fn(cctx, personal)
	cancel()
	if err != nil {
		if !errors.Is(err, ErrUnavailable) {
			logx.Debug("posture", "%s wasn't collected: %v", kind, err)
		}
		out.Unavailable = true
		return out
	}
	names := kind == protocol.PostureAccounts
	if p, ok := v.(*Processes); ok {
		for i := range p.Processes {
			if !personal {
				p.Processes[i].User = ""
			}
			names = names || p.Processes[i].User != ""
		}
	}
	data, err := fit(v)
	if err != nil {
		logx.Warn("posture", "%s wasn't sent: %v", kind, err)
		out.Unavailable = true
		return out
	}
	sum := sha256.Sum256(data)
	h := &held{
		posture:  protocol.Posture{Kind: kind, Hash: hex.EncodeToString(sum[:]), CollectedAt: time.Now().UTC(), Data: data},
		personal: names,
	}
	c.mu.Lock()
	c.last[kind] = h
	c.mu.Unlock()
	out.Sent, out.Unchanged = c.send(kind)
	return out
}

// CollectNow collects the given kinds now, every kind when none is given,
// outside their cadence and together, under the same switches; each is sent
// when it changed. Its answer follows the order asked for.
func (c *Collector) CollectNow(ctx context.Context, kinds []protocol.PostureKind) []protocol.PostureCollectedKind {
	if len(kinds) == 0 {
		for _, cd := range cadences {
			kinds = append(kinds, cd.kind)
		}
	}
	out := make([]protocol.PostureCollectedKind, len(kinds))
	var wg sync.WaitGroup
	for i, kind := range kinds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = c.collect(ctx, kind)
		}()
	}
	wg.Wait()
	return out
}

// Read collects one kind now and answers it without keeping or sending it:
// ErrUnavailable when the switches don't let it be collected.
func (c *Collector) Read(ctx context.Context, kind protocol.PostureKind) (any, error) {
	on, personal := c.gate()
	fn := c.kinds[kind]
	if !on || fn == nil || (kind == protocol.PostureAccounts && !personal) {
		return nil, ErrUnavailable
	}
	return fn(ctx, personal)
}

// send sends the latest of a kind unless it went already (unchanged), or the
// switches have changed since it was collected so that it may not go.
func (c *Collector) send(kind protocol.PostureKind) (sent, unchanged bool) {
	c.sending.Lock()
	defer c.sending.Unlock()
	c.mu.Lock()
	h, last := c.last[kind], c.sent[kind]
	c.mu.Unlock()
	if h == nil {
		return false, false
	}
	if h.posture.Hash == last {
		return false, true
	}
	if on, personal := c.gate(); !on || (h.personal && !personal) {
		return false, false
	}
	if err := c.emit(h.posture, h.personal); err != nil {
		return false, false
	}
	c.mu.Lock()
	if c.last[kind] == h {
		c.sent[kind] = h.posture.Hash
	}
	c.mu.Unlock()
	logx.Debug("posture", "sent %s", kind)
	return true, false
}

// fit is a kind's JSON, its list cut to the most that fits in MaxData (and
// Truncated set) when it is over. A kind with nothing to cut that is over can't go.
func fit(v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil || len(data) <= MaxData {
		return data, err
	}
	switch x := v.(type) {
	case *Software:
		return fitList(x, &x.Software, &x.Truncated)
	case *Ports:
		return fitList(x, &x.Ports, &x.Truncated)
	case *Updates:
		return fitList(x, &x.Pending, &x.Truncated)
	}
	return nil, fmt.Errorf("%d bytes, over %d", len(data), MaxData)
}

// fitList finds by halving the longest head of *list with which v fits.
func fitList[T any](v any, list *[]T, truncated *bool) ([]byte, error) {
	full := *list
	*truncated = true
	lo, hi := 0, len(full)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		*list = full[:mid]
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		if len(b) <= MaxData {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	*list = full[:lo]
	data, err := json.Marshal(v)
	if err == nil && len(data) > MaxData {
		err = fmt.Errorf("%d bytes with an empty list", len(data))
	}
	return data, err
}
