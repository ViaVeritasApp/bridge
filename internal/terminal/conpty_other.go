//go:build !windows

package terminal

func ptyAvailable() error { return nil }
