//go:build !windows

package diagnostics

import (
	"context"
	"os/user"
	"strconv"

	"github.com/shirou/gopsutil/v4/process"
)

// userCache names each user id once per snapshot.
type userCache map[uint32]string

func (c userCache) of(ctx context.Context, p *process.Process) string {
	uids, err := p.UidsWithContext(ctx)
	if err != nil || len(uids) == 0 {
		return ""
	}
	uid := uids[0]
	if name, ok := c[uid]; ok {
		return name
	}
	name := strconv.FormatUint(uint64(uid), 10)
	if u, err := user.LookupId(name); err == nil {
		name = u.Username
	}
	c[uid] = name
	return name
}
