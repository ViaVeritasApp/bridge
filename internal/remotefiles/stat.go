package remotefiles

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"

	"bridge/internal/protocol"
)

// listScanMax is the most entries list reads of one folder: past it the
// answer is the first of what was read, sorted, and truncated.
const listScanMax = 100_000

func stat(ctx context.Context, a protocol.StatArgs) (*protocol.StatResult, error) {
	path, err := cleanPath(a.Path)
	if err != nil {
		return nil, err
	}
	var (
		fi   *finfo
		link string
		sum  string
	)
	if isTop(path) {
		d, err := openDirPath(path, false)
		if err != nil {
			return nil, err
		}
		defer d.close()
		if fi, err = d.self(); err != nil {
			return nil, err
		}
	} else {
		d, name, err := entry(path)
		if err != nil {
			return nil, err
		}
		defer d.close()
		if fi, err = d.lstat(name); err != nil {
			return nil, err
		}
		switch typeOf(fi.mode) {
		case protocol.TypeSymlink:
			link, _ = d.readlink(name)
		case protocol.TypeFile:
			// Linux's /proc and /sys say 0 bytes for what they make up as it is read, which may never end.
			if fi.size <= protocol.StatHashBytes && !skipDir(path) {
				sum = hashFile(ctx, d, name, fi)
			}
		}
	}
	owner, group := ownerOf(path, fi)
	return &protocol.StatResult{
		Path:       path,
		Type:       typeOf(fi.mode),
		Size:       fi.size,
		Mode:       modeString(fi.mode),
		Owner:      owner,
		Group:      group,
		MTime:      fi.mtime.UTC(),
		LinkTarget: link,
		SHA256:     sum,
	}, nil
}

// hashFile is the SHA-256 of the file name in d, "" when it can't be read.
func hashFile(ctx context.Context, d *dirHandle, name string, fi *finfo) string {
	f, err := d.openRead(name, fi)
	if err != nil {
		return ""
	}
	defer f.Close()
	sum, _, err := hashReader(ctx, f)
	if err != nil {
		return ""
	}
	return sum
}

func sortListed(l []fs.DirEntry) {
	sort.Slice(l, func(i, j int) bool {
		if di, dj := l[i].IsDir(), l[j].IsDir(); di != dj {
			return di
		}
		return l[i].Name() < l[j].Name()
	})
}

func list(ctx context.Context, a protocol.ListArgs) (*protocol.ListResult, error) {
	path, err := cleanPath(a.Path)
	if err != nil {
		return nil, err
	}
	max := a.Max
	if max <= 0 || max > protocol.ListMax {
		max = protocol.ListMax
	}
	d, err := openDirPath(path, false)
	if err != nil {
		return nil, err
	}
	defer d.close()
	f, err := d.entries()
	if err != nil {
		return nil, err
	}
	defer f.Close()

	res := &protocol.ListResult{}
	var kept []fs.DirEntry
	scanned := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch, err := f.ReadDir(readDirBatch)
		if err != nil && len(batch) == 0 && scanned == 0 && !errors.Is(err, io.EOF) {
			return nil, err
		}
		kept = append(kept, batch...)
		scanned += len(batch)
		if len(kept) > 2*max {
			sortListed(kept)
			kept, res.Truncated = kept[:max], true
		}
		if err != nil || len(batch) == 0 {
			break
		}
		if scanned >= listScanMax {
			res.Truncated = true
			break
		}
	}
	sortListed(kept)
	if len(kept) > max {
		kept, res.Truncated = kept[:max], true
	}
	res.Entries = make([]protocol.ListEntry, 0, len(kept))
	size := 64
	for _, e := range kept {
		fi, err := d.entryInfo(e)
		if err != nil {
			continue
		}
		if size += jsonLen(e.Name()) + 96; size > answerBudget {
			res.Truncated = true
			break
		}
		res.Entries = append(res.Entries, protocol.ListEntry{
			Name:  e.Name(),
			Type:  typeOf(fi.mode),
			Size:  fi.size,
			MTime: fi.mtime.UTC(),
			Mode:  modeString(fi.mode),
		})
	}
	return res, nil
}

// skipDir: Linux's /proc, /sys and /dev, which are not files on a disk, are
// never searched.
func skipDir(path string) bool {
	if !linux {
		return false
	}
	for _, p := range []string{"/proc", "/sys", "/dev"} {
		if path == p || strings.HasPrefix(path, p+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
