package diagnostics

import (
	"bufio"
	"bytes"
	"strconv"
	"strings"
	"time"

	"bridge/internal/protocol"
)

// SystemdProperties are what service.status asks `systemctl show` for.
const SystemdProperties = "LoadState,ActiveState,SubState,UnitFileState,MainPID,ActiveEnterTimestamp,Description,ExecMainStatus"

// systemdEnabled are the UnitFileStates that start a unit with the computer.
var systemdEnabled = map[string]bool{"enabled": true, "enabled-runtime": true, "alias": true, "generated": true}

// parseSystemctlShow reads `systemctl show --property=SystemdProperties`.
// Its timestamps are in the computer's own zone, which loc is.
func parseSystemctlShow(out []byte, name string, loc *time.Location) protocol.ServiceStatus {
	props := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), "="); ok {
			props[k] = strings.TrimSpace(v)
		}
	}
	st := protocol.ServiceStatus{Name: name, Manager: protocol.ServiceSystemd}
	if load := props["LoadState"]; load == "" || load == "not-found" {
		return st
	}
	st.Installed = true
	active, sub := props["ActiveState"], props["SubState"]
	st.Running = (active == "active" || active == "reloading" || active == "refreshing") && sub != "exited"
	st.Enabled = systemdEnabled[props["UnitFileState"]]
	st.Description = props["Description"]
	if pid, err := strconv.ParseInt(props["MainPID"], 10, 32); err == nil && pid > 0 {
		p := int32(pid)
		st.PID = &p
	}
	since := parseSystemdTime(props["ActiveEnterTimestamp"], loc)
	if st.Running {
		st.Since = since
	}
	if code, err := strconv.Atoi(props["ExecMainStatus"]); err == nil && !st.Running && (since != nil || active == "failed" || active == "active") {
		st.ExitCode = &code
	}
	return st
}

// parseSystemdTime reads a timestamp as systemctl writes it ("Wed 2026-12-16
// 10:00:00 EET"); nil when it is empty or "n/a".
func parseSystemdTime(s string, loc *time.Location) *time.Time {
	for _, layout := range []string{"Mon 2006-01-02 15:04:05 MST", "Mon 2006-01-02 15:04:05.000000 MST"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			t = t.UTC()
			return &t
		}
	}
	return nil
}

// launchdNotFound is in what `launchctl print` writes for a label the domain doesn't have.
const launchdNotFound = "Could not find service"

// parseLaunchctlPrint reads `launchctl print system/<label>`: the job's own
// lines, one tab deep (`state = running`, `pid = 366`, `last exit code = 1`).
func parseLaunchctlPrint(out []byte, label string) protocol.ServiceStatus {
	st := protocol.ServiceStatus{Name: label, Manager: protocol.ServiceLaunchd}
	if bytes.Contains(out, []byte(launchdNotFound)) {
		return st
	}
	props := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "\t\t") {
			continue
		}
		if k, v, ok := strings.Cut(strings.TrimSpace(line), " = "); ok {
			if _, seen := props[k]; !seen {
				props[k] = strings.TrimSpace(v)
			}
		}
	}
	if len(props) == 0 {
		return st
	}
	st.Installed, st.Enabled = true, true
	st.Running = props["state"] == "running"
	if pid, err := strconv.ParseInt(props["pid"], 10, 32); err == nil && pid > 0 {
		p := int32(pid)
		st.PID = &p
	}
	// "78: EX_CONFIG" names the code; "(never exited)" has none.
	code, _, _ := strings.Cut(props["last exit code"], ":")
	if code, err := strconv.Atoi(code); err == nil && !st.Running {
		st.ExitCode = &code
	}
	return st
}

// parseLaunchctlList reads `launchctl list <label>`, the older way: a
// dictionary of `"PID" = 366;` and `"LastExitStatus" = 0;`.
func parseLaunchctlList(out []byte, label string) protocol.ServiceStatus {
	st := protocol.ServiceStatus{Name: label, Manager: protocol.ServiceLaunchd}
	props := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), " = ")
		if !ok {
			continue
		}
		props[strings.Trim(k, `"`)] = strings.Trim(strings.TrimSuffix(strings.TrimSpace(v), ";"), `"`)
	}
	if props["Label"] == "" {
		return st
	}
	st.Installed, st.Enabled = true, true
	if pid, err := strconv.ParseInt(props["PID"], 10, 32); err == nil && pid > 0 {
		p := int32(pid)
		st.PID, st.Running = &p, true
	}
	if code, err := strconv.Atoi(props["LastExitStatus"]); err == nil && !st.Running {
		st.ExitCode = &code
	}
	return st
}

// launchdDisabled reads `launchctl print-disabled system` for label: whether
// it is listed, and disabled (`=> disabled`, or `=> true` on older systems).
func launchdDisabled(out []byte, label string) (listed, disabled bool) {
	quoted := strconv.Quote(label)
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=>")
		if !ok || strings.TrimSpace(k) != quoted {
			continue
		}
		v = strings.TrimSpace(v)
		return true, v == "disabled" || v == "true"
	}
	return false, false
}
