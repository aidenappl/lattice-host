package collectors

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aidenappl/lattice-host/pdh"
	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
)

var now = time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)

// fixtures replays testdata/*.json: PowerShell 5.1 output shapes, including
// the lone-object-instead-of-array quirk.
func fixtures(t *testing.T) *ps.Fake {
	t.Helper()
	f := &ps.Fake{Outputs: map[string]string{}}
	for _, n := range []string{"capacity", "inventory", "health", "updates", "updates_search"} {
		b, err := os.ReadFile(filepath.Join("testdata", n+".json"))
		if err != nil {
			t.Fatal(err)
		}
		f.Outputs[n] = string(b)
	}
	return f
}

func newTest(t *testing.T) *Collector {
	c := New(fixtures(t), nil, t.TempDir())
	c.Now = func() time.Time { return now }
	return c
}

func TestLatticeVMID(t *testing.T) {
	for _, tc := range []struct {
		notes string
		want  int64
		ok    bool
	}{
		{"lattice-vm:12", 12, true},
		{"x\r\nlattice-vm:7\r\nmanaged", 7, true},
		{"", 0, false},
		{"lattice-vm:abc", 0, false},
	} {
		got := LatticeVMID(tc.notes)
		if (got != nil) != tc.ok || (got != nil && *got != tc.want) {
			t.Errorf("LatticeVMID(%q) = %v", tc.notes, got)
		}
	}
}

func TestCapacity(t *testing.T) {
	c := newTest(t)
	img := filepath.Join(c.Dir, "images", "ubuntu-2404")
	_ = os.MkdirAll(img, 0o755)
	_ = os.WriteFile(filepath.Join(img, "manifest.json"), []byte(`{"name":"ubuntu-2404","os":"ubuntu","version":"24.04","sha256":"ab","size_bytes":5}`), 0o644)
	got, err := c.Capacity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.LogicalProcessors != 32 || got.MemoryTotalMB != 262144 {
		t.Errorf("totals = %d LPs, %d MB", got.LogicalProcessors, got.MemoryTotalMB)
	}
	if len(got.VMs) != 2 || got.VMs[0].LatticeVMID == nil || *got.VMs[0].LatticeVMID != 12 || got.VMs[1].LatticeVMID != nil {
		t.Errorf("vms = %+v", got.VMs)
	}
	if len(got.VSwitches) != 1 || len(got.Storage) != 2 || len(got.Images) != 1 || got.Images[0].Name != "ubuntu-2404" {
		t.Errorf("switches %d storage %d images %+v", len(got.VSwitches), len(got.Storage), got.Images)
	}
	// The lone MAC string decodes, fe80:: and the repeat are dropped, and the
	// off VM's empty lists stay [] on the wire (lattice-api reads them).
	if len(got.VMs) == 2 {
		if v := got.VMs[0]; !slices.Equal(v.IPs, []string{"10.15.10.40", "2001:db8::40"}) || !slices.Equal(v.MACs, []string{"00:15:5d:0a:0b:0c"}) {
			t.Errorf("vm 12 ips %q macs %q", v.IPs, v.MACs)
		}
		if v := got.VMs[1]; len(v.IPs) != 0 || !slices.Equal(v.MACs, []string{"00:15:5d:0a:0b:0d", "00:15:5d:0a:0b:0e"}) {
			t.Errorf("authority ips %q macs %q", v.IPs, v.MACs)
		}
	}
	b, _ := json.Marshal(got.VMs[1])
	if !strings.Contains(string(b), `"ips":[]`) || !strings.Contains(string(b), `"macs":["00:15:5d:0a:0b:0d","00:15:5d:0a:0b:0e"]`) {
		t.Errorf("wire = %s", b)
	}
}

// A VM whose adapters report nothing (no "ips" key, null, or nothing
// usable) still sends [] for both, never null.
func TestCapacityVMWithoutAdapterData(t *testing.T) {
	for _, vm := range []string{
		`{"hv_id":"a","name":"old","state":"Off"}`,
		`{"hv_id":"a","name":"old","state":"Off","macs":null,"ips":null}`,
		`{"hv_id":"a","name":"old","state":"Off","macs":"000000000000","ips":"fe80::1"}`,
	} {
		c := New(&ps.Fake{Outputs: map[string]string{"capacity": `{"vms":` + vm + `}`}}, nil, t.TempDir())
		got, err := c.Capacity(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(got.VMs)
		if !strings.Contains(string(b), `"ips":[],"macs":[]`) {
			t.Errorf("%s → %s", vm, b)
		}
	}
}

func TestGuestIPs(t *testing.T) {
	for _, tc := range []struct{ in, want []string }{
		{nil, []string{}},
		{[]string{"10.0.0.5"}, []string{"10.0.0.5"}},
		{[]string{"fe80::1", "FE80::215:5dff:fe0a:b0c%12", "febf::1"}, []string{}},
		{[]string{"fec0::1", "2001:DB8:0:0::40", "::ffff:10.0.0.9", "2001:db8::41%3"}, []string{"fec0::1", "2001:db8::40", "10.0.0.9", "2001:db8::41"}},
		{[]string{" 10.0.0.6 ", "10.0.0.5", "10.0.0.5", "", "not-an-ip", "10.0.0.256"}, []string{"10.0.0.6", "10.0.0.5"}},
		{[]string{"169.254.1.2", "127.0.0.1", "::1"}, []string{"169.254.1.2", "127.0.0.1", "::1"}},
	} {
		if got := GuestIPs(tc.in); got == nil || !slices.Equal(got, tc.want) {
			t.Errorf("GuestIPs(%q) = %#v, want %q", tc.in, got, tc.want)
		}
	}
}

func TestGuestMACs(t *testing.T) {
	for _, tc := range []struct{ in, want []string }{
		{nil, []string{}},
		{[]string{"00155D0A0B0C"}, []string{"00:15:5d:0a:0b:0c"}},
		{[]string{"00-15-5D-0A-0B-0D", "00:15:5d:0a:0b:0d", "00155d0a0b0e"}, []string{"00:15:5d:0a:0b:0d", "00:15:5d:0a:0b:0e"}},
		{[]string{"000000000000", "", "00155D0A0B", "00155D0A0B0G", "00155D0A0B0C0D"}, []string{}},
	} {
		if got := GuestMACs(tc.in); got == nil || !slices.Equal(got, tc.want) {
			t.Errorf("GuestMACs(%q) = %#v, want %q", tc.in, got, tc.want)
		}
	}
}

func TestMetrics(t *testing.T) {
	c := newTest(t)
	if _, err := c.Capacity(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.PDH = &pdh.Fake{Samples: []pdh.Sample{{
		cLPTotalRun:   {"": 42.5},
		cLPHvRun:      {"": 1.5},
		cLPWait:       {"": 3100},
		cRootVPGuest:  {"": 6},
		cLPEach:       {"_Total": 42.5, "Hv LP 10": 50, "Hv LP 2": 20, "Hv LP 0": 10},
		cVPGuest:      {"lattice-vm-12:Hv VP 0": 30, "lattice-vm-12:Hv VP 1": 50, "_Total": 9},
		cMemAvail:     {"": 65536},
		cMemCommitted: {"": 200 << 30},
		cDMPressure:   {"lattice-vm-12": 65},
		cDiskReads:    {"0 C:": 12, "_Total": 12},
		cDiskRLat:     {"0 C:": 0.004},
		cNICRx:        {"Intel X710": 1000},
		cNICBand:      {"Intel X710": 1e10},
		cNICRxErr:     {"Intel X710": 2},
		cVSRx:         {"External": 500},
		cVSDReads:     {`D:-Hyper-V-lattice-vm-12-disk0.vhdx`: 7},
		cVNARx:        {"lattice-vm-12_Network Adapter_5F0C1C8E--2B8A": 900},
		cAgentCPU:     {"": 32},
		cAgentRSS:     {"": 40 << 20},
	}}}
	m := c.Metrics(context.Background())
	if m.CPU.TotalRunPct != 42.5 || m.CPU.ParentPct != 6 || m.CPU.LPCount != 32 {
		t.Errorf("cpu = %+v", m.CPU)
	}
	if len(m.CPU.PerLPPct) != 3 || m.CPU.PerLPPct[0] != 10 || m.CPU.PerLPPct[2] != 50 {
		t.Errorf("per_lp = %v (want ordered by LP number)", m.CPU.PerLPPct)
	}
	if m.Memory.TotalMB != 262144 || m.Memory.AvailableMB != 65536 || m.Memory.CommittedMB != 200<<10 || m.Memory.HostReserveMB != 262144-8192 {
		t.Errorf("memory = %+v", m.Memory)
	}
	if len(m.Disks) != 1 || m.Disks[0].ReadLatencyMS != 4 {
		t.Errorf("disks = %+v", m.Disks)
	}
	if len(m.NICs) != 1 || !m.NICs[0].LinkUp || m.NICs[0].SpeedMbps != 10000 || m.NICs[0].Errors != 2 {
		t.Errorf("nics = %+v", m.NICs)
	}
	vm := m.VMs[0]
	if vm.CPUGuestPct != 40 || vm.MemPressure != 65 || vm.Disks[0].ReadIOPS != 7 || vm.NICs[0].RxBps != 900 || vm.NICs[0].MAC != "00155D0A0B0C" {
		t.Errorf("vm = %+v", vm)
	}
	if m.Agent.CPUPct != 1 || m.Agent.RSSMB != 40 {
		t.Errorf("agent = %+v", m.Agent)
	}
}

func TestMetricsWithoutHyperVOrPDH(t *testing.T) {
	m := BuildMetrics(pdh.Sample{cProcTotal: {"": 12}, cProcEach: {"0": 10, "1": 14, "_Total": 12}}, nil, now)
	if m.CPU.TotalRunPct != 12 || m.CPU.LPCount != 2 || m.VMs == nil || m.Disks == nil {
		t.Errorf("fallback = %+v", m)
	}
	b, _ := json.Marshal(BuildMetrics(pdh.Sample{}, nil, now))
	if strings.Contains(string(b), "null") && !strings.Contains(string(b), `"per_lp_pct":null`) {
		t.Errorf("empty metrics carry nulls: %s", b)
	}
}

func TestInventory(t *testing.T) {
	c := newTest(t)
	inv, err := c.Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if inv.System.Model != "PowerEdge R740" || inv.System.SecureBoot == nil || !*inv.System.SecureBoot {
		t.Errorf("system = %+v", inv.System)
	}
	if !inv.CPU.Virtualization || inv.CPU.Sockets != 2 {
		t.Errorf("cpu = %+v", inv.CPU)
	}
	if !inv.Memory.ECC || inv.Memory.TotalMB != 262144 || len(inv.Memory.DIMMs) != 2 || inv.Memory.DIMMs[0].SizeMB != 32768 {
		t.Errorf("memory = %+v", inv.Memory)
	}
	if inv.Disks[0].MediaType != "ssd" || inv.Disks[0].BusType != "sata" || inv.Disks[1].BusType != "nvme" {
		t.Errorf("disks = %+v", inv.Disks)
	}
	if len(inv.NICs) != 1 || inv.NICs[0].SpeedMbps != 10000 || inv.NICs[0].VSwitch != "External" {
		t.Errorf("nics = %+v", inv.NICs)
	}
	if inv.OS.Build != "20348" || inv.OS.UBR != 3207 || inv.HyperV.NUMANodes != 2 {
		t.Errorf("os/hyperv = %+v %+v", inv.OS, inv.HyperV)
	}
	reg := Registration(inv, "STERLING", "v0.1.0", nil)
	if reg.OSFamily != "windows" || reg.Build != "20348" || reg.WritableModules == nil || !slices.Contains(reg.Capabilities, "agent.update") || !slices.Contains(reg.Capabilities, "images.build") || len(reg.Capabilities) != 7 {
		t.Errorf("registration = %+v", reg)
	}

	// Free space moving must not count as an inventory change.
	h := InventoryHash(inv)
	inv.Volumes[0].FreeBytes -= 1 << 30
	if InventoryHash(inv) != h {
		t.Error("free space changed the inventory hash")
	}
	inv.Volumes[0].SizeBytes += 1 << 30
	if InventoryHash(inv) == h {
		t.Error("a resized volume did not change the inventory hash")
	}
}

func TestHealth(t *testing.T) {
	c := newTest(t)
	if _, err := c.Capacity(context.Background()); err != nil {
		t.Fatal(err)
	}
	h, err := c.Health(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]protocol.HealthCheck{}
	for _, ch := range h.Checks {
		got[ch.Key] = ch
		if ch.Evidence == nil || !ch.ObservedAt.Equal(now) {
			t.Errorf("%s: evidence %v observed %v", ch.Key, ch.Evidence, ch.ObservedAt)
		}
	}
	want := map[string]string{
		protocol.CheckDiskHealth:         protocol.StatusWarn,
		protocol.CheckDiskReliability:    protocol.StatusWarn, // 84 % wear
		protocol.CheckHardwareWHEA:       protocol.StatusOK,
		protocol.CheckUnexpectedShutdown: protocol.StatusCrit, // within 24 h
		protocol.CheckNTFSEvents:         protocol.StatusWarn, // a reset, not corruption
		protocol.CheckVSSWriters:         protocol.StatusWarn,
		protocol.CheckTimeDrift:          protocol.StatusOK,
		protocol.CheckHyperVServices:     protocol.StatusOK,
		protocol.CheckVMIntegration:      protocol.StatusOK,
		protocol.CheckCheckpointsAge:     protocol.StatusCrit, // 50 days
		protocol.CheckOverprovisioning:   protocol.StatusCrit, // C: 6 % free, 67 GiB of growth
		protocol.CheckCertsExpiring:      protocol.StatusUnknown,
	}
	if len(got) != len(want) {
		t.Errorf("got %d checks, want %d", len(got), len(want))
	}
	for k, st := range want {
		if got[k].Status != st {
			t.Errorf("%s = %s (%s), want %s", k, got[k].Status, got[k].Summary, st)
		}
	}
	if !strings.Contains(got[protocol.CheckCertsExpiring].Summary, "Access is denied") {
		t.Errorf("unknown check hides its cause: %q", got[protocol.CheckCertsExpiring].Summary)
	}
}

func TestHealthWithoutCapacityIsUnknownNotOK(t *testing.T) {
	h := BuildHealth(healthRaw{}, nil, now)
	for _, ch := range h.Checks {
		if ch.Status != protocol.StatusUnknown {
			t.Errorf("%s = %s with no evidence", ch.Key, ch.Status)
		}
	}
}

func TestParseStripchart(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want time.Duration
		ok   bool
	}{
		{"16:01:12, +00.0123456s\r\n", 12345600 * time.Nanosecond, true},
		{"16:01:12, -02.5000000s", -2500 * time.Millisecond, true},
		{"16:01:12, error: 0x800705B4", 0, false},
	} {
		got, ok := ParseStripchart(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("ParseStripchart(%q) = %v, %v", tc.in, got, ok)
		}
	}
}

func TestUpdates(t *testing.T) {
	c := newTest(t)
	u, err := c.Updates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !u.CheckOK || u.Source != "windows_update" || len(u.Pending) != 1 {
		t.Fatalf("updates = %+v", u)
	}
	p := u.Pending[0]
	if p.ID != "KB5048654" || p.Classification != "security_updates" || p.Severity != "critical" || !p.RebootRequired || p.ReleasedAt == nil {
		t.Errorf("pending = %+v", p)
	}
	if len(u.History) != 2 || u.History[0].ID != "KB5046616" || u.History[1].ID != "KB2267602" || u.History[0].Result != "succeeded" ||
		u.History[1].Result != "failed" || u.History[1].HResult != "0x8024001E" {
		t.Errorf("history = %+v", u.History)
	}
	if !u.RebootPending || len(u.RebootReasons) != 2 || u.RebootPendingSince == nil || !u.RebootPendingSince.Equal(now) {
		t.Errorf("reboot = %v %v %v", u.RebootPending, u.RebootReasons, u.RebootPendingSince)
	}
	l := u.Licence
	if !l.Eval || l.Status != "licensed" || l.RearmsRemaining == nil || *l.RearmsRemaining != 2 || l.ExpiresAt == nil ||
		l.ExpiresAt.Sub(now) != 117*24*time.Hour {
		t.Errorf("licence = %+v (expires %v)", l, l.ExpiresAt)
	}
	if !u.Defender.Enabled || u.Defender.DefinitionsAgeHours != 12 {
		t.Errorf("defender = %+v", u.Defender)
	}

	// The first-seen time survives the next check (and a restart).
	later := now.Add(6 * time.Hour)
	c2 := New(c.PS, nil, c.Dir)
	c2.Now = func() time.Time { return later }
	u2, _ := c2.Updates(context.Background())
	if u2.RebootPendingSince == nil || !u2.RebootPendingSince.Equal(now) {
		t.Errorf("reboot_pending_since = %v, want the first sighting %v", u2.RebootPendingSince, now)
	}
	// Cleared once the reboot happened.
	f := c.PS.(*ps.Fake)
	f.Outputs["updates"] = `{"reboot":{"cbs":false,"wu":false,"file_rename":false},"licence":{"error":"x"},"defender":{"error":"y"}}`
	f.Outputs["updates_search"] = `{"check_ok":true,"pending":[],"history":[]}`
	u3, _ := c2.Updates(context.Background())
	if u3.RebootPending || u3.RebootPendingSince != nil || u3.Licence.Status != "unknown" || c2.loadState().RebootPendingSince != nil {
		t.Errorf("after reboot = %+v", u3)
	}
}

func TestExecutorErrorPropagates(t *testing.T) {
	c := New(&ps.Fake{Errors: map[string]error{"capacity": errors.New("Get-VM: access denied")}}, nil, t.TempDir())
	if _, err := c.Capacity(context.Background()); err == nil {
		t.Fatal("want error")
	}
}
