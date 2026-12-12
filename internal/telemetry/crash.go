package telemetry

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
)

// Begin is the service starting: a crash's trace the run before left is kept
// as a crash, then the start, saying how the run before ended (after: clean, a
// crash, or unclean when it stopped without saying so: a power cut, a kill).
// From now on, the Go runtime writes a fatal error's trace to crash.log in dir.
func (s *Store) Begin(dir string) {
	crash := filepath.Join(dir, "crash.log")
	running := filepath.Join(dir, "running")

	after := "clean"
	if trace, err := os.ReadFile(crash); err == nil && len(strings.TrimSpace(string(trace))) > 0 {
		s.Record(Crashed, map[string]any{"trace": Redact(string(trace))})
		after = "crash"
	} else if _, err := os.Stat(running); err == nil {
		after = "unclean"
	}
	s.Record(Started, map[string]any{"after": after})
	_ = os.WriteFile(running, []byte(strconv.Itoa(os.Getpid())), 0o600)

	f, err := os.OpenFile(crash, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return
	}
	// The runtime keeps its own copy of the descriptor.
	_ = debug.SetCrashOutput(f, debug.CrashOptions{})
	_ = f.Close()
}

// End is the service stopping on purpose: reason is "stopped", or "update"
// when it ends to start again as the version just put in place.
func (s *Store) End(dir, reason string) {
	s.Record(Stopped, map[string]any{"reason": reason})
	if err := os.Remove(filepath.Join(dir, "running")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
}

// goSource ends the path of a Go source file, as a trace names it.
var goSource = regexp.MustCompile(`\.go(?:$|[:\s])`)

// Redact takes the paths of the computer out of a text: a Go source file keeps
// its package folder and name (where in the bridge it happened), anything else
// becomes <path>. A path may hold spaces, so it runs to what ends one in a
// message (": ", a quote, the end of the line). An address on the web stays.
func Redact(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); {
		n := pathAt(text, i)
		if n == 0 {
			out.WriteByte(text[i])
			i++
			continue
		}
		end := pathEnd(text, i+n)
		if loc := goSource.FindStringIndex(text[i:end]); loc != nil {
			out.WriteString(redactGo(text[i : i+loc[0]+3]))
			i += loc[0] + 3
			continue
		}
		out.WriteString("<path>")
		i = end
	}
	return out.String()
}

// pathAt is the length of what starts a path of the computer at i (a drive, a
// share, a slash), or 0. "https://host/x" is the path of an address, and
// "bridge/internal/x.go" a relative one: only a path that starts a word is the
// computer's.
func pathAt(text string, i int) int {
	if i > 0 && inWord(text[i-1]) {
		return 0
	}
	next := func(j int) bool { return j < len(text) && !endsPath(text, j) && text[j] != ' ' }
	c := text[i]
	switch {
	case isLetter(c) && i+2 < len(text) && text[i+1] == ':' && isSep(text[i+2]):
		return 3
	case c == '/' && i > 0 && text[i-1] == ':' && i+1 < len(text) && text[i+1] == '/':
		return 0
	case isSep(c) && next(i+1):
		return 1
	}
	return 0
}

// pathEnd is where the path from i ends.
func pathEnd(text string, i int) int {
	for ; i < len(text) && !endsPath(text, i); i++ {
	}
	return i
}

func endsPath(text string, i int) bool {
	switch text[i] {
	case '\n', '\r', '\t', '"', '\'', '`', '<', '>', '|', '*', '?':
		return true
	case ':':
		return i+1 == len(text) || text[i+1] == ' '
	}
	return false
}

func isSep(c byte) bool    { return c == '/' || c == '\\' }
func isLetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

func redactGo(p string) string {
	parts := strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	return strings.Join(parts, "/")
}

func inWord(c byte) bool {
	return c == '/' || c == '\\' || c == '.' || c == '_' || c == '-' ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}
