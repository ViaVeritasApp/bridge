package posture

import (
	"context"
	"errors"
	"os/exec"
	"time"
)

// Each system's file (system_linux.go, system_darwin.go, system_windows.go)
// defines these, reading only what is on the computer: no prompt, no network.
// A kind it can't read at all answers ErrUnavailable and isn't sent.
//
//	func software(ctx context.Context) (*Software, error)
//	func updates(ctx context.Context) (*Updates, error)
//	func security(ctx context.Context) (*Security, error)
//	func firewall(ctx context.Context) (*Firewall, error)
//	func encryption(ctx context.Context) (*Encryption, error)
//	func accounts(ctx context.Context) (*Accounts, error)
//	func disks(ctx context.Context) (*Disks, error)
//	func sensors(ctx context.Context) (*Sensors, error)
//
// Processes and ports are the same everywhere (processes.go, ports.go).

// ErrUnavailable: the system has no way to tell this kind.
var ErrUnavailable = errors.New("posture: not available on this computer")

// Timeouts for one command.
const (
	CommandTimeout  = 20 * time.Second
	SoftwareTimeout = 60 * time.Second
)

// output is what a command printed on its standard output, or the error when it
// couldn't run, failed, or took longer than timeout.
func output(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	// What it started may hold its output open past it: stop waiting then.
	cmd.WaitDelay = 5 * time.Second
	return cmd.Output()
}
