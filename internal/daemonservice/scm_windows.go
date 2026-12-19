package daemonservice

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const WindowsServiceName = "Metiqd"
const WindowsServiceIdentity = `NT SERVICE\Metiqd`
const windowsEntry = "--windows-service"

type scm struct{}

func New(string) (Backend, error) { return scm{}, nil }

func scmConnect(access uint32) (*mgr.Mgr, error) {
	h, err := windows.OpenSCManager(nil, nil, access)
	if err != nil {
		return nil, fmt.Errorf("connect to Windows SCM: %w", err)
	}
	return &mgr.Mgr{Handle: h}, nil
}

func scmOpen(m *mgr.Mgr, access uint32) (*mgr.Service, error) {
	name, err := windows.UTF16PtrFromString(WindowsServiceName)
	if err != nil {
		return nil, err
	}
	h, err := windows.OpenService(m.Handle, name, access|windows.SERVICE_QUERY_CONFIG|windows.SERVICE_QUERY_STATUS)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open Windows service: %w", err)
	}
	return &mgr.Service{Name: WindowsServiceName, Handle: h}, nil
}

func elevated() error {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return fmt.Errorf("Windows service changes require an elevated terminal")
	}
	return nil
}

// SCM ImagePath can expand environment variables. Reject percent signs
// rather than relying on which registry value type an SCM version writes.
func scmPath(path string) bool { return validPath(path) && !strings.Contains(path, "%") }

func windowsServiceArgs(s Spec) ([]string, error) {
	args := append([]string{s.Binary, windowsEntry, s.StateHome, "--service-log", s.Log}, s.args()...)
	for _, i := range []int{0, 2, 4, 7, 9} {
		if !scmPath(args[i]) {
			return nil, fmt.Errorf("Windows service paths must be absolute and cannot contain %%")
		}
	}
	return args, nil
}

func scmConfig(s *mgr.Service) ([]string, error) {
	c, err := s.Config()
	if err != nil {
		return nil, err
	}
	args, err := windows.DecomposeCommandLine(c.BinaryPathName)
	if err != nil || c.Description != marker || !strings.EqualFold(c.ServiceStartName, WindowsServiceIdentity) || c.ServiceType != windows.SERVICE_WIN32_OWN_PROCESS || c.StartType != mgr.StartManual || len(args) != 10 ||
		args[1] != windowsEntry || args[3] != "--service-log" || args[5] != "--supervised" || args[6] != "--bootstrap" || args[8] != "--config" {
		return nil, fmt.Errorf("conflicting Windows service %s (not a managed demand-start Metiq service)", WindowsServiceName)
	}
	for _, i := range []int{0, 2, 4, 7, 9} {
		if !scmPath(args[i]) {
			return nil, fmt.Errorf("unsafe path in Windows service registration")
		}
	}
	return args, nil
}

func (scm) Install(_ context.Context, s Spec) error {
	if err := elevated(); err != nil {
		return err
	}
	if err := s.validate(); err != nil {
		return err
	}
	if !strings.EqualFold(s.Identity, WindowsServiceIdentity) {
		return fmt.Errorf("pass --service-identity %q to use the dedicated virtual account", WindowsServiceIdentity)
	}
	if !validPath(s.StateHome) || filepath.Dir(s.StateHome) == s.StateHome || strings.HasPrefix(s.StateHome, `\\`) {
		return fmt.Errorf("pass --state-home with an explicit local service home directory")
	}
	home, err := os.Stat(s.StateHome)
	if err != nil || !home.IsDir() {
		return fmt.Errorf("provision the service home directory before registration")
	}
	boot, err := os.Stat(s.Bootstrap)
	if err != nil || !boot.Mode().IsRegular() {
		return fmt.Errorf("provision the service bootstrap file before registration")
	}
	args, err := windowsServiceArgs(s)
	if err != nil {
		return err
	}
	m, err := scmConnect(windows.SC_MANAGER_CONNECT | windows.SC_MANAGER_CREATE_SERVICE)
	if err != nil {
		return err
	}
	defer m.Disconnect()
	existing, err := scmOpen(m, 0)
	if err != nil {
		return err
	}
	if existing != nil {
		defer existing.Close()
		owned, err := scmConfig(existing)
		if err != nil {
			return err
		}
		if slices.Equal(owned, args) {
			return nil
		}
		return fmt.Errorf("uninstall the existing Metiqd service before changing its registration")
	}
	service, err := m.CreateService(WindowsServiceName, s.Binary, mgr.Config{
		StartType: mgr.StartManual, ServiceType: windows.SERVICE_WIN32_OWN_PROCESS,
		DisplayName: "Metiq daemon", Description: marker, ServiceStartName: WindowsServiceIdentity,
	}, args[1:]...)
	if err != nil {
		return fmt.Errorf("register Windows service: %w", err)
	}
	return service.Close()
}

func (scm) Status(_ context.Context) (Status, error) {
	m, err := scmConnect(windows.SC_MANAGER_CONNECT)
	if err != nil {
		return Status{}, err
	}
	defer m.Disconnect()
	s, err := scmOpen(m, 0)
	if err != nil {
		return Status{}, err
	}
	if s == nil {
		return status(NotInstalled, 0), nil
	}
	defer s.Close()
	if _, err := scmConfig(s); err != nil {
		return Status{}, err
	}
	st, err := s.Query()
	if err != nil {
		return Status{}, err
	}
	state := Stopped
	switch st.State {
	case svc.Running:
		state = Running
	case svc.StartPending, svc.ContinuePending:
		state = Starting
	case svc.StopPending:
		state = "stopping"
	case svc.Paused, svc.PausePending:
		state = "paused"
	case svc.Stopped:
		if st.Win32ExitCode != 0 || st.ServiceSpecificExitCode != 0 {
			state = Failed
		}
	default:
		return Status{}, fmt.Errorf("unrecognized SCM service state %d", st.State)
	}
	return status(state, int(st.ProcessId)), nil
}

func (scm) change(access uint32, absentOK bool, fn func(*mgr.Service, []string) error) error {
	if err := elevated(); err != nil {
		return err
	}
	m, err := scmConnect(windows.SC_MANAGER_CONNECT)
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := scmOpen(m, access)
	if err != nil {
		return err
	}
	if s == nil {
		if absentOK {
			return nil
		}
		return fmt.Errorf("Metiqd service is not installed")
	}
	defer s.Close()
	args, err := scmConfig(s)
	if err != nil {
		return err
	}
	return fn(s, args)
}

func startSCM(s *mgr.Service, args []string) error {
	st, err := s.Query()
	if err != nil {
		return err
	}
	if st.State == svc.Running || st.State == svc.StartPending {
		return nil
	}
	if err := checkState(args[2]); err != nil {
		return err
	}
	return s.Start()
}

func stopSCM(ctx context.Context, s *mgr.Service) error {
	st, err := s.Query()
	if err != nil || st.State == svc.Stopped {
		return err
	}
	if st.ProcessId == 0 {
		return fmt.Errorf("SCM has not assigned a service process; cannot confirm shutdown")
	}
	p, err := windows.OpenProcess(windows.SYNCHRONIZE, false, st.ProcessId)
	if err != nil {
		if current, queryErr := s.Query(); queryErr == nil && current.State == svc.Stopped {
			return nil
		}
		return err
	}
	defer windows.CloseHandle(p)
	if st.State != svc.StopPending {
		if _, err := s.Control(svc.Stop); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
			return err
		}
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(45 * time.Second)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return context.DeadlineExceeded
	}
	waited, err := windows.WaitForSingleObject(p, uint32(remaining.Round(time.Millisecond)/time.Millisecond))
	if err != nil {
		return err
	}
	if waited != windows.WAIT_OBJECT_0 {
		return fmt.Errorf("waiting for SCM service process to exit: %w", context.DeadlineExceeded)
	}
	st, err = s.Query()
	if err != nil {
		return err
	}
	if st.State != svc.Stopped {
		return fmt.Errorf("SCM did not confirm the service stopped")
	}
	return nil
}

func (m scm) Start(_ context.Context) error { return m.change(windows.SERVICE_START, false, startSCM) }
func (m scm) Stop(ctx context.Context) error {
	return m.change(windows.SERVICE_STOP, true, func(s *mgr.Service, _ []string) error { return stopSCM(ctx, s) })
}
func (m scm) Restart(ctx context.Context) error {
	return m.change(windows.SERVICE_STOP|windows.SERVICE_START, false, func(s *mgr.Service, args []string) error {
		if err := stopSCM(ctx, s); err != nil {
			return err
		}
		return startSCM(s, args)
	})
}
func (m scm) Uninstall(ctx context.Context) error {
	return m.change(windows.SERVICE_STOP|windows.DELETE, true, func(s *mgr.Service, _ []string) error {
		if err := stopSCM(ctx, s); err != nil {
			return err
		}
		return s.Delete()
	})
}
