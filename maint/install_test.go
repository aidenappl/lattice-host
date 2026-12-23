package maint

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckACL(t *testing.T) {
	svc := ServiceSID("LatticeHost")
	// What HelperDirSDDL / DirSDDL produce, as read back from the object.
	helperDir := []ACE{{Mask: 0x1f01ff, SID: SystemSID}, {Mask: 0x1f01ff, SID: AdministratorsSID}, {Mask: MaskReadExecute, SID: svc}}
	maintDir := []ACE{{Mask: 0x1f01ff, SID: SystemSID}, {Mask: 0x1f01ff, SID: AdministratorsSID},
		{Mask: MaskListAdd, SID: svc}, {Flags: aceFlagInheritOnly | 0x01, Mask: 0x1301bf, SID: svc}}
	if err := CheckACL(AdministratorsSID, helperDir, MaskReadExecute); err != nil {
		t.Errorf("helper dir: %v", err)
	}
	if err := CheckACL(SystemSID, maintDir, MaskListAdd); err != nil {
		t.Errorf("maint dir: %v", err)
	}
	// Generic read/execute (Users on a default Program Files ACL) is fine.
	if err := CheckACL(AdministratorsSID, append(helperDir, ACE{Mask: 0xa0000000, SID: "S-1-5-32-545"}), MaskReadExecute); err != nil {
		t.Errorf("generic RX: %v", err)
	}
	// A deny entry is fine.
	if err := CheckACL(AdministratorsSID, append(helperDir, ACE{Type: aceTypeDenied, Mask: 0xffffffff, SID: svc}), MaskReadExecute); err != nil {
		t.Errorf("deny: %v", err)
	}
	bad := map[string]struct {
		owner string
		aces  []ACE
		max   uint32
	}{
		// What the service account has on C:\Program Files\Lattice Host.
		"service modify on the helper dir":  {AdministratorsSID, append(helperDir, ACE{Mask: 0x1301bf, SID: svc}), MaskReadExecute},
		"service write on the exe":          {AdministratorsSID, []ACE{{Mask: 0x120116 | MaskReadExecute, SID: svc}}, MaskReadExecute},
		"generic write":                     {AdministratorsSID, []ACE{{Mask: 0x40000000, SID: svc}}, MaskReadExecute},
		"generic all":                       {AdministratorsSID, []ACE{{Mask: 0x10000000, SID: "S-1-1-0"}}, MaskReadExecute},
		"delete on the maint dir":           {SystemSID, append(maintDir, ACE{Mask: 0x10000, SID: svc}), MaskListAdd},
		"add subdirectory on the maint dir": {SystemSID, []ACE{{Mask: MaskListAdd | 0x4, SID: svc}}, MaskListAdd},
		"owned by the service account":      {svc, helperDir, MaskReadExecute},
		"owned by a user":                   {"S-1-5-21-1-2-3-1001", helperDir, MaskReadExecute},
		"null DACL":                         {AdministratorsSID, []ACE{{Mask: 0xffffffff, SID: "S-1-1-0"}}, MaskReadExecute},
		"object ACE":                        {AdministratorsSID, []ACE{{Type: 5, Mask: 1}}, MaskReadExecute},
	}
	for name, c := range bad {
		if err := CheckACL(c.owner, c.aces, c.max); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestHelperLocation(t *testing.T) {
	pf := `C:\Program Files`
	if HelperExeIn(pf) != filepath.Join(pf, "Lattice Host Maint", "lattice-host-maint.exe") {
		t.Errorf("helper exe = %s", HelperExeIn(pf))
	}
	// Never the service's own directory, which agent.update makes writable.
	if strings.Contains(HelperDirIn(pf), filepath.Join(pf, "Lattice Host")+string(filepath.Separator)) || HelperDirIn(pf) == filepath.Join(pf, "Lattice Host") {
		t.Error("the helper must not live in the service's install dir")
	}
	sid := ServiceSID("LatticeHost")
	if HelperDirSDDL(sid) != "O:BAD:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;"+sid+")" {
		t.Errorf("helper SDDL = %s", HelperDirSDDL(sid))
	}
	if !SameFile(`C:\Program Files\Lattice Host Maint\LATTICE-HOST-MAINT.EXE`, `c:\program files\lattice host maint\lattice-host-maint.exe`) && filepath.Separator == '\\' {
		t.Error("SameFile is case-insensitive")
	}
}

func TestHelperVersionFile(t *testing.T) {
	dir := t.TempDir()
	if ReadHelperVersion(dir) != "" || ReadHelperVersion("") != "" {
		t.Error("no file: empty")
	}
	if err := WriteHelperVersion(dir, "v0.4.2"); err != nil {
		t.Fatal(err)
	}
	if v := ReadHelperVersion(dir); v != "v0.4.2" {
		t.Errorf("version = %q", v)
	}
	_ = os.WriteFile(filepath.Join(dir, VersionFile), []byte("<script>"), 0o600)
	if v := ReadHelperVersion(dir); v != "" {
		t.Errorf("odd file read as %q", v)
	}
}

func TestServeGuardRefusesEverything(t *testing.T) {
	var ran int32
	acts := table(&ran)
	dir := t.TempDir()
	writeReq(t, dir, goodReq())
	res, err := Serve(t.Context(), dir, acts, nil, func() time.Time { return t0 }, func() error {
		return errors.New(`C:\Program Files\Lattice Host Maint: S-1-5-80-… has access 0x001301bf`)
	})
	if err != nil || res.OK || res.Code != CodeRefused || !strings.Contains(res.Error, "not protected") || ran != 0 {
		t.Errorf("guarded = %+v %v ran %d", res, err, ran)
	}
	if _, err := os.Stat(filepath.Join(dir, RequestFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("request not consumed")
	}
	if got := readRes(t, dir); got.Nonce != goodReq().Nonce || got.Code != CodeRefused {
		t.Errorf("result = %+v", got)
	}
}
