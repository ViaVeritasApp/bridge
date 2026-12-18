// Package diagnostics answers the checks ViaVeritas asks a bridge to run on
// its computer over the socket (`diagnostic {name, params}`, acked): read-only,
// in the bridge's own process, a few at once and each bounded in time.
package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"bridge/internal/logx"
	"bridge/internal/posture"
	"bridge/internal/protocol"
	"bridge/internal/streams"
)

// Env is what the diagnostics read that lives elsewhere in the bridge.
type Env struct {
	// Gate says whether the inventory runs, and whether it may name people.
	Gate             func() (inventory, personal bool)
	Health           func(ctx context.Context) protocol.AgentHealth
	CollectInventory func(ctx context.Context) (protocol.InventoryCollected, error)
	CollectPosture   func(ctx context.Context, kinds []protocol.PostureKind) []protocol.PostureCollectedKind
	ReadUpdates      func(ctx context.Context) (any, error)
	// Processes and Service default to this computer's (Snapshot, ServiceStatus).
	Processes func(ctx context.Context, personal bool) (*protocol.ProcessSnapshot, error)
	Service   func(ctx context.Context, name string) (*protocol.ServiceStatus, error)
}

// Runner runs the diagnostics, protocol.DiagnosticsAtOnce at most at once.
type Runner struct {
	env   Env
	slots chan struct{}
	// timeout is a diagnostic's time; tests shorten it.
	timeout func(time.Duration) time.Duration
}

func New(env Env) *Runner {
	if env.Processes == nil {
		env.Processes = Snapshot
	}
	if env.Service == nil {
		env.Service = ServiceStatus
	}
	return &Runner{env: env, slots: make(chan struct{}, protocol.DiagnosticsAtOnce), timeout: func(d time.Duration) time.Duration { return d }}
}

// errInvalid: the params aren't what the diagnostic takes.
type errInvalid string

func (e errInvalid) Error() string { return string(e) }

// diagnostic is one of the catalogue: whether it needs the inventory, how long
// it may take, and how it runs once its params are read.
type diagnostic struct {
	inventory bool
	timeout   time.Duration
	prepare   func(r *Runner, params json.RawMessage) (func(ctx context.Context, personal bool) (any, error), error)
}

var catalogue = map[string]diagnostic{
	protocol.DiagnosticAgentHealth: {timeout: protocol.DiagnosticTimeout, prepare: func(r *Runner, _ json.RawMessage) (func(context.Context, bool) (any, error), error) {
		return func(ctx context.Context, _ bool) (any, error) { return r.env.Health(ctx), nil }, nil
	}},
	protocol.DiagnosticInventoryCollect: {inventory: true, timeout: protocol.DiagnosticTimeout, prepare: func(r *Runner, _ json.RawMessage) (func(context.Context, bool) (any, error), error) {
		return func(ctx context.Context, _ bool) (any, error) { return r.env.CollectInventory(ctx) }, nil
	}},
	protocol.DiagnosticPostureCollect: {inventory: true, timeout: protocol.DiagnosticTimeout, prepare: func(r *Runner, params json.RawMessage) (func(context.Context, bool) (any, error), error) {
		p, err := postureParams(params)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, _ bool) (any, error) {
			return protocol.PostureCollected{Kinds: r.env.CollectPosture(ctx, p.Kinds)}, nil
		}, nil
	}},
	protocol.DiagnosticProcessSnapshot: {inventory: true, timeout: protocol.DiagnosticTimeout, prepare: func(r *Runner, _ json.RawMessage) (func(context.Context, bool) (any, error), error) {
		return func(ctx context.Context, personal bool) (any, error) { return r.env.Processes(ctx, personal) }, nil
	}},
	protocol.DiagnosticServiceStatus: {inventory: true, timeout: protocol.DiagnosticTimeout, prepare: func(r *Runner, params json.RawMessage) (func(context.Context, bool) (any, error), error) {
		p, err := serviceParams(params)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, _ bool) (any, error) { return r.env.Service(ctx, p.Name) }, nil
	}},
	protocol.DiagnosticUpdatesCheck: {inventory: true, timeout: protocol.UpdatesCheckTimeout, prepare: func(r *Runner, _ json.RawMessage) (func(context.Context, bool) (any, error), error) {
		return func(ctx context.Context, _ bool) (any, error) { return r.env.ReadUpdates(ctx) }, nil
	}},
}

// Handle answers one `diagnostic` event with a protocol.DiagnosticAnswer.
func (r *Runner) Handle(ctx context.Context, data json.RawMessage) any {
	var d protocol.Diagnostic
	if err := json.Unmarshal(data, &d); err != nil {
		return refuse(streams.CodeInvalid, "unreadable diagnostic")
	}
	diag, ok := catalogue[d.Name]
	if !ok {
		return refuse(protocol.CodeDiagnosticUnknown, fmt.Sprintf("there is no diagnostic %q", d.Name))
	}
	run, err := diag.prepare(r, d.Params)
	if err != nil {
		return refuse(streams.CodeInvalid, err.Error())
	}
	inventory, personal := r.env.Gate()
	if diag.inventory && !inventory {
		return refuse(streams.CodeFeatureOff, "the inventory is switched off for this bridge")
	}
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	default:
		return refuse(streams.CodeLimit, fmt.Sprintf("%d diagnostics are running already", protocol.DiagnosticsAtOnce))
	}

	timeout := r.timeout(diag.timeout)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	logx.Info("diagnostics", "running %s for ViaVeritas", d.Name)
	result, err := run(ctx, personal)
	switch {
	case err == nil:
		return protocol.DiagnosticAnswer{OK: true, Result: result}
	case errors.Is(err, posture.ErrUnavailable):
		return refuse(streams.CodeUnavailable, "this computer can't tell")
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return refuse(streams.CodeTimeout, fmt.Sprintf("it took longer than %s", timeout))
	}
	logx.Warn("diagnostics", "%s failed: %v", d.Name, err)
	return refuse(streams.CodeError, err.Error())
}

func refuse(code, message string) protocol.DiagnosticAnswer {
	return protocol.DiagnosticAnswer{Code: code, Message: message}
}

// readParams reads params into v; none at all reads as {}.
func readParams(params json.RawMessage, v any) error {
	if len(params) == 0 || string(params) == "null" {
		return nil
	}
	if err := json.Unmarshal(params, v); err != nil {
		return errInvalid("unreadable params")
	}
	return nil
}

func postureParams(params json.RawMessage) (protocol.PostureCollectParams, error) {
	var p protocol.PostureCollectParams
	if err := readParams(params, &p); err != nil {
		return p, err
	}
	var kinds []protocol.PostureKind
	for _, k := range p.Kinds {
		if !slices.Contains(protocol.PostureKinds, k) {
			return p, errInvalid(fmt.Sprintf("there is no posture kind %q", k))
		}
		if !slices.Contains(kinds, k) {
			kinds = append(kinds, k)
		}
	}
	p.Kinds = kinds
	return p, nil
}

func serviceParams(params json.RawMessage) (protocol.ServiceStatusParams, error) {
	var p protocol.ServiceStatusParams
	if err := readParams(params, &p); err != nil {
		return p, err
	}
	p.Name = strings.TrimSpace(p.Name)
	switch {
	case p.Name == "":
		return p, errInvalid("the service's name is missing")
	case utf8.RuneCountInString(p.Name) > protocol.ServiceNameMax:
		return p, errInvalid(fmt.Sprintf("the service's name is longer than %d characters", protocol.ServiceNameMax))
	case strings.ContainsFunc(p.Name, unicode.IsControl):
		return p, errInvalid("the service's name has control characters")
	}
	return p, nil
}
