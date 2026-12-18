package diagnostics

import (
	"context"
	"time"

	"github.com/shirou/gopsutil/v4/process"

	"bridge/internal/protocol"
)

// ServiceStatus is how a service stands with the computer's service manager:
// systemd, launchd (its system domain) or the Windows service control manager.
// The name goes to the manager as it is, never through a shell.
func ServiceStatus(ctx context.Context, name string) (*protocol.ServiceStatus, error) {
	st, err := serviceStatus(ctx, name)
	if err != nil {
		return nil, err
	}
	if st.Running && st.Since == nil && st.PID != nil {
		if p, err := process.NewProcessWithContext(ctx, *st.PID); err == nil {
			if at, err := p.CreateTimeWithContext(ctx); err == nil && at > 0 {
				t := time.UnixMilli(at).UTC()
				st.Since = &t
			}
		}
	}
	return &st, nil
}
