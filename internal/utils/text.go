package utils

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// IsControl reports a control character: C0, DEL or C1.
func IsControl(r rune) bool { return r < 0x20 || (r >= 0x7f && r <= 0x9f) }

// Printable writes each control character of s but tab (and newline, when
// lines) as a visible escape (\r, \x1b, \u0085), and the line and paragraph
// separators too, so text from elsewhere can't move a terminal's cursor or
// start a line of its own.
func Printable(s string, lines bool) string {
	clean := true
	for _, r := range s {
		if escaped(r, lines) || r == utf8.RuneError {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case escaped(r, lines):
			b.WriteString(escape(r))
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

func escaped(r rune, lines bool) bool {
	if r == '\t' || (lines && r == '\n') {
		return false
	}
	return IsControl(r) || r == 0x2028 || r == 0x2029
}

func escape(r rune) string {
	switch r {
	case '\n':
		return `\n`
	case '\r':
		return `\r`
	}
	if r < 0x80 {
		return fmt.Sprintf(`\x%02x`, r)
	}
	return fmt.Sprintf(`\u%04x`, r)
}

// CleanPath reports whether p is a path as ViaVeritas and the bridge write
// them: "/" and names joined by single slashes, none of them "." or "..",
// without a backslash or a control character. "/" alone is the top.
func CleanPath(p string) bool {
	if p == "/" {
		return true
	}
	if !strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || !utf8.ValidString(p) || strings.ContainsRune(p, '\\') {
		return false
	}
	for _, r := range p {
		if IsControl(r) {
			return false
		}
	}
	for _, seg := range strings.Split(p[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// UTF16Len is the length of s in UTF-16 code units, as JavaScript counts a
// string's length.
func UTF16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}
