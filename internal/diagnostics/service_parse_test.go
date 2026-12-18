package diagnostics

import (
	"testing"
	"time"

	"bridge/internal/protocol"
)

func TestParseSystemctlShow(t *testing.T) {
	athens, err := time.LoadLocation("Europe/Athens")
	if err != nil {
		t.Skip("no zone database")
	}
	running := parseSystemctlShow([]byte(`LoadState=loaded
ActiveState=active
SubState=running
UnitFileState=enabled
MainPID=812
ActiveEnterTimestamp=Wed 2026-12-16 10:00:00 EET
Description=A high performance web server and a reverse proxy server
ExecMainStatus=0
`), "nginx", athens)
	if !running.Installed || !running.Running || !running.Enabled || running.Manager != protocol.ServiceSystemd || running.Name != "nginx" ||
		running.PID == nil || *running.PID != 812 || running.ExitCode != nil ||
		running.Description != "A high performance web server and a reverse proxy server" ||
		running.Since == nil || !running.Since.Equal(time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("running: %+v", running)
	}

	failed := parseSystemctlShow([]byte(`LoadState=loaded
ActiveState=failed
SubState=failed
UnitFileState=disabled
MainPID=0
ActiveEnterTimestamp=Wed 2026-12-16 10:00:00 EET
Description=PostgreSQL
ExecMainStatus=1
`), "postgresql", athens)
	if !failed.Installed || failed.Running || failed.Enabled || failed.PID != nil || failed.Since != nil || failed.ExitCode == nil || *failed.ExitCode != 1 {
		t.Fatalf("failed: %+v", failed)
	}

	neverRan := parseSystemctlShow([]byte("LoadState=loaded\nActiveState=inactive\nSubState=dead\nUnitFileState=static\nMainPID=0\nActiveEnterTimestamp=\nExecMainStatus=0\n"), "fstrim", athens)
	if !neverRan.Installed || neverRan.Running || neverRan.Enabled || neverRan.ExitCode != nil {
		t.Fatalf("never ran: %+v", neverRan)
	}

	oneshot := parseSystemctlShow([]byte("LoadState=loaded\nActiveState=active\nSubState=exited\nUnitFileState=enabled-runtime\nMainPID=0\nActiveEnterTimestamp=n/a\nExecMainStatus=0\n"), "setup", athens)
	if !oneshot.Installed || oneshot.Running || !oneshot.Enabled || oneshot.ExitCode == nil || *oneshot.ExitCode != 0 {
		t.Fatalf("oneshot: %+v", oneshot)
	}

	masked := parseSystemctlShow([]byte("LoadState=masked\nActiveState=inactive\nSubState=dead\nUnitFileState=masked\nMainPID=0\n"), "cups", athens)
	if !masked.Installed || masked.Enabled || masked.Running {
		t.Fatalf("masked: %+v", masked)
	}

	for _, out := range []string{
		"LoadState=not-found\nActiveState=inactive\nSubState=dead\nUnitFileState=\nMainPID=0\nDescription=nope.service\n",
		"",
	} {
		if st := parseSystemctlShow([]byte(out), "nope", athens); st.Installed || st.Running || st.Description != "" || st.Manager != protocol.ServiceSystemd {
			t.Fatalf("not found %q: %+v", out, st)
		}
	}
}

// launchctlPrintRunning is `launchctl print system/com.apple.syslogd` on macOS 26, cut short.
const launchctlPrintRunning = `system/com.apple.syslogd = {
	active count = 2
	path = /System/Library/LaunchDaemons/com.apple.syslogd.plist
	type = LaunchDaemon
	state = running

	program = /usr/sbin/syslogd
	arguments = {
	}

	domain = system
	runs = 1
	pid = 366
	immediate reason = speculative
	last exit code = (never exited)

	endpoints = {
		"com.apple.system.logger" = {
			port = 0x1b03
			active = 1
			managed = 1
			reset = 0
			hide = 0
			watching = 1
		}
	}

	event triggers = {
		state = active
	}

	properties = keepalive | supports transactions | inferred program | system service | exponential throttling
}
`

const launchctlPrintStopped = `system/org.openvpn.helper = {
	active count = 0
	path = /Library/LaunchDaemons/org.openvpn.helper.plist
	type = LaunchDaemon
	state = not running

	program = /Library/PrivilegedHelperTools/org.openvpn.helper
	runs = 3
	last exit code = 78: EX_CONFIG
}
`

func TestParseLaunchctlPrint(t *testing.T) {
	st := parseLaunchctlPrint([]byte(launchctlPrintRunning), "com.apple.syslogd")
	if !st.Installed || !st.Running || !st.Enabled || st.Manager != protocol.ServiceLaunchd || st.PID == nil || *st.PID != 366 || st.ExitCode != nil {
		t.Fatalf("running: %+v", st)
	}

	st = parseLaunchctlPrint([]byte(launchctlPrintStopped), "org.openvpn.helper")
	if !st.Installed || st.Running || st.PID != nil || st.ExitCode == nil || *st.ExitCode != 78 {
		t.Fatalf("stopped: %+v", st)
	}
	st = parseLaunchctlPrint([]byte("system/x = {\n\tstate = not running\n\tlast exit code = 1\n}\n"), "x")
	if st.Running || st.ExitCode == nil || *st.ExitCode != 1 {
		t.Fatalf("exit code: %+v", st)
	}

	st = parseLaunchctlPrint([]byte("Bad request.\nCould not find service \"no.such\" in domain for system\n"), "no.such")
	if st.Installed || st.Running || st.Name != "no.such" {
		t.Fatalf("not found: %+v", st)
	}
}

func TestParseLaunchctlList(t *testing.T) {
	st := parseLaunchctlList([]byte(`{
	"LimitLoadToSessionType" = "System";
	"Label" = "com.openssh.sshd";
	"OnDemand" = true;
	"LastExitStatus" = 0;
	"PID" = 4120;
	"Program" = "/usr/libexec/sshd-keygen-wrapper";
};
`), "com.openssh.sshd")
	if !st.Installed || !st.Running || st.PID == nil || *st.PID != 4120 || st.ExitCode != nil {
		t.Fatalf("running: %+v", st)
	}
	st = parseLaunchctlList([]byte("{\n\t\"Label\" = \"x\";\n\t\"LastExitStatus\" = 256;\n};\n"), "x")
	if !st.Installed || st.Running || st.ExitCode == nil || *st.ExitCode != 256 {
		t.Fatalf("stopped: %+v", st)
	}
	if st := parseLaunchctlList([]byte(`Could not find service "x" in domain for port`), "x"); st.Installed {
		t.Fatalf("not found: %+v", st)
	}
}

func TestLaunchdDisabled(t *testing.T) {
	out := []byte(`
	disabled services = {
		"com.apple.screensharing" => disabled
		"com.docker.socket" => enabled
		"com.example.old" => true
	}
`)
	for label, want := range map[string][2]bool{
		"com.apple.screensharing": {true, true},
		"com.docker.socket":       {true, false},
		"com.example.old":         {true, true},
		"com.apple":               {false, false},
	} {
		if listed, disabled := launchdDisabled(out, label); listed != want[0] || disabled != want[1] {
			t.Errorf("%s: listed %v disabled %v", label, listed, disabled)
		}
	}
}
