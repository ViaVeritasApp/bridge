package diagnostics

import (
	"context"

	"github.com/shirou/gopsutil/v4/process"
)

// userCache: Windows names a process's user from its token, one at a time.
type userCache struct{}

func (userCache) of(ctx context.Context, p *process.Process) string {
	name, _ := p.UsernameWithContext(ctx)
	return name
}
