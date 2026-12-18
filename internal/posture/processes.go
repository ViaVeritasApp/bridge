package posture

import (
	"cmp"
	"context"
	"math"
	"slices"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// cpuWindow is how long the processor use of every process is measured over.
const cpuWindow = time.Second

type procSample struct {
	p   *process.Process
	cpu float64
	rss uint64
}

// processes reads every process's processor time twice, cpuWindow apart, and
// keeps the busiest by processor and by memory. Only those are looked at more
// closely (name, executable, start, user), never their command lines.
func processes(ctx context.Context, personal bool) (*Processes, error) {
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
	start := time.Now()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(cpuWindow):
	}
	elapsed := time.Since(start).Seconds()

	samples := make([]procSample, 0, len(procs))
	for _, p := range procs {
		was, ok := before[p.Pid]
		if !ok {
			continue
		}
		t, err := p.TimesWithContext(ctx)
		if err != nil {
			continue // it ended meanwhile
		}
		s := procSample{p: p, cpu: max(0, (t.User+t.System-was)/elapsed*100)}
		if m, err := p.MemoryInfoWithContext(ctx); err == nil {
			s.rss = m.RSS
		}
		samples = append(samples, s)
	}

	out := &Processes{Total: len(procs), Processes: []Process{}}
	for _, s := range busiest(samples, TopProcesses) {
		proc := Process{PID: s.p.Pid, CPUPercent: math.Round(s.cpu*10) / 10, RSS: s.rss}
		proc.Name, _ = s.p.NameWithContext(ctx)
		proc.Exe, _ = s.p.ExeWithContext(ctx)
		if ms, err := s.p.CreateTimeWithContext(ctx); err == nil && ms > 0 {
			at := time.UnixMilli(ms).UTC()
			proc.StartedAt = &at
		}
		if personal {
			proc.User, _ = s.p.UsernameWithContext(ctx)
		}
		out.Processes = append(out.Processes, proc)
	}
	return out, nil
}

// busiest is the top n by processor and the top n by memory, each process
// once, the busiest first.
func busiest(samples []procSample, n int) []procSample {
	byCPU := slices.Clone(samples)
	slices.SortFunc(byCPU, func(a, b procSample) int {
		return cmp.Or(cmp.Compare(b.cpu, a.cpu), cmp.Compare(b.rss, a.rss), cmp.Compare(a.p.Pid, b.p.Pid))
	})
	byRSS := slices.Clone(samples)
	slices.SortFunc(byRSS, func(a, b procSample) int {
		return cmp.Or(cmp.Compare(b.rss, a.rss), cmp.Compare(b.cpu, a.cpu), cmp.Compare(a.p.Pid, b.p.Pid))
	})
	seen := map[int32]bool{}
	var out []procSample
	for _, list := range [][]procSample{byCPU, byRSS} {
		for _, s := range list[:min(n, len(list))] {
			if !seen[s.p.Pid] {
				seen[s.p.Pid] = true
				out = append(out, s)
			}
		}
	}
	slices.SortFunc(out, func(a, b procSample) int {
		return cmp.Or(cmp.Compare(b.cpu, a.cpu), cmp.Compare(b.rss, a.rss), cmp.Compare(a.p.Pid, b.p.Pid))
	})
	return out
}
