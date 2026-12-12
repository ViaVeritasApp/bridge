package watch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"bridge/internal/config"
	"bridge/internal/logx"
	"bridge/internal/platform"
	"bridge/internal/utils"
)

// scanResult is the outcome of one data-root scan diffed against the index,
// with no side effects. scan computes it; ScanOnce and Preview consume it.
type scanResult struct {
	snapshot map[string]entry
	added    []string // paths new since the last index, or holding another file
	modified []string // paths whose size/mtime changed
	deleted  []string // OS file-IDs to send in the sync's deleted[]
	hadIndex bool     // false => the next sync is a full sync
	scanTook time.Duration
	skip     string // non-empty => nothing to sync (human-readable reason)
	skipped  int    // entries the walk could not read (permissions/races)
	// unavailable names the folders that couldn't be read, whose files were kept.
	unavailable []string
	// unreadable is every folder, as Files has it (`/Scans`, `/Scans/2026`),
	// whose files were kept because it couldn't be read.
	unreadable []string
	// refused is what was left out because ViaVeritas would refuse it.
	refused []refusal
}

// refusal is a file left out of the sync, and why.
type refusal struct {
	path string
	why  string
}

// scan walks every synced folder once and diffs them against index.txt, with
// no network or disk writes. Paths are as Files has them, each under its
// folder's name (`/Scans/2026/a.pdf`), and a file's identity is its folder's id
// with its inode, so files on different disks never collide. A folder that
// can't be read (an unplugged drive, a folder macOS keeps the service out of)
// keeps what the index had for it: its files must not leave Files for that.
func scan(ctx context.Context, cfg config.Config, onScan func(scanned int)) (scanResult, error) {
	if len(cfg.Folders) == 0 {
		return scanResult{skip: "no folder to sync yet"}, nil
	}

	old, hadIndex := loadIndex()
	start := time.Now()

	snapshot := make(map[string]entry, len(old.Files))
	kept := map[string]bool{}
	var unavailable, unreadable []string
	var refused []refusal
	var skipped, scanned int

	for _, f := range cfg.Folders {
		got, err := scanFolder(ctx, cfg, f, old, &scanned, onScan)
		if err != nil {
			return scanResult{}, err
		}
		skipped += got.skipped
		refused = append(refused, got.refused...)
		if got.unavailable != "" {
			logx.Warn("watch", "%q: %s; its files stay as they were until it can be read", f.Name, got.unavailable)
			unavailable = append(unavailable, f.Name)
			unreadable = append(unreadable, "/"+f.Name)
			for rel, e := range old.Files {
				if strings.HasPrefix(e.FileID, f.ID+":") || strings.HasPrefix(rel, "/"+f.Name+"/") {
					snapshot[rel] = e
					kept[rel] = true
				}
			}
			continue
		}
		unreadable = append(unreadable, got.unreadable...)
		for rel, e := range got.snapshot {
			snapshot[rel] = e
			if got.kept[rel] {
				kept[rel] = true
			}
		}
	}

	if len(unavailable) == len(cfg.Folders) {
		return scanResult{
			skip:        "none of its folders can be read: " + strings.Join(unavailable, ", "),
			skipped:     skipped,
			hadIndex:    hadIndex,
			scanTook:    time.Since(start).Round(time.Millisecond),
			unavailable: unavailable,
			unreadable:  unreadable,
		}, nil
	}

	c := diff(old.Files, snapshot, kept)
	refused = append(refused, c.refused...)
	sort.Slice(refused, func(i, j int) bool { return refused[i].path < refused[j].path })
	return scanResult{
		snapshot:    snapshot,
		added:       c.added,
		modified:    c.modified,
		deleted:     c.deleted,
		hadIndex:    hadIndex,
		scanTook:    time.Since(start).Round(time.Millisecond),
		skipped:     skipped,
		unavailable: unavailable,
		unreadable:  unreadable,
		refused:     refused,
	}, nil
}

type changes struct {
	added, modified, deleted []string
	refused                  []refusal
}

// diff compares a scan's snapshot with the index it had before. kept are the
// paths whose entries were carried over unread (a folder that couldn't be
// read): they are never new, changed or gone. It takes out of snapshot what
// this sync must not send:
//   - every name of a file but one: an identity goes once per sync;
//   - a path whose file has an identity another path had with another size
//     or time: a new file the system gave a deleted one's inode. The deleted
//     one goes as deleted now, the new one as new at the next scan, so the
//     deleted one's tags and notes never pass to it.
func diff(old, snapshot map[string]entry, kept map[string]bool) changes {
	var c changes

	byID := map[string][]string{}
	for rel, e := range snapshot {
		if e.FileID != "" {
			byID[e.FileID] = append(byID[e.FileID], rel)
		}
	}
	for _, paths := range byID {
		if len(paths) < 2 {
			continue
		}
		sort.Strings(paths)
		var read, unread []string
		for _, p := range paths {
			if kept[p] {
				unread = append(unread, p)
			} else {
				read = append(read, p)
			}
		}
		for _, p := range read[min(1, len(read)):] {
			c.refused = append(c.refused, refusal{p, "it is another name of " + read[0]})
			delete(snapshot, p)
		}
		if len(unread) == 0 {
			continue
		}
		for _, p := range unread[1:] {
			delete(snapshot, p)
		}
		if len(read) == 0 {
			continue
		}
		if was, now := snapshot[unread[0]], snapshot[read[0]]; was.Size == now.Size && was.ModUnix == now.ModUnix {
			delete(snapshot, unread[0])
		} else {
			logx.Debug("watch", "%q waits: its identity is still another file's, in a folder that can't be read", read[0])
			delete(snapshot, read[0])
		}
	}

	oldByID := map[string][]string{}
	for rel, e := range old {
		if e.FileID != "" {
			oldByID[e.FileID] = append(oldByID[e.FileID], rel)
		}
	}
	paths := make([]string, 0, len(snapshot))
	for rel := range snapshot {
		paths = append(paths, rel)
	}
	sort.Strings(paths)
	for _, rel := range paths {
		e := snapshot[rel]
		if kept[rel] || e.FileID == "" {
			continue
		}
		o, existed := old[rel]
		if existed && o.FileID == e.FileID {
			if o.Size != e.Size || o.ModUnix != e.ModUnix {
				c.modified = append(c.modified, rel)
			}
			continue
		}
		moved, reused := false, false
		for _, from := range oldByID[e.FileID] {
			if from == rel {
				continue
			}
			if was := old[from]; was.Size == e.Size && was.ModUnix == e.ModUnix {
				moved = true
				logx.Debug("watch", "move detected: %q -> %q (file-ID %s)", from, rel, e.FileID)
			} else {
				reused = true
			}
		}
		if reused && !moved {
			logx.Debug("watch", "%q holds a file new to the identity %s: sending it at the next scan", rel, e.FileID)
			delete(snapshot, rel)
			continue
		}
		c.added = append(c.added, rel)
	}

	present := make(map[string]bool, len(snapshot))
	for _, e := range snapshot {
		present[e.FileID] = true
	}
	for id := range oldByID {
		if !present[id] {
			c.deleted = append(c.deleted, id)
		}
	}
	sort.Strings(c.deleted)
	return c
}

type folderScan struct {
	snapshot map[string]entry
	// kept are the paths whose entries come from the index, unread.
	kept       map[string]bool
	unreadable []string
	refused    []refusal
	skipped    int
	// readable counts the files it did read.
	readable    int
	unavailable string // why it can't be read now; "" when it was
}

// scanFolder walks one synced folder through its root (config.OpenRoot), so
// nothing it reads lies outside it, staying on its own filesystem. A folder
// inside it that can't be read keeps its files as the index had them.
func scanFolder(ctx context.Context, cfg config.Config, f config.Folder, old index, scanned *int, onScan func(int)) (folderScan, error) {
	out := folderScan{snapshot: map[string]entry{}, kept: map[string]bool{}}
	root, err := cfg.OpenRoot(f)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			out.unavailable = fmt.Sprintf("%s isn't there", f.Path)
		} else {
			out.unavailable = err.Error()
		}
		return out, nil
	}
	defer root.Close()

	w := &walker{ctx: ctx, cfg: cfg, f: f, old: old, root: root, out: &out, scanned: scanned, onScan: onScan}
	if info, err := root.Stat("."); err == nil {
		w.dev, w.devOK = platform.DeviceOf(info)
	}
	if err := w.dir("/"+f.Name, ".", ""); err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		out.unavailable = fmt.Sprintf("%s can't be read: %v", f.Path, err)
		return out, nil
	}

	if len(out.unreadable) > 0 {
		under := make(map[string]bool, len(out.unreadable))
		for _, p := range out.unreadable {
			under[p] = true
		}
		for rel, e := range old.Files {
			if _, ok := out.snapshot[rel]; ok {
				continue
			}
			for p := path.Dir(rel); p != "/" && p != "."; p = path.Dir(p) {
				if under[p] {
					out.snapshot[rel] = e
					out.kept[rel] = true
					break
				}
			}
		}
	}
	// A folder that is there with nothing readable in it but entries it
	// couldn't read is a permissions problem (or macOS's protection), not an
	// empty folder: treating it as empty would take its files out of Files.
	if out.readable == 0 && out.skipped > 0 {
		out.unavailable = fmt.Sprintf("%s has %d unreadable entr%s and no readable files — check its permissions", f.Path, out.skipped, plural(out.skipped, "y", "ies"))
	}
	return out, nil
}

type walker struct {
	ctx     context.Context
	cfg     config.Config
	f       config.Folder
	old     index
	root    *os.Root
	out     *folderScan
	scanned *int
	onScan  func(int)
	dev     uint64
	devOK   bool
}

type subfolder struct {
	rel, at, id string
}

// dir reads the folder at (relative to the root) whose Files path is rel. id
// is the identity its parent's listing gave it, "" for the root: a folder
// that is something else once opened (swapped for a link meanwhile) isn't
// read. Each folder is closed before those inside it are opened, so a deep
// tree holds one open folder at a time.
func (w *walker) dir(rel, at, id string) error {
	d, err := w.root.Open(at)
	if err != nil {
		return err
	}
	if id != "" {
		if got, err := platform.IDOf(d); err != nil || got != id {
			d.Close()
			return errors.New("it changed while it was read")
		}
	}
	entries, err := d.ReadDir(-1)
	if err != nil {
		d.Close()
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	var subs []subfolder
	for _, e := range entries {
		if w.ctx.Err() != nil {
			d.Close()
			return w.ctx.Err()
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") && !w.cfg.IncludeHidden {
			continue
		}
		child := rel + "/" + name
		st, err := platform.StatAt(d, e, e.IsDir())
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			w.out.skipped++
			logx.Debug("watch", "skipping %q: %v", child, err)
			if e.IsDir() {
				w.out.unreadable = append(w.out.unreadable, child)
			} else {
				w.keep(child)
			}
			continue
		}
		switch {
		case st.Mode.IsDir():
			if w.devOK && st.DevOK && st.Dev != w.dev {
				logx.Debug("watch", "not crossing into %q: another filesystem", child)
				continue
			}
			if why := pathRefusal(child); why != "" {
				w.out.refused = append(w.out.refused, refusal{child + "/", why})
				continue
			}
			subs = append(subs, subfolder{child, filepath.Join(at, name), st.ID})
		case st.Mode.IsRegular():
			w.file(d, e, st, child)
		}
	}
	d.Close()

	for _, s := range subs {
		if err := w.dir(s.rel, s.at, s.id); err != nil {
			if w.ctx.Err() != nil {
				return w.ctx.Err()
			}
			w.out.skipped++
			w.out.unreadable = append(w.out.unreadable, s.rel)
			if path.Dir(s.rel) == "/"+w.f.Name {
				logx.Warn("watch", "cannot read %q: %v; its files stay as they were until it can be read", s.rel, err)
			} else {
				logx.Debug("watch", "cannot read %q: %v; its files stay as they were", s.rel, err)
			}
		}
	}
	return nil
}

func (w *walker) file(d *os.File, e fs.DirEntry, st platform.EntryStat, rel string) {
	// Count every regular file and report the running total — drives the
	// setup's live "files scanned" counter.
	*w.scanned++
	if w.onScan != nil {
		w.onScan(*w.scanned)
	}
	w.out.readable++
	if runtime.GOOS != "windows" && st.Links > 1 {
		w.out.refused = append(w.out.refused, refusal{rel, "it has other names (hard links)"})
		return
	}

	// Unchanged since last scan: reuse the cached record (keeps Windows
	// steady-state stat-only). Where the stat gave the identity, it must be
	// the same file too, not another put in its place.
	en, ok := w.old.Files[rel]
	due := ok && recheckDue(rel, en.FileID)
	if !ok || en.Size != st.Size || en.ModUnix != st.ModTime.Unix() || en.MIME == "" || !strings.HasPrefix(en.FileID, w.f.ID+":") ||
		st.ID != "" && en.FileID != Identity(w.f, st.ID) || due {
		if st.ID == "" {
			withID, err := platform.StatAt(d, e, true)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				return
			case err != nil:
				logx.Debug("watch", "file-ID unavailable for %q: %v", rel, err)
			case !withID.Mode.IsRegular():
				w.out.refused = append(w.out.refused, refusal{rel, "it isn't a plain file"})
				return
			default:
				st = withID
			}
		}
		if due && st.ID != "" && Identity(w.f, st.ID) == en.FileID {
			recheckDone(rel)
		}
		en = entry{Size: st.Size, ModUnix: st.ModTime.Unix(), FileID: Identity(w.f, st.ID), MIME: utils.MIMEByExt(e.Name())}
	}
	if why := entryRefusal(rel, en); why != "" {
		w.out.refused = append(w.out.refused, refusal{rel, why})
		return
	}
	w.out.snapshot[rel] = en
}

// keep carries over what the index had at rel, a file that couldn't be read.
func (w *walker) keep(rel string) {
	if prev, ok := w.old.Files[rel]; ok && strings.HasPrefix(prev.FileID, w.f.ID+":") {
		w.out.snapshot[rel] = prev
		w.out.kept[rel] = true
	}
}

const maxPath = 4092

// pathRefusal is why ViaVeritas would refuse rel as a path, "" when it takes it.
func pathRefusal(rel string) string {
	switch {
	case !utils.CleanPath(rel) || rel == "/":
		return "its path holds a control character, a backslash or a name ViaVeritas can't take"
	case utils.UTF16Len(rel) > maxPath:
		return fmt.Sprintf("its path is longer than %d characters", maxPath)
	}
	return ""
}

// entryRefusal is why ViaVeritas would refuse the file at rel, "" when it
// takes it: the bounds of its sync's fields.
func entryRefusal(rel string, e entry) string {
	if why := pathRefusal(rel); why != "" {
		return why
	}
	switch name := path.Base(rel); {
	case utils.UTF16Len(name) > 255:
		return "its name is longer than 255 characters"
	case e.MIME == "" || len(e.MIME) > 255:
		return "its type can't be told"
	case e.FileID == "" || len(e.FileID) > 128:
		return "its identity can't be read"
	case e.Size < 0:
		return "its size can't be read"
	}
	return ""
}

// Identity is a file's id as ViaVeritas knows it: its folder's id and its
// inode (file index on Windows), the device left out, as the folder fixes it
// and a remounted drive may change it. key is the OS identity, "<dev>:<ino>".
func Identity(f config.Folder, key string) string {
	if key == "" {
		return ""
	}
	_, ino, found := strings.Cut(key, ":")
	if !found {
		ino = key
	}
	return f.ID + ":" + ino
}
