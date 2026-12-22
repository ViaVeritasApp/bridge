//go:build darwin

package platform

import (
	"errors"
	"os"
	"sync"
	"syscall"
	"time"
)

// tccDB is the system's privacy database. macOS lets only a process with Full
// Disk Access open it, whoever owns the file, so opening it is how a program
// learns whether it has that access: there is no call that says so.
const tccDB = "/Library/Application Support/com.apple.TCC/TCC.db"

// fullDiskEvery is how long an answer stands. The person may grant the access
// while the bridge runs; a shell opening a minute later sees the change.
const fullDiskEvery = 30 * time.Second

var fullDisk struct {
	mu    sync.Mutex
	at    time.Time
	state *bool
}

// FullDiskAccess says whether macOS gives this program Full Disk Access: nil
// when that can't be told. Every process the bridge starts takes its privacy
// identity, whichever account it runs as, so without the access a shell is
// kept out of Desktop, Documents, Downloads, iCloud Drive and other disks.
func FullDiskAccess() *bool {
	fullDisk.mu.Lock()
	defer fullDisk.mu.Unlock()
	if fullDisk.at.IsZero() || time.Since(fullDisk.at) >= fullDiskEvery {
		fullDisk.state, fullDisk.at = probeFullDisk(), time.Now()
	}
	return fullDisk.state
}

// MissingFullDiskAccess reports that macOS is known to refuse this program
// Full Disk Access.
func MissingFullDiskAccess() bool {
	has := FullDiskAccess()
	return has != nil && !*has
}

func probeFullDisk() *bool {
	yes, no := true, false
	f, err := os.Open(tccDB)
	if err == nil {
		f.Close()
		return &yes
	}
	// The privacy check answers EPERM. EACCES is the file's own mode, which
	// says something only to root, whom the mode doesn't stop.
	if errors.Is(err, syscall.EPERM) || (errors.Is(err, syscall.EACCES) && os.Geteuid() == 0) {
		return &no
	}
	return nil
}
