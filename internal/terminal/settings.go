package terminal

import "errors"

// ErrNoSuchSetting: only macOS keeps a program's processes out of folders
// until a person gives it access.
var ErrNoSuchSetting = errors.New("this computer has no Full Disk Access setting")
