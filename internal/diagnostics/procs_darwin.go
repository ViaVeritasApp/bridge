package diagnostics

import "golang.org/x/sys/unix"

// osTable reads every process's parent and state from one sysctl.
func osTable() map[int32]osRow {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil
	}
	table := make(map[int32]osRow, len(procs))
	for _, k := range procs {
		table[k.Proc.P_pid] = osRow{ppid: k.Eproc.Ppid, status: darwinState(k.Proc.P_stat)}
	}
	return table
}

// darwinState names a p_stat (sys/proc.h) as gopsutil names states.
func darwinState(stat int8) string {
	switch stat {
	case 1:
		return "idle"
	case 2:
		return "running"
	case 3:
		return "sleep"
	case 4:
		return "stop"
	case 5:
		return "zombie"
	}
	return ""
}
