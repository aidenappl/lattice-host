//go:build windows

package maint

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"github.com/aidenappl/lattice-host/ps"
)

// Elevated reports whether this process has an elevated (administrator or
// LocalSystem) token.
func Elevated() bool { return windows.GetCurrentProcessToken().IsElevated() }

func schtasks(ctx context.Context, args ...string) error {
	exe := filepath.Join(os.Getenv("SystemRoot"), "System32", "schtasks.exe")
	if os.Getenv("SystemRoot") == "" {
		exe = "schtasks.exe"
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("schtasks %s: %w: %s", args[0], err, ps.ErrSummary(string(out)))
	}
	return nil
}

// TaskExists reports whether this process can see (query) the task: the
// service account can only when the task's DACL grants it read.
func TaskExists() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return schtasks(ctx, "/Query", "/TN", `\`+TaskName) == nil
}

// StartTask runs the task on demand (schtasks /Run).
func StartTask(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return schtasks(ctx, "/Run", "/TN", `\`+TaskName)
}

// AccountSID resolves a service account name to its SID. Empty means the
// default virtual account NT SERVICE\LatticeHost.
func AccountSID(account, serviceName string) (string, error) {
	if account == "" {
		return ServiceSID(serviceName), nil
	}
	if IsLocalSystem(account) {
		return SystemSID, nil
	}
	sid, _, _, err := windows.LookupSID("", account)
	if err != nil {
		return "", fmt.Errorf("look up %s: %w", account, err)
	}
	return sid.String(), nil
}

// PrepareDir creates the maint directory and sets its DACL (DirSDDL).
func PrepareDir(dir, serviceSID string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	if err := safeDir(dir); err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString(DirSDDL(serviceSID))
	if err != nil {
		return fmt.Errorf("maint dir SDDL: %w", err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, owner, nil, dacl, nil)
}

// InstallTask registers LatticeHostMaint for exe through the Task
// Scheduler COM API (Schedule.Service, from PowerShell) with TaskSDDL, and
// prepares the maint directory. It needs an administrator.
func InstallTask(exe, agentDir, serviceSID string) (string, error) {
	if !Elevated() {
		return "", fmt.Errorf("registering the %s task needs an administrator", TaskName)
	}
	if err := PrepareDir(Dir(agentDir), serviceSID); err != nil {
		return "", fmt.Errorf("maint dir: %w", err)
	}
	var out struct {
		SDDL string `json:"sddl"`
	}
	err := ps.PowerShell{Timeout: 2 * time.Minute}.JSON(context.Background(), "register_task",
		ps.WithParams(scriptRegisterTask, map[string]string{"name": TaskName, "xml": TaskXML(exe), "sddl": TaskSDDL(serviceSID)}), &out)
	return out.SDDL, err
}

// UninstallTask removes the task (a missing one is fine).
func UninstallTask() error {
	return ps.PowerShell{Timeout: 2 * time.Minute}.JSON(context.Background(), "delete_task",
		ps.WithParams(scriptDeleteTask, map[string]string{"name": TaskName}), &map[string]any{})
}
