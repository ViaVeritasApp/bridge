package terminal

import (
	"errors"

	"golang.org/x/sys/windows"
)

var procCreatePseudoConsole = windows.NewLazySystemDLL("kernel32.dll").NewProc("CreatePseudoConsole")

// ptyAvailable: terminals need the pseudo console of Windows 10 1809 and later.
func ptyAvailable() error {
	if procCreatePseudoConsole.Find() != nil {
		return errors.New("this version of Windows has no pseudo console, so it can't open a terminal")
	}
	return nil
}
