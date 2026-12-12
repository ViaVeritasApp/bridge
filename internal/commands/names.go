package commands

import (
	"errors"
	"runtime"
	"strings"
)

// nameAllowed refuses, on Windows, a destination whose names Windows reads as
// something else: a stream (`a.pdf:x`), a device (`NUL`), or a name ending in a
// dot or a space, which Windows drops.
func nameAllowed(inner string) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	for _, seg := range strings.Split(strings.TrimPrefix(inner, "/"), "/") {
		if strings.ContainsAny(seg, `<>:"|?*`) || strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return errors.New("Windows doesn't take that name")
		}
		base, _, _ := strings.Cut(strings.ToUpper(seg), ".")
		switch strings.TrimRight(base, " ") {
		case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
			return errors.New("Windows doesn't take that name")
		}
		if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '0' && base[3] <= '9' {
			return errors.New("Windows doesn't take that name")
		}
	}
	return nil
}
