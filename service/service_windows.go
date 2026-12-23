//go:build windows

package service

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"
)

// Install registers the service (automatic, delayed start; restart on
// failure) to run "<exe> run", then starts it unless NoStart.
func Install(exe string, o InstallOptions) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	if s, err := m.OpenService(Name); err == nil {
		s.Close()
		return fmt.Errorf("service %s already exists (uninstall it first)", Name)
	}
	account := o.Account
	if account == "" {
		account = `NT SERVICE\` + Name
	}
	s, err := m.CreateService(Name, exe, mgr.Config{
		DisplayName: DisplayName, Description: Description,
		StartType: mgr.StartAutomatic, DelayedAutoStart: true,
		ServiceStartName: account, Password: o.Password,
	}, "run")
	if err != nil {
		return err
	}
	defer s.Close()
	// host_update (APL-1024) restarts through these: after swapping the
	// binary the agent exits and the SCM starts the new one. They also
	// apply to a non-zero exit, not just a crash.
	if err := s.SetRecoveryActions(RecoveryActions(), 86400); err != nil {
		return fmt.Errorf("set recovery actions: %w", err)
	}
	if err := s.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		return fmt.Errorf("set recovery on non-crash failures: %w", err)
	}
	_ = eventlog.InstallAsEventCreate(Name, eventlog.Error|eventlog.Warning|eventlog.Info)
	if o.NoStart {
		return nil
	}
	return s.Start()
}

// RecoveryActions restart the service 10 s, 30 s, then 60 s after each
// failure (the counter resets after a day).
func RecoveryActions() []mgr.RecoveryAction {
	return []mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 60 * time.Second},
	}
}

// RestartArmed checks, with query rights only (the service account has no
// more), that the service restarts after a failure: host_update relies on
// it to start the new binary.
func RestartArmed() error {
	h, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return fmt.Errorf("open SCM: %w", err)
	}
	defer windows.CloseServiceHandle(h)
	name, _ := windows.UTF16PtrFromString(Name)
	sh, err := windows.OpenService(h, name, windows.SERVICE_QUERY_CONFIG)
	if err != nil {
		return fmt.Errorf("open service: %w", err)
	}
	s := &mgr.Service{Name: Name, Handle: sh}
	defer s.Close()
	acts, err := s.RecoveryActions()
	if err != nil {
		return err
	}
	if len(acts) == 0 || acts[0].Type != mgr.ServiceRestart {
		return fmt.Errorf("no restart recovery action")
	}
	return nil
}

// Config reports the installed service's executable and account.
func Config() (exe, account string, err error) {
	m, err := mgr.Connect()
	if err != nil {
		return "", "", err
	}
	defer m.Disconnect()
	s, err := m.OpenService(Name)
	if err != nil {
		return "", "", fmt.Errorf("service %s is not installed", Name)
	}
	defer s.Close()
	c, err := s.Config()
	if err != nil {
		return "", "", err
	}
	return ExeOf(c.BinaryPathName), c.ServiceStartName, nil
}

// Uninstall stops and removes the service.
func Uninstall() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(Name)
	if err != nil {
		return fmt.Errorf("service %s is not installed", Name)
	}
	defer s.Close()
	_, _ = s.Control(svc.Stop)
	_ = eventlog.Remove(Name)
	return s.Delete()
}

// Start starts the installed service.
func Start() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(Name)
	if err != nil {
		return err
	}
	defer s.Close()
	return s.Start()
}

// Stop stops it and waits up to 30 s.
func Stop() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(Name)
	if err != nil {
		return err
	}
	defer s.Close()
	st, err := s.Control(svc.Stop)
	if err != nil {
		return err
	}
	for deadline := time.Now().Add(30 * time.Second); st.State != svc.Stopped && time.Now().Before(deadline); {
		time.Sleep(300 * time.Millisecond)
		if st, err = s.Query(); err != nil {
			return err
		}
	}
	return nil
}

// IsService reports whether the SCM started this process.
func IsService() bool {
	ok, err := svc.IsWindowsService()
	return err == nil && ok
}

type handler struct{ run RunFunc }

func (h handler) Execute(_ []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.run(ctx) }()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				cancel()
				select {
				case <-done:
				case <-time.After(20 * time.Second):
				}
				return false, 0
			}
		case err := <-done:
			cancel()
			if err != nil {
				return false, 1
			}
			return false, 0
		}
	}
}

// Run hands control to the SCM.
func Run(run RunFunc) error { return svc.Run(Name, handler{run: run}) }
