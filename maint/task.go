package maint

import (
	"crypto/sha1"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"strings"
	"unicode/utf16"
)

// SystemSID is LocalSystem.
const SystemSID = "S-1-5-18"

// ServiceSID is the SID of the virtual account NT SERVICE\<name>:
// S-1-5-80 followed by the SHA-1 of the upper-cased service name in
// UTF-16LE, read as five little-endian 32-bit sub-authorities. It is
// deterministic, so the task and directory ACLs can name the account
// before the account is ever used.
func ServiceSID(name string) string {
	u := utf16.Encode([]rune(strings.ToUpper(name)))
	b := make([]byte, 2*len(u))
	for i, r := range u {
		binary.LittleEndian.PutUint16(b[2*i:], r)
	}
	// SHA-1 is Windows' fixed derivation for service SIDs, not a security
	// choice: any other hash gives a different (wrong) SID.
	h := sha1.Sum(b) // #nosec G401
	parts := []string{"S-1-5-80"}
	for i := 0; i < 5; i++ {
		parts = append(parts, fmt.Sprint(binary.LittleEndian.Uint32(h[4*i:])))
	}
	return strings.Join(parts, "-")
}

// TaskSDDL is the task's security descriptor: SYSTEM and Administrators
// full control, the service account generic read + execute, which lets it
// query and run the task but not change or delete it.
func TaskSDDL(serviceSID string) string {
	return "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GRGX;;;" + serviceSID + ")"
}

// DirSDDL is the maint directory's owner (Administrators, so a service
// account that created the directory keeps no implicit owner rights) and
// DACL (protected: nothing inherited from C:\ProgramData\Lattice). SYSTEM
// and Administrators full control. The
// service account may list the directory and add files to it (0x1200ab:
// list, add file, read EA, traverse, read attributes, read control,
// synchronize; no delete, no subdirectories) and has modify on the files in
// it (0x1301bf, inherit-only on objects): it writes requests and reads and
// removes results, but cannot delete, rename or replace the directory.
func DirSDDL(serviceSID string) string {
	return "O:BAD:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;;0x1200ab;;;" + serviceSID + ")(A;OIIO;0x1301bf;;;" + serviceSID + ")"
}

// TaskXML is the LatticeHostMaint definition (Task Scheduler schema 1.2):
// principal SYSTEM at the highest run level, no triggers (run on demand
// only), one instance at a time, a 4 h execution time limit, running
// "<exe> maint-helper". The security descriptor is passed separately to
// RegisterTask.
func TaskXML(exe string) string {
	var e strings.Builder
	_ = xml.EscapeText(&e, []byte(exe))
	return `<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Author>Lattice</Author>
    <Description>Lattice host maintenance helper: runs one fixed maintenance action requested by the LatticeHost service (C:\ProgramData\Lattice\maint), then exits. On demand only.</Description>
  </RegistrationInfo>
  <Principals>
    <Principal id="System">
      <UserId>` + SystemSID + `</UserId>
      <RunLevel>HighestAvailable</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowHardTerminate>true</AllowHardTerminate>
    <StartWhenAvailable>false</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>
    <IdleSettings>
      <StopOnIdleEnd>false</StopOnIdleEnd>
      <RestartOnIdle>false</RestartOnIdle>
    </IdleSettings>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <Hidden>false</Hidden>
    <RunOnlyIfIdle>false</RunOnlyIfIdle>
    <WakeToRun>false</WakeToRun>
    <ExecutionTimeLimit>PT4H</ExecutionTimeLimit>
    <Priority>7</Priority>
  </Settings>
  <Actions Context="System">
    <Exec>
      <Command>` + e.String() + `</Command>
      <Arguments>maint-helper</Arguments>
    </Exec>
  </Actions>
</Task>
`
}

// scriptRegisterTask registers (or replaces) the task through the Task
// Scheduler COM API with an explicit security descriptor: RegisterTask
// flags 6 = TASK_CREATE_OR_UPDATE, logon type 5 = TASK_LOGON_SERVICE_ACCOUNT.
// It prints the DACL the task ended up with.
const scriptRegisterTask = `
$svc = New-Object -ComObject Schedule.Service
$svc.Connect()
$f = $svc.GetFolder('\')
[void]$f.RegisterTask($p.name, $p.xml, 6, 'SYSTEM', $null, 5, $p.sddl)
$t = $f.GetTask($p.name)
[pscustomobject]@{ name = $t.Name; sddl = $t.GetSecurityDescriptor(4) } | ConvertTo-Json -Compress
`

// scriptDeleteTask removes the task; a missing task is not an error.
const scriptDeleteTask = `
$svc = New-Object -ComObject Schedule.Service
$svc.Connect()
$f = $svc.GetFolder('\')
$found = $true
try { [void]$f.GetTask($p.name) } catch { $found = $false }
if ($found) { $f.DeleteTask($p.name, 0) }
[pscustomobject]@{ deleted = $found } | ConvertTo-Json -Compress
`

// IsLocalSystem reports whether a service account name is LocalSystem,
// which needs no helper.
func IsLocalSystem(account string) bool {
	switch strings.ToLower(strings.TrimSpace(account)) {
	case "localsystem", `.\localsystem`, `nt authority\system`, "system", strings.ToLower(SystemSID):
		return true
	}
	return false
}
