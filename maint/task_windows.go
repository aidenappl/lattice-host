//go:build windows

package maint

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/aidenappl/lattice-host/ps"
)

// Elevated reports whether this process can do administrator work itself:
// it runs as LocalSystem, or its token has BUILTIN\Administrators enabled.
//
// It must not use Token.IsElevated: that reports TokenIsElevated, which is
// true for every full (non-UAC-filtered) token, and a service's token is
// never filtered. NT SERVICE\LatticeHost, which is not an admin, reported
// elevated and so ran the Windows Update search in-process (access denied)
// instead of through the helper (v0.0.15 on Sterling).
func Elevated() bool {
	tok := windows.GetCurrentProcessToken()
	if u, err := tok.GetTokenUser(); err == nil && u.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return true
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return false
	}
	// Token(0): CheckTokenMembership on the effective token, where a
	// UAC-filtered admin's Administrators group is deny-only (not a member).
	member, err := windows.Token(0).IsMember(admins)
	return err == nil && member
}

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

// PrepareDir creates the maint directory and sets its owner and DACL
// (DirSDDL).
func PrepareDir(dir, serviceSID string) error {
	return prepareSecureDir(dir, DirSDDL(serviceSID))
}

func prepareSecureDir(dir, sddl string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	if err := safeDir(dir); err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return fmt.Errorf("SDDL: %w", err)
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

// HelperDir is C:\Program Files\Lattice Host Maint.
func HelperDir() string {
	pf := os.Getenv("ProgramW6432")
	if pf == "" {
		pf = os.Getenv("ProgramFiles")
	}
	if pf == "" {
		pf = `C:\Program Files`
	}
	return HelperDirIn(pf)
}

// HelperExe is the binary the task runs.
func HelperExe() string { return filepath.Join(HelperDir(), HelperExeName) }

// readACL returns an object's owner SID and DACL entries.
func readACL(path string) (string, []ACE, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return "", nil, err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return "", nil, err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return "", nil, err
	}
	if dacl == nil {
		// A NULL DACL grants everyone everything.
		return owner.String(), []ACE{{Type: aceTypeAllowed, Mask: 0xffffffff, SID: "S-1-1-0"}}, nil
	}
	var aces []ACE
	for i := uint16(0); i < dacl.AceCount; i++ {
		var a *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, uint32(i), &a); err != nil {
			return "", nil, err
		}
		e := ACE{Type: a.Header.AceType, Flags: a.Header.AceFlags, Mask: uint32(a.Mask)}
		if e.Type == aceTypeAllowed || e.Type == aceTypeDenied {
			e.SID = (*windows.SID)(unsafe.Pointer(&a.SidStart)).String()
		}
		aces = append(aces, e)
	}
	return owner.String(), aces, nil
}

func checkPath(path string, max uint32) error {
	owner, aces, err := readACL(path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if err := CheckACL(owner, aces, max); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// VerifyHelper is the helper's check of itself before any action: it runs
// from the protected copy, and neither that directory, the exe nor the maint
// directory lets anyone but SYSTEM and Administrators change it.
func VerifyHelper(exe, agentDir string) error {
	if !SameFile(exe, HelperExe()) {
		return fmt.Errorf("the helper runs from %s, not the protected %s", exe, HelperExe())
	}
	if err := safeDir(HelperDir()); err != nil {
		return err
	}
	if err := checkPath(HelperDir(), MaskReadExecute); err != nil {
		return err
	}
	if err := checkPath(HelperExe(), MaskReadExecute); err != nil {
		return err
	}
	return checkPath(Dir(agentDir), MaskListAdd)
}

// installCopy copies src over the helper exe (temp file in the protected
// directory, so it inherits its DACL; the previous exe is kept as .old).
func installCopy(src string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	f, err := os.CreateTemp(HelperDir(), HelperExeName+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = io.Copy(f, in)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	exe, old := HelperExe(), HelperExe()+".old"
	_ = os.Remove(old)
	if _, err := os.Stat(exe); err == nil {
		if err := os.Rename(exe, old); err != nil {
			os.Remove(tmp)
			return fmt.Errorf("move the previous helper aside: %w", err)
		}
	}
	if err := os.Rename(tmp, exe); err != nil {
		_ = os.Rename(old, exe)
		os.Remove(tmp)
		return err
	}
	// Owner Administrators, whatever the creating admin's default owner is.
	ba, err := windows.StringToSid(AdministratorsSID)
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(exe, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, ba, nil, nil, nil)
}

// InstallTask (administrator) copies src (the lattice-host.exe being run)
// to the protected helper directory, records version, prepares the maint
// directory, registers LatticeHostMaint for the copy through the Task
// Scheduler COM API with TaskSDDL, and verifies the result as the helper
// will. It returns the task's DACL.
func InstallTask(src, agentDir, serviceSID, version string) (string, error) {
	if !Elevated() {
		return "", fmt.Errorf("registering the %s task needs an administrator", TaskName)
	}
	if err := PrepareDir(Dir(agentDir), serviceSID); err != nil {
		return "", fmt.Errorf("maint dir: %w", err)
	}
	if err := prepareSecureDir(HelperDir(), HelperDirSDDL(serviceSID)); err != nil {
		return "", fmt.Errorf("helper dir: %w", err)
	}
	if !SameFile(src, HelperExe()) {
		if err := installCopy(src); err != nil {
			return "", fmt.Errorf("copy the helper: %w", err)
		}
	}
	if err := WriteHelperVersion(HelperDir(), version); err != nil {
		return "", err
	}
	var out struct {
		SDDL string `json:"sddl"`
	}
	err := ps.PowerShell{Timeout: 2 * time.Minute}.JSON(context.Background(), "register_task",
		ps.WithParams(scriptRegisterTask, map[string]string{"name": TaskName, "xml": TaskXML(HelperExe()), "sddl": TaskSDDL(serviceSID)}), &out)
	if err != nil {
		return "", err
	}
	if err := VerifyHelper(HelperExe(), agentDir); err != nil {
		return out.SDDL, fmt.Errorf("installed, but the helper would refuse to run: %w", err)
	}
	return out.SDDL, nil
}

// UninstallTask removes the task and the helper directory (a missing one is
// fine).
func UninstallTask() error {
	err := ps.PowerShell{Timeout: 2 * time.Minute}.JSON(context.Background(), "delete_task",
		ps.WithParams(scriptDeleteTask, map[string]string{"name": TaskName}), &map[string]any{})
	if _, serr := os.Lstat(HelperDir()); serr == nil {
		if derr := safeDir(HelperDir()); derr != nil {
			return derr
		}
		if rerr := os.RemoveAll(HelperDir()); rerr != nil && err == nil {
			err = rerr
		}
	}
	return err
}
