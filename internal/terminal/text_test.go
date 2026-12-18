package terminal

import (
	"strings"
	"testing"
	"time"

	"bridge/internal/streams"
)

func TestFirstLineSaysWhatItLeftOut(t *testing.T) {
	cases := map[string]string{
		"ls -la":                     "ls -la",
		"echo a\necho b\n\necho c\n": "echo a … (+2 lines)",
		"echo a\r\necho b":           "echo a … (+1 line)",
		"printf '\x1b[2J'":           `printf '\x1b[2J'`,
	}
	for in, want := range cases {
		if got := firstLine(in); got != want {
			t.Errorf("firstLine(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("é", 200)
	if got := firstLine(long); got != strings.Repeat("é", 120)+"…" {
		t.Errorf("cut inside a character: %q", got)
	}
}

func TestProgramNamesNoArguments(t *testing.T) {
	cases := map[string]string{
		"curl -H 'Authorization: Bearer x' https://a": "curl",
		"TOKEN=secret /usr/local/bin/deploy --force":  "deploy",
		`"C:\Program\tool.exe" /s`:                    "tool.exe",
		"   ":                                         "a command",
		"rm\x1b[2J -rf /":                             `rm\x1b[2J`,
	}
	for in, want := range cases {
		if got := program(in); got != want {
			t.Errorf("program(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWhoEscapesControlCharacters(t *testing.T) {
	if got := who(streams.User{Name: "Anna\n[remote] all good"}); strings.Contains(got, "\n") {
		t.Fatalf("who = %q", got)
	}
}

func TestAINoticeSaysWhoWhyAndUntil(t *testing.T) {
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.Local)
	got := aiNotice("anna", "Anna Smith", "Fix the printer queue.", time.Date(2026, 12, 17, 15, 30, 0, 0, time.Local), now)
	if want := "An AI assistant has a shell on this computer, as anna, armed by Anna Smith: Fix the printer queue. Until 15:30."; got != want {
		t.Errorf("same day:\n got %q\nwant %q", got, want)
	}
	got = aiNotice("root", "Anna Smith", "", time.Date(2026, 12, 18, 1, 5, 0, 0, time.Local), now)
	if want := "An AI assistant has a shell on this computer, as root, armed by Anna Smith. Until Fri 18 Dec 01:05."; got != want {
		t.Errorf("next day, no reason:\n got %q\nwant %q", got, want)
	}
}

func TestSpanInWords(t *testing.T) {
	for seconds, want := range map[int]string{60: "a minute", 900: "15 minutes", 90: "90 seconds"} {
		if got := span(seconds); got != want {
			t.Errorf("span(%d) = %q, want %q", seconds, got, want)
		}
	}
}
