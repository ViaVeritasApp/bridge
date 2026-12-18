package diagnostics

import (
	"context"
	"runtime"
	"testing"

	"bridge/internal/protocol"
)

func TestServiceStatusHere(t *testing.T) {
	if testing.Short() {
		t.Skip("asks this computer's service manager")
	}
	ctx, cancel := context.WithTimeout(context.Background(), protocol.DiagnosticTimeout)
	defer cancel()
	st, err := ServiceStatus(ctx, "no.such.service.viaveritas")
	if err != nil {
		t.Skipf("no service manager to ask: %v", err)
	}
	if st.Installed || st.Running || st.Name != "no.such.service.viaveritas" {
		t.Fatalf("missing service: %+v", st)
	}
	if runtime.GOOS != "darwin" {
		return
	}
	st, err = ServiceStatus(ctx, "com.apple.syslogd")
	if err != nil || !st.Installed || !st.Running || st.PID == nil || st.Since == nil || st.Manager != protocol.ServiceLaunchd {
		t.Fatalf("syslogd: %+v %v", st, err)
	}
	st, err = ServiceStatus(ctx, "-help")
	if err != nil || st.Installed {
		t.Fatalf("a name like an option: %+v %v", st, err)
	}
}
