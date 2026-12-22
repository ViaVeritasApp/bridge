//go:build !darwin

package terminal

// OpenFullDiskAccess is refused: see ErrNoSuchSetting.
func OpenFullDiskAccess() error { return ErrNoSuchSetting }
