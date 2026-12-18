package diagnostics

import (
	"cmp"
	"context"
	"math"
	"slices"
	"time"

	"github.com/shirou/gopsutil/v4/process"

	"bridge/internal/protocol"
)

// cpuSample is how long processor use is measured over, shorter when the
// diagnostic's time would run out first.
const cpuSample = time.Second

type sample struct {
	p   *process.Process
	cpu float64
	rss uint64
}

// osRow is what one listing of every process tells on systems where asking
// each process apart is slow: gopsutil runs `ps` per process for its status on
// macOS, and takes a snapshot of every process per process on Windows. Zero
// threads are read from gopsutil after all.
type osRow struct {
	ppid    int32
	threads int32
	status  string
}

// Snapshot is every process running, the busiest by processor then memory
// first, up to protocol.SnapshotMaxProcesses. Command lines are never read;
// users only when personal.
func Snapshot(ctx context.Context, personal bool) (*protocol.ProcessSnapshot, error) {
	procs, err := process.ProcessesWithContext(ctx)
	if err != nil {
		return nil, err
	}
	before := make(map[int32]float64, len(procs))
	for _, p := range procs {
		if t, err := p.TimesWithContext(ctx); err == nil {
			before[p.Pid] = t.User + t.System
		}
	}
	wait := cpuSample
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline)/4)
	}
	start := time.Now()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(wait):
	}
	elapsed := time.Since(start).Seconds()

	samples := make([]sample, 0, len(procs))
	for _, p := range procs {
		s := sample{p: p}
		if was, ok := before[p.Pid]; ok && elapsed > 0 {
			if t, err := p.TimesWithContext(ctx); err == nil {
				s.cpu = math.Round(max(0, (t.User+t.System-was)/elapsed*100)*10) / 10
			}
		}
		if m, err := p.MemoryInfoWithContext(ctx); err == nil {
			s.rss = m.RSS
		}
		samples = append(samples, s)
	}
	slices.SortFunc(samples, func(a, b sample) int {
		return cmp.Or(cmp.Compare(b.cpu, a.cpu), cmp.Compare(b.rss, a.rss), cmp.Compare(a.p.Pid, b.p.Pid))
	})
	out := &protocol.ProcessSnapshot{Total: len(samples), Processes: []protocol.SnapshotProcess{}}
	if len(samples) > protocol.SnapshotMaxProcesses {
		samples, out.Truncated = samples[:protocol.SnapshotMaxProcesses], true
	}

	table := osTable()
	users := userCache{}
	for _, s := range samples {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		proc := protocol.SnapshotProcess{PID: s.p.Pid, CPUPercent: s.cpu, RSS: s.rss, Status: "unknown"}
		proc.Name, _ = s.p.NameWithContext(ctx)
		proc.Exe, _ = s.p.ExeWithContext(ctx)
		if ms, err := s.p.CreateTimeWithContext(ctx); err == nil && ms > 0 {
			at := time.UnixMilli(ms).UTC()
			proc.StartedAt = &at
		}
		row, listed := table[s.p.Pid]
		if listed {
			proc.PPID = row.ppid
			if row.status != "" {
				proc.Status = row.status
			}
		} else {
			proc.PPID, _ = s.p.PpidWithContext(ctx)
			if st, err := s.p.StatusWithContext(ctx); err == nil && len(st) > 0 && st[0] != "" {
				proc.Status = st[0]
			}
		}
		if proc.Threads = row.threads; proc.Threads == 0 {
			proc.Threads, _ = s.p.NumThreadsWithContext(ctx)
		}
		if personal {
			proc.User = users.of(ctx, s.p)
		}
		out.Processes = append(out.Processes, proc)
	}
	return out, nil
}
