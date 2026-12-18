package diagnostics

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// osTable reads every process's parent and threads from one snapshot.
// Windows has no process state to tell.
func osTable() map[int32]osRow {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snap)
	table := map[int32]osRow{}
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		table[int32(entry.ProcessID)] = osRow{ppid: int32(entry.ParentProcessID), threads: int32(entry.Threads)}
	}
	return table
}
