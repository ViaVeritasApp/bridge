package safefs

import (
	"os"
	"strconv"
)

// FinalPath is where the open file is now, every link resolved.
func FinalPath(f *os.File) (string, error) {
	return os.Readlink("/proc/self/fd/" + strconv.Itoa(int(f.Fd())))
}
