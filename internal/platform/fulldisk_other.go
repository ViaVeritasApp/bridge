//go:build !darwin

package platform

// FullDiskAccess is nil: only macOS keeps a program's processes out of folders
// until it has Full Disk Access.
func FullDiskAccess() *bool { return nil }

// MissingFullDiskAccess is false, for the same reason.
func MissingFullDiskAccess() bool { return false }
