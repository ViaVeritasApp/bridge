package diagnostics

import (
	"context"
	"errors"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"bridge/internal/protocol"
)

// serviceStatus asks the service control manager with the least access that
// reads a service: connect, then query its status and configuration.
func serviceStatus(_ context.Context, name string) (protocol.ServiceStatus, error) {
	st := protocol.ServiceStatus{Name: name, Manager: protocol.ServiceWindows}
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return st, err
	}
	defer windows.CloseServiceHandle(scm)
	wname, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return st, nil
	}
	h, err := windows.OpenService(scm, wname, windows.SERVICE_QUERY_STATUS|windows.SERVICE_QUERY_CONFIG)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) || errors.Is(err, windows.ERROR_INVALID_NAME) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	s := &mgr.Service{Name: name, Handle: h}
	defer s.Close()
	status, err := s.Query()
	if err != nil {
		return st, err
	}
	st.Installed = true
	st.Running = status.State == svc.Running
	if status.ProcessId > 0 {
		pid := int32(status.ProcessId)
		st.PID = &pid
	}
	if status.State == svc.Stopped {
		code := int(status.Win32ExitCode)
		if status.Win32ExitCode == uint32(windows.ERROR_SERVICE_SPECIFIC_ERROR) {
			code = int(status.ServiceSpecificExitCode)
		}
		st.ExitCode = &code
	}
	if cfg, err := s.Config(); err == nil {
		st.Enabled = cfg.StartType == mgr.StartAutomatic || cfg.StartType == windows.SERVICE_BOOT_START || cfg.StartType == windows.SERVICE_SYSTEM_START
		st.Description = cfg.Description
		if st.Description == "" {
			st.Description = cfg.DisplayName
		}
	}
	return st, nil
}
