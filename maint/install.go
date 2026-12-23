package maint

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The SYSTEM task never runs the service's own binary: the service account
// has modify on C:\Program Files\Lattice Host (agent.update swaps it), so it
// could replace that file and run it as SYSTEM. The task runs a separate
// copy in a directory only SYSTEM and Administrators can write.
const (
	HelperDirName = "Lattice Host Maint"
	HelperExeName = "lattice-host-maint.exe"
	// VersionFile next to the helper exe records its release.
	VersionFile = "version"
)

// HelperDirIn is the helper directory under a Program Files directory.
func HelperDirIn(programFiles string) string { return filepath.Join(programFiles, HelperDirName) }

// HelperExeIn is the helper exe under a Program Files directory.
func HelperExeIn(programFiles string) string {
	return filepath.Join(HelperDirIn(programFiles), HelperExeName)
}

// HelperDirSDDL is the helper directory's owner (Administrators) and
// protected DACL: SYSTEM and Administrators full control, the service
// account read and execute only (0x1200a9), inherited by the exe.
func HelperDirSDDL(serviceSID string) string {
	return "O:BAD:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;" + serviceSID + ")"
}

// Access masks other principals may hold (ACL checks).
const (
	// MaskReadExecute is FILE_GENERIC_READ | FILE_GENERIC_EXECUTE.
	MaskReadExecute uint32 = 0x1200a9
	// MaskListAdd is what the service account has on the maint directory
	// itself: read/execute plus FILE_ADD_FILE.
	MaskListAdd uint32 = 0x1200ab
	genericRead uint32 = 0x80000000
	genericExec uint32 = 0x20000000
	// AdministratorsSID is BUILTIN\Administrators.
	AdministratorsSID = "S-1-5-32-544"
)

// ACE types and flags (winnt.h) the check understands.
const (
	aceTypeAllowed     uint8 = 0
	aceTypeDenied      uint8 = 1
	aceFlagInheritOnly uint8 = 0x08
)

// ACE is one access control entry as CheckACL reads it.
type ACE struct {
	Type  uint8
	Flags uint8
	Mask  uint32
	SID   string
}

// CheckACL refuses an object SYSTEM must not trust: an owner other than
// SYSTEM or Administrators, or an allow entry (effective on the object
// itself) that gives anyone else more than max. Deny entries are fine;
// entry types it doesn't understand are refused.
func CheckACL(owner string, aces []ACE, max uint32) error {
	if owner != SystemSID && owner != AdministratorsSID {
		return fmt.Errorf("owned by %s, not SYSTEM or Administrators", owner)
	}
	allowed := max | genericRead | genericExec
	for _, a := range aces {
		switch a.Type {
		case aceTypeDenied:
			continue
		case aceTypeAllowed:
		default:
			return fmt.Errorf("unexpected ACE type %d for %s", a.Type, a.SID)
		}
		if a.Flags&aceFlagInheritOnly != 0 || a.SID == SystemSID || a.SID == AdministratorsSID {
			continue
		}
		if extra := a.Mask &^ allowed; extra != 0 {
			return fmt.Errorf("%s has access 0x%08x (more than 0x%08x)", a.SID, a.Mask, max)
		}
	}
	return nil
}

// SameFile compares two Windows paths (case-insensitive, cleaned).
func SameFile(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

var reHelperVersion = regexp.MustCompile(`^(v\d+\.\d+\.\d+|dev)$`)

// ReadHelperVersion is the release recorded next to the helper exe, or ""
// when there is none (no helper, or an unreadable or odd file).
func ReadHelperVersion(helperDir string) string {
	if helperDir == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(helperDir, VersionFile))
	if err != nil || len(b) > 64 {
		return ""
	}
	v := strings.TrimSpace(string(b))
	if !reHelperVersion.MatchString(v) {
		return ""
	}
	return v
}

// WriteHelperVersion records the helper's release (SYSTEM or an admin).
func WriteHelperVersion(helperDir, version string) error {
	return writeAtomicBytes(helperDir, VersionFile, []byte(version+"\n"))
}
