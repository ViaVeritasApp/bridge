// Package commands carries out the changes the API asks for through the
// gateway: moving, renaming and deleting what it synced. The API has checked the
// member's access to every file first; here each path must be one the scan
// synced, everything is done through its synced folder's root (so no link
// leads out of it) and nothing is overwritten. index.txt is left as it was: the scan that
// follows at once finds the change and syncs it, so Files catches up even when
// the API never got the answer (it gave up waiting, or the connection dropped).
// When it did get it and changed Files already, that sync changes nothing.
package commands

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"bridge/internal/config"
	"bridge/internal/files"
	"bridge/internal/logx"
	"bridge/internal/utils"
	"bridge/internal/watch"
)

// Move renames a file, or with Dir a folder and everything in it. Paths are
// root-relative with forward slashes ("/Scans/a.pdf", "/Scans").
type Move struct {
	From string `json:"from"`
	To   string `json:"to"`
	Dir  bool   `json:"dir,omitempty"`
}

// Command is what the API sends: a batch of moves or of file deletions, then,
// with Prune, the folders left empty under that one are removed.
type Command struct {
	ID    string   `json:"id"`
	Type  string   `json:"type"`
	Moves []Move   `json:"moves,omitempty"`
	Paths []string `json:"paths,omitempty"`
	Prune string   `json:"prune,omitempty"`
}

// Item is the outcome for one move (keyed by its From) or deletion.
type Item struct {
	Path    string `json:"path"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"` // not_found, exists, invalid, failed
	Message string `json:"message,omitempty"`
}

type Result struct {
	Items []Item `json:"items"`
}

const (
	errNotFound = "not_found"
	errExists   = "exists"
	errInvalid  = "invalid"
	errFailed   = "failed"
)

// A command the API resends (the connection dropped before the answer arrived) is
// answered as before rather than run twice.
var done = struct {
	mu      sync.Mutex
	order   []string
	results map[string]Result
}{results: map[string]Result{}}

const remember = 64

// A message goes back with each item that failed; long ones are cut, so a
// batch's answer stays well under the gateway's frame limit.
const maxMessage = 200

// Run carries out cmd and answers what happened to each item.
func Run(cfg config.Config, cmd Command) Result {
	if cmd.ID != "" {
		done.mu.Lock()
		r, seen := done.results[cmd.ID]
		done.mu.Unlock()
		if seen {
			return r
		}
	}

	var r Result
	watch.Exclusive(func() { r = run(config.LoadOr(cfg), cmd) })

	if cmd.ID != "" {
		done.mu.Lock()
		done.results[cmd.ID] = r
		done.order = append(done.order, cmd.ID)
		if len(done.order) > remember {
			delete(done.results, done.order[0])
			done.order = done.order[1:]
		}
		done.mu.Unlock()
	}
	return r
}

func run(cfg config.Config, cmd Command) Result {
	items := []Item{}
	refuse := ""
	switch {
	case !cfg.Allows(config.FeatureFiles):
		refuse = "files are switched off on this computer"
	case !cfg.PortalAllows(config.FeatureFiles):
		refuse = "files are switched off for this bridge in ViaVeritas"
	case len(cfg.Folders) == 0:
		refuse = "no folder is synced"
	}
	if refuse != "" {
		for _, p := range targets(cmd) {
			items = append(items, Item{Path: p, Error: errFailed, Message: refuse})
		}
		return Result{Items: items}
	}

	switch cmd.Type {
	case "move":
		done := 0
		for _, m := range cmd.Moves {
			item := move(cfg, m)
			items = append(items, item)
			if item.OK {
				done++
			}
		}
		logx.Ok("commands", "move: %d of %d done", done, len(cmd.Moves))
	case "delete":
		done := 0
		for _, p := range cmd.Paths {
			item := remove(cfg, p)
			items = append(items, item)
			if item.OK {
				done++
			}
		}
		logx.Ok("commands", "delete: %d of %d gone", done, len(cmd.Paths))
	default:
		for _, p := range targets(cmd) {
			items = append(items, Item{Path: p, Error: errInvalid, Message: "unknown command " + cmd.Type})
		}
		return Result{Items: items}
	}

	if cmd.Prune != "" {
		prune(cfg, cmd.Prune)
	}
	watch.Nudge()
	return Result{Items: items}
}

func move(cfg config.Config, m Move) Item {
	item := Item{Path: m.From}
	if !utils.CleanPath(m.From) || !utils.CleanPath(m.To) {
		return fail(item, errInvalid, errors.New("not a path as Files writes them"))
	}
	fromFolder, fromInner, err := cfg.SplitPath(m.From)
	if errors.Is(err, config.ErrUnknownFolder) {
		return fail(item, errNotFound, err)
	}
	if err != nil {
		return fail(item, errInvalid, err)
	}
	toFolder, toInner, err := cfg.SplitPath(m.To)
	if err != nil {
		return fail(item, errInvalid, fmt.Errorf("outside the synced folders: %w", err))
	}
	// Each synced folder may be on a disk of its own.
	if fromFolder.ID != toFolder.ID {
		return fail(item, errInvalid, fmt.Errorf("it stays in %q: a file doesn't move to another synced folder", fromFolder.Name))
	}
	if fromInner == "/" || toInner == "/" {
		return fail(item, errInvalid, errors.New("a synced folder is renamed or removed in the bridge itself"))
	}
	if m.Dir && strings.HasPrefix(foldCase(m.To)+"/", foldCase(m.From)+"/") {
		return fail(item, errInvalid, errors.New("a folder cannot move into itself"))
	}
	// The scan leaves out names that start with a dot: what moved under one would
	// vanish from Files while it stays on disk.
	if !cfg.IncludeHidden && hidden(m.To) {
		return fail(item, errInvalid, errors.New("names starting with a dot aren't synced"))
	}
	if err := nameAllowed(toInner); err != nil {
		return fail(item, errInvalid, err)
	}
	// Only what the scan synced is moved, as it synced it.
	if m.Dir && !watch.IndexHolds(m.From) || !m.Dir && !indexed(m.From) {
		return fail(item, errNotFound, errors.New("it isn't among the synced files"))
	}

	place, err := files.Open(cfg, m.From)
	if err != nil {
		return fail(item, errFailed, err)
	}
	defer place.Close()
	root, from, to := place.Root, place.Inner, filepath.FromSlash(strings.TrimPrefix(toInner, "/"))

	info, err := root.Lstat(from)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fail(item, errNotFound, err)
		}
		return fail(item, errFailed, err)
	}
	if m.Dir != info.IsDir() || (!m.Dir && !info.Mode().IsRegular()) {
		return fail(item, errInvalid, errors.New("not the kind of item expected"))
	}

	// A name that differs only in case is the same entry on a case-insensitive
	// disk (macOS, Windows): renaming it is allowed.
	if existing, err := root.Lstat(to); err == nil {
		if !os.SameFile(info, existing) {
			return fail(item, errExists, errors.New("something by that name is there already"))
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fail(item, errFailed, err)
	}

	if dir := filepath.Dir(to); dir != "." {
		switch err := foldersAsWritten(root, dir); {
		case errors.Is(err, errOtherCapitals):
			return fail(item, errInvalid, err)
		case err != nil:
			return fail(item, errFailed, err)
		}
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return fail(item, errFailed, err)
		}
	}
	if err := root.Rename(from, to); err != nil {
		return fail(item, errFailed, err)
	}
	item.OK = true
	return item
}

func remove(cfg config.Config, rel string) Item {
	item := Item{Path: rel}
	if !utils.CleanPath(rel) {
		return fail(item, errInvalid, errors.New("not a path as Files writes them"))
	}
	_, inner, err := cfg.SplitPath(rel)
	if errors.Is(err, config.ErrUnknownFolder) {
		return fail(item, errNotFound, err)
	}
	if err != nil {
		return fail(item, errInvalid, err)
	}
	if inner == "/" {
		return fail(item, errInvalid, errors.New("a synced folder is removed in the bridge itself"))
	}
	if !indexed(rel) {
		if watch.IndexHolds(rel) {
			return fail(item, errInvalid, errors.New("only files are deleted"))
		}
		return fail(item, errNotFound, errors.New("it isn't among the synced files"))
	}
	place, err := files.Open(cfg, rel)
	if err != nil {
		return fail(item, errFailed, err)
	}
	defer place.Close()
	info, err := place.Root.Lstat(place.Inner)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fail(item, errNotFound, err)
		}
		return fail(item, errFailed, err)
	}
	if !info.Mode().IsRegular() {
		return fail(item, errInvalid, errors.New("only files are deleted"))
	}
	if err := removeFile(place.Root, place.Inner); err != nil {
		return fail(item, errFailed, err)
	}
	item.OK = true
	return item
}

// prune removes the folders left empty in rel and under it, deepest first,
// rel too, never a synced folder itself. A folder still holding anything (a
// hidden or unsynced file) stays.
func prune(cfg config.Config, rel string) {
	place, err := files.Open(cfg, rel)
	if err != nil {
		return
	}
	defer place.Close()
	if place.Inner == "." {
		return
	}
	var dirs []string
	var walk func(at string)
	walk = func(at string) {
		if info, err := place.Root.Lstat(at); err != nil || !info.IsDir() {
			return
		}
		d, err := place.Root.Open(at)
		if err != nil {
			return
		}
		entries, _ := d.ReadDir(-1)
		d.Close()
		dirs = append(dirs, at)
		for _, e := range entries {
			if e.IsDir() {
				walk(filepath.Join(at, e.Name()))
			}
		}
	}
	walk(place.Inner)
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, d := range dirs {
		_ = removeEmptyDir(place.Root, d) // fails on a folder that isn't empty, which stays
	}
}

var errOtherCapitals = errors.New("a folder by that name is there already with other capitals")

// foldersAsWritten refuses a destination whose folders are on disk under other
// capitals: on a case-insensitive disk the item would land in that folder while
// Files names it as the move wrote it.
func foldersAsWritten(root *os.Root, dir string) error {
	parent := "."
	for _, name := range strings.Split(dir, string(filepath.Separator)) {
		next := filepath.Join(parent, name)
		if _, err := root.Lstat(next); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		found, err := hasEntry(root, parent, name)
		if err != nil {
			return err
		}
		if !found {
			return errOtherCapitals
		}
		parent = next
	}
	return nil
}

func hasEntry(root *os.Root, dir, name string) (bool, error) {
	f, err := root.Open(dir)
	if err != nil {
		return false, err
	}
	defer f.Close()
	for {
		names, err := f.Readdirnames(256)
		for _, n := range names {
			if n == name {
				return true, nil
			}
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}

func indexed(rel string) bool {
	_, _, _, _, _, ok := watch.LookupIndex(rel)
	return ok
}

// foldCase is p as a disk that ignores case compares it.
func foldCase(p string) string {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.ToLower(p)
	}
	return p
}

func targets(cmd Command) []string {
	if cmd.Type == "move" {
		out := make([]string, len(cmd.Moves))
		for i, m := range cmd.Moves {
			out[i] = m.From
		}
		return out
	}
	return cmd.Paths
}

// hidden reports whether any part of a root-relative path starts with a dot.
func hidden(p string) bool {
	for _, part := range strings.Split(p, "/") {
		if strings.HasPrefix(part, ".") {
			return true
		}
	}
	return false
}

func fail(item Item, code string, err error) Item {
	item.Error = code
	item.Message = err.Error()
	if len(item.Message) > maxMessage {
		item.Message = item.Message[:maxMessage] + "…"
	}
	return item
}
