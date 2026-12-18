package diagnostics

import (
	"context"
	"errors"
	"os/exec"
	"time"

	"bridge/internal/posture"
	"bridge/internal/protocol"
)

func serviceStatus(ctx context.Context, name string) (protocol.ServiceStatus, error) {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return protocol.ServiceStatus{}, posture.ErrUnavailable
	}
	// "--" keeps a name that starts with a dash from reading as an option.
	out, err := exec.CommandContext(ctx, "systemctl", "show", "--property="+SystemdProperties, "--no-pager", "--", name).Output()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return protocol.ServiceStatus{}, err
	}
	if ctx.Err() != nil {
		return protocol.ServiceStatus{}, ctx.Err()
	}
	// A name systemd can't take as a unit fails with nothing on standard output: not installed.
	return parseSystemctlShow(out, name, time.Local), nil
}
