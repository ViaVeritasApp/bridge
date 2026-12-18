package remotefiles

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"time"

	"bridge/internal/protocol"
)

const (
	linux = runtime.GOOS == "linux"
	// grepMaxDepth: grep has no depth of its own to stop at.
	grepMaxDepth = 64
	grepLineMax  = 1000
	grepScanMax  = 1 << 20
	grepTimeout  = protocol.FindTimeout
	readDirBatch = 512
)

// walker goes through the folders under a root, each opened from the one
// above it and never through a link, and stops when visit says so, when ctx is
// done or past its deadline.
type walker struct {
	ctx      context.Context
	deadline time.Time
	maxDepth int
	// visit sees each entry of the folder d, depth 1 being the root's own;
	// false stops the walk.
	visit     func(d *dirHandle, path string, e fs.DirEntry, depth int) bool
	stopped   bool
	truncated bool
}

func (w *walker) walk(d *dirHandle, depth int) {
	if w.stopped || skipDir(d.path) {
		return
	}
	f, err := d.entries()
	if err != nil {
		return
	}
	var subdirs []string
	for !w.stopped {
		batch, err := f.ReadDir(readDirBatch)
		for _, e := range batch {
			if w.ctx.Err() != nil || time.Now().After(w.deadline) {
				w.stopped, w.truncated = true, true
				break
			}
			if !w.visit(d, filepath.Join(d.path, e.Name()), e, depth) {
				w.stopped = true
				break
			}
			if e.IsDir() && depth < w.maxDepth {
				subdirs = append(subdirs, e.Name())
			}
		}
		if err != nil || len(batch) == 0 {
			break
		}
	}
	f.Close()
	for _, name := range subdirs {
		if w.stopped {
			return
		}
		sub, err := d.openDir(name)
		if err != nil {
			continue
		}
		w.walk(sub, depth+1)
		sub.close()
	}
}

func checkGlob(glob string) error {
	if _, err := path.Match(glob, ""); err != nil {
		return Refuse(protocol.CodeFileDenied, "The name pattern isn't a valid glob.")
	}
	return nil
}

func find(ctx context.Context, a protocol.FindArgs) (*protocol.FindResult, error) {
	root, err := cleanPath(a.Root)
	if err != nil {
		return nil, err
	}
	if err := checkGlob(a.Name); err != nil {
		return nil, err
	}
	if a.Type != "" && a.Type != protocol.TypeFile && a.Type != protocol.TypeDir {
		return nil, Refuse(protocol.CodeFileDenied, "The type must be file or dir.")
	}
	depth := a.MaxDepth
	if depth <= 0 {
		depth = protocol.FindDefaultDepth
	}
	depth = min(depth, protocol.FindMaxDepth)
	results := a.MaxResults
	if results <= 0 {
		results = protocol.FindDefaultResults
	}
	results = min(results, protocol.FindMaxResults)
	var since time.Time
	if a.ModifiedWithinMinutes != nil && *a.ModifiedWithinMinutes > 0 {
		since = time.Now().Add(-time.Duration(*a.ModifiedWithinMinutes) * time.Minute)
	}

	dir, err := openDirPath(root, false)
	if err != nil {
		return nil, err
	}
	defer dir.close()
	res := &protocol.FindResult{Matches: []protocol.FindMatch{}}
	size := 64
	w := &walker{ctx: ctx, deadline: time.Now().Add(protocol.FindTimeout), maxDepth: depth}
	w.visit = func(d *dirHandle, p string, e fs.DirEntry, _ int) bool {
		if res.Scanned == protocol.FindMaxEntries {
			w.truncated = true
			return false
		}
		res.Scanned++
		t := typeOf(e.Type())
		if a.Type != "" && t != a.Type {
			return true
		}
		if a.Name != "" {
			if ok, _ := path.Match(a.Name, e.Name()); !ok {
				return true
			}
		}
		fi, err := d.entryInfo(e)
		if err != nil {
			return true
		}
		if !since.IsZero() && fi.mtime.Before(since) {
			return true
		}
		if size += jsonLen(p) + 96; len(res.Matches) == results || size > answerBudget {
			w.truncated = true
			return false
		}
		res.Matches = append(res.Matches, protocol.FindMatch{Path: p, Type: typeOf(fi.mode), Size: fi.size, MTime: fi.mtime.UTC()})
		return true
	}
	w.walk(dir, 1)
	res.Truncated = w.truncated
	return res, nil
}

func grep(ctx context.Context, a protocol.GrepArgs) (*protocol.GrepResult, error) {
	root, err := cleanPath(a.Root)
	if err != nil {
		return nil, err
	}
	expr := a.Pattern
	if a.IgnoreCase {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil || a.Pattern == "" {
		return nil, Refuse(protocol.CodeFileDenied, "The pattern isn't a valid regular expression (RE2 syntax).")
	}
	if err := checkGlob(a.Glob); err != nil {
		return nil, err
	}
	g := &grepper{
		re:      re,
		context: min(max(a.Context, 0), protocol.GrepMaxContext),
		max:     a.MaxMatches,
		res:     &protocol.GrepResult{Matches: []protocol.GrepMatch{}},
		size:    64,
	}
	if g.max <= 0 {
		g.max = protocol.GrepDefaultMatches
	}
	g.max = min(g.max, protocol.GrepMaxMatches)

	if !isTop(root) {
		d, name, err := entry(root)
		if err != nil {
			return nil, err
		}
		fi, err := d.lstat(name)
		if err != nil {
			d.close()
			return nil, err
		}
		if typeOf(fi.mode) != protocol.TypeDir {
			defer d.close()
			if err := wantRegular(fi.mode); err != nil {
				return nil, err
			}
			if fi.size > textMaxBytes {
				return nil, Refuse(protocol.CodeFileTooLarge, "The file is too large to search.")
			}
			binary, err := g.file(ctx, d, name, root, fi)
			if err != nil {
				return nil, err
			}
			if binary {
				return nil, Refuse(protocol.CodeFileBinary, "The file is binary, not text.")
			}
			return g.res, nil
		}
		d.close()
	}
	dir, err := openDirPath(root, false)
	if err != nil {
		return nil, err
	}
	defer dir.close()

	w := &walker{ctx: ctx, deadline: time.Now().Add(grepTimeout), maxDepth: grepMaxDepth}
	w.visit = func(d *dirHandle, p string, e fs.DirEntry, _ int) bool {
		if !e.Type().IsRegular() {
			return true
		}
		if a.Glob != "" {
			if ok, _ := path.Match(a.Glob, e.Name()); !ok {
				return true
			}
		}
		fi, err := d.lstat(e.Name())
		if err != nil || !fi.mode.IsRegular() || fi.size > textMaxBytes {
			return true
		}
		if g.res.FilesScanned == protocol.GrepMaxFiles {
			w.truncated = true
			return false
		}
		_, _ = g.file(ctx, d, e.Name(), p, fi)
		return !g.full
	}
	w.walk(dir, 1)
	g.res.Truncated = g.res.Truncated || w.truncated
	return g.res, nil
}

type grepper struct {
	re      *regexp.Regexp
	context int
	max     int
	res     *protocol.GrepResult
	full    bool
	// size is what res weighs as JSON so far.
	size int
}

// awaiting is a match (its index in res.Matches) still taking the lines after it.
type awaiting struct {
	i    int
	left int
}

// file searches the file name in d, line by line, skipped when it is binary.
// A line longer than grepScanMax is searched in its first grepScanMax bytes.
func (g *grepper) file(ctx context.Context, d *dirHandle, name, p string, fi *finfo) (binary bool, err error) {
	f, err := d.openRead(name, fi)
	if err != nil {
		return false, err
	}
	defer f.Close()
	g.res.FilesScanned++
	br := bufio.NewReaderSize(ctxReader{ctx, io.LimitReader(f, textMaxBytes)}, 64<<10)
	head, err := br.Peek(sniffBytes)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
		return false, err
	}
	if looksBinary(head) {
		return true, nil
	}
	var (
		before  = make([]string, 0, g.context)
		waiting []awaiting
		line    []byte
	)
	for n := 1; ; n++ {
		var ok bool
		line, ok, err = readLine(br, line[:0])
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
		if len(waiting) > 0 {
			text := grepLine(line)
			kept := waiting[:0]
			for _, a := range waiting {
				if g.size += jsonLen(text) + 1; g.size > answerBudget {
					g.res.Truncated, g.full = true, true
					return false, nil
				}
				g.res.Matches[a.i].After = append(g.res.Matches[a.i].After, text)
				if a.left--; a.left > 0 {
					kept = append(kept, a)
				}
			}
			waiting = kept
		}
		if g.re.Match(line) {
			m := protocol.GrepMatch{Path: p, Line: n, Text: grepLine(line), Before: append([]string{}, before...), After: []string{}}
			cost := jsonLen(p) + jsonLen(m.Text) + 64
			for _, b := range m.Before {
				cost += jsonLen(b) + 1
			}
			if len(g.res.Matches) == g.max || g.size+cost > answerBudget {
				g.res.Truncated, g.full = true, true
				return false, nil
			}
			g.size += cost
			g.res.Matches = append(g.res.Matches, m)
			if g.context > 0 {
				waiting = append(waiting, awaiting{i: len(g.res.Matches) - 1, left: g.context})
			}
		}
		if g.context > 0 {
			if len(before) == g.context {
				before = append(before[:0], before[1:]...)
			}
			before = append(before, grepLine(line))
		}
	}
}

// readLine reads one line from br into buf, without its newline, keeping at
// most grepScanMax bytes of it. ok is false at the end, once nothing is left.
func readLine(br *bufio.Reader, buf []byte) (line []byte, ok bool, err error) {
	read := false
	for {
		chunk, err := br.ReadSlice('\n')
		read = read || len(chunk) > 0
		if room := grepScanMax - len(buf); room > 0 {
			buf = append(buf, chunk[:min(len(chunk), room)]...)
		}
		switch {
		case err == nil:
			return bytes.TrimSuffix(buf, []byte("\n")), true, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			return buf, read, nil
		}
		return nil, false, err
	}
}

func grepLine(l []byte) string {
	return cutText(string(bytes.TrimSuffix(l, []byte("\r"))), grepLineMax)
}
