package protocol

import (
	"strings"
	"testing"
	"time"
)

func validShell() AIShellParams {
	return AIShellParams{
		SessionID: "0b9f6d1e-6a51-4c3e-9b55-6f1d0d3a2b7c", ArmedBy: "  Anna Smith ", Reason: " Fix the printer queue ",
		EndsAt: time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC), WindowSeconds: 3600, IdleSeconds: 900, MaxOutputBytes: 4 << 20,
	}
}

func TestAIShellParamsCheck(t *testing.T) {
	p := validShell()
	if err := p.Check(); err != nil {
		t.Fatalf("valid params refused: %v", err)
	}
	if p.ArmedBy != "Anna Smith" || p.Reason != "Fix the printer queue" {
		t.Fatalf("not trimmed: %q %q", p.ArmedBy, p.Reason)
	}
	empty := validShell()
	empty.ArmedBy, empty.Reason = "", ""
	if err := empty.Check(); err != nil {
		t.Fatalf("no name and no reason refused: %v", err)
	}
	longest := validShell()
	longest.WindowSeconds, longest.IdleSeconds, longest.MaxOutputBytes = AIWindowMaxSeconds, AIIdleMinSeconds, AIOutputMaxBytes
	longest.Reason, longest.ArmedBy = strings.Repeat("é", AIReasonMax), strings.Repeat("a", AIArmedByMax)
	if err := longest.Check(); err != nil {
		t.Fatalf("the limits themselves refused: %v", err)
	}

	bad := map[string]func(*AIShellParams){
		"no session id":      func(p *AIShellParams) { p.SessionID = " " },
		"long session id":    func(p *AIShellParams) { p.SessionID = strings.Repeat("a", AISessionIDMax+1) },
		"no end":             func(p *AIShellParams) { p.EndsAt = time.Time{} },
		"no window":          func(p *AIShellParams) { p.WindowSeconds = 0 },
		"window too long":    func(p *AIShellParams) { p.WindowSeconds = AIWindowMaxSeconds + 1 },
		"idle too short":     func(p *AIShellParams) { p.IdleSeconds = AIIdleMinSeconds - 1 },
		"no budget":          func(p *AIShellParams) { p.MaxOutputBytes = 0 },
		"budget too large":   func(p *AIShellParams) { p.MaxOutputBytes = AIOutputMaxBytes + 1 },
		"reason too long":    func(p *AIShellParams) { p.Reason = strings.Repeat("é", AIReasonMax+1) },
		"name too long":      func(p *AIShellParams) { p.ArmedBy = strings.Repeat("a", AIArmedByMax+1) },
		"escape in a reason": func(p *AIShellParams) { p.Reason = "ok\x1b[2J" },
		"line in a name":     func(p *AIShellParams) { p.ArmedBy = "Anna\nroot" },
		"separator":          func(p *AIShellParams) { p.Reason = "a\u2028b" },
		"broken UTF-8":       func(p *AIShellParams) { p.Reason = "a\xffb" },
	}
	for name, change := range bad {
		p := validShell()
		change(&p)
		if p.Check() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAIExecParamsCheck(t *testing.T) {
	cases := map[AIExecParams]bool{
		{SessionID: "s", Command: "uptime", TimeoutSeconds: 1}:                            true,
		{SessionID: "s", Command: "uptime", TimeoutSeconds: AIExecTimeoutMax}:             true,
		{Command: "uptime", TimeoutSeconds: 1}:                                            false,
		{SessionID: "s\n", Command: "uptime", TimeoutSeconds: 1}:                          false,
		{SessionID: "s", Command: "uptime", TimeoutSeconds: 0}:                            false,
		{SessionID: "s", Command: "uptime", TimeoutSeconds: AIExecTimeoutMax + 1}:         false,
		{SessionID: "s", Command: "  ", TimeoutSeconds: 5}:                                false,
		{SessionID: "s", Command: strings.Repeat("x", AICommandMax+1), TimeoutSeconds: 5}: false,
	}
	for p, ok := range cases {
		if err := p.Check(); (err == nil) != ok {
			t.Errorf("%.20q/%d: %v", p.Command, p.TimeoutSeconds, err)
		}
	}
}
