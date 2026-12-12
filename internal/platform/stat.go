package platform

import (
	"io/fs"
	"time"
)

// EntryStat is what a scan needs of one entry of a folder it opened, read
// relative to that folder and without following a link.
type EntryStat struct {
	Mode    fs.FileMode
	Size    int64
	ModTime time.Time
	// ID is the entry's OS identity, "<dev>:<ino>" (Windows: "<vol>:<index>"),
	// as ComputeFileID gives it; "" when withID was false.
	ID string
	// Links is how many names the file has; 0 when unknown.
	Links uint64
	// Dev is the filesystem it is on, when DevOK.
	Dev   uint64
	DevOK bool
}
