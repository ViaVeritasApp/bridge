//go:build !windows && !linux && !darwin

package remotefiles

func renameNoReplace(int, string, int, string) error { return errNoReplaceUnsupported }
