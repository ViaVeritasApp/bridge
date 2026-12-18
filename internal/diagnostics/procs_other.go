//go:build !darwin && !windows

package diagnostics

// osTable: elsewhere gopsutil reads each process quickly enough on its own.
func osTable() map[int32]osRow { return nil }
