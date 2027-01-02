// Package collectors turns PowerShell, CIM and PDH output into the host
// protocol's payloads. Collection is read-only; every external call goes
// through ps.Executor or pdh.Sampler so tests replay captured output.
package collectors

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aidenappl/lattice-host/maint"
	"github.com/aidenappl/lattice-host/pdh"
	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
)

// Collector holds what the collectors share: the executor, the PDH query,
// the state directory and the latest capacity snapshot (metrics reuse it so
// the 15 s loop never starts PowerShell).
type Collector struct {
	PS  ps.Executor
	PDH pdh.Sampler
	// Search runs the Windows Update search (action updates_search). It
	// needs an administrator, so a non-elevated agent sends it to the SYSTEM
	// helper (maint.Router); nil runs it through PS.
	Search maint.Runner
	// MaintHelper reports host_capacity.maint_helper and MaintHelperVersion
	// maint_helper_version; nil leaves them out.
	MaintHelper        func() string
	MaintHelperVersion func() string
	// Dir holds state.json and images/.
	Dir string
	Now func() time.Time

	mu       sync.Mutex
	capacity *capacityRaw
}

// New builds a collector. sampler may be nil (off Windows, or PDH failed).
func New(exec ps.Executor, sampler pdh.Sampler, dir string) *Collector {
	return &Collector{PS: exec, PDH: sampler, Dir: dir, Now: time.Now}
}

func (c *Collector) now() time.Time { return c.Now().UTC() }

// --- capacity ---

type capacityRaw struct {
	LogicalProcessors int                 `json:"logical_processors"`
	MemoryTotalBytes  int64               `json:"memory_total_bytes"`
	VMs               ps.List[vmRaw]      `json:"vms"`
	VSwitches         ps.List[vswitchRaw] `json:"vswitches"`
	Volumes           ps.List[volumeRaw]  `json:"volumes"`
}

type vmRaw struct {
	HVID       string             `json:"hv_id"`
	Name       string             `json:"name"`
	Notes      string             `json:"notes"`
	State      string             `json:"state"`
	VCPUs      int                `json:"vcpus"`
	StartupMB  int64              `json:"startup_mb"`
	AssignedMB int64              `json:"assigned_mb"`
	DemandMB   int64              `json:"demand_mb"`
	Disks      ps.List[vmDiskRaw] `json:"disks"`
	MACs       ps.List[string]    `json:"macs"` // as Hyper-V prints them: 00155D0A0B0C
	IPs        ps.List[string]    `json:"ips"`
}

type vmDiskRaw struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	MaxBytes  int64  `json:"max_bytes"`
}

type vswitchRaw struct {
	Name string `json:"name"`
	Type string `json:"type"`
	NIC  string `json:"nic"`
}

type volumeRaw struct {
	Path       string `json:"path"`
	Label      string `json:"label"`
	FS         string `json:"fs"`
	TotalBytes int64  `json:"total_bytes"`
	FreeBytes  int64  `json:"free_bytes"`
}

var latticeNote = regexp.MustCompile(`lattice-vm:(\d+)`)

// LatticeVMID parses "lattice-vm:<id>" out of a VM's Notes.
func LatticeVMID(notes string) *int64 {
	m := latticeNote.FindStringSubmatch(notes)
	if m == nil {
		return nil
	}
	id, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return nil
	}
	return &id
}

// Capacity is host_capacity: VMs, storage, switches and registered images.
func (c *Collector) Capacity(ctx context.Context) (protocol.Capacity, error) {
	var raw capacityRaw
	if err := c.PS.JSON(ctx, "capacity", scriptCapacity, &raw); err != nil {
		return protocol.Capacity{}, err
	}
	c.mu.Lock()
	c.capacity = &raw
	c.mu.Unlock()
	out := protocol.Capacity{
		LogicalProcessors: raw.LogicalProcessors,
		MemoryTotalMB:     raw.MemoryTotalBytes >> 20,
		VMs:               []protocol.CapacityVM{},
		Storage:           []protocol.VolumeSpace{},
		VSwitches:         []protocol.VSwitchInfo{},
		Images:            c.Images(),
	}
	if c.MaintHelper != nil {
		out.MaintHelper = c.MaintHelper()
	}
	if c.MaintHelperVersion != nil {
		out.MaintHelperVersion = c.MaintHelperVersion()
	}
	for _, v := range raw.VMs {
		out.VMs = append(out.VMs, protocol.CapacityVM{
			HVID: v.HVID, Name: v.Name, Notes: v.Notes, State: v.State, VCPUs: v.VCPUs,
			StartupMB: v.StartupMB, AssignedMB: v.AssignedMB, LatticeVMID: LatticeVMID(v.Notes),
			IPs: GuestIPs(v.IPs), MACs: GuestMACs(v.MACs),
		})
	}
	for _, v := range raw.Volumes {
		out.Storage = append(out.Storage, protocol.VolumeSpace{Path: v.Path, TotalBytes: v.TotalBytes, FreeBytes: v.FreeBytes})
	}
	for _, s := range raw.VSwitches {
		out.VSwitches = append(out.VSwitches, protocol.VSwitchInfo{Name: s.Name, Type: s.Type, NIC: s.NIC})
	}
	return out, nil
}

// GuestIPs cleans a VM's adapter IPAddresses (the guest's KVP data) for
// host_capacity: each address parsed and printed canonically (IPv4 and
// IPv6), IPv6 link-local (fe80::/10) and anything unparseable dropped,
// duplicates removed, order kept. Never nil.
func GuestIPs(in []string) []string {
	out := []string{}
	for _, s := range in {
		a, err := netip.ParseAddr(strings.TrimSpace(s))
		if err != nil || (a.Is6() && !a.Is4In6() && a.IsLinkLocalUnicast()) {
			continue
		}
		if c := a.Unmap().WithZone("").String(); !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

// GuestMACs turns Hyper-V's "00155D0A0B0C" into "00:15:5d:0a:0b:0c", the
// form seed network-config uses. An all-zero MAC (a dynamic MAC not yet
// assigned: the VM has never started) and anything not 12 hex digits are
// dropped, as are duplicates. Never nil.
func GuestMACs(in []string) []string {
	out := []string{}
	for _, s := range in {
		m := strings.ToLower(strings.NewReplacer("-", "", ":", "", ".", "").Replace(strings.TrimSpace(s)))
		if !reHexMAC.MatchString(m) || m == "000000000000" {
			continue
		}
		c := m[0:2] + ":" + m[2:4] + ":" + m[4:6] + ":" + m[6:8] + ":" + m[8:10] + ":" + m[10:12]
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

var reHexMAC = regexp.MustCompile(`^[0-9a-f]{12}$`)

func (c *Collector) lastCapacity() *capacityRaw {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.capacity
}

// Images reads the local image registry: images/<name>/manifest.json.
// "lattice-host image import" writes it (imagestore).
func (c *Collector) Images() []protocol.Image {
	out := []protocol.Image{}
	manifests, _ := filepath.Glob(filepath.Join(c.Dir, "images", "*", "manifest.json"))
	for _, m := range manifests {
		b, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		var img protocol.Image
		if json.Unmarshal(b, &img) == nil && img.Name != "" {
			out = append(out, img)
		}
	}
	return out
}

// CapacityShape is what, when it changes, should trigger a fresh inventory:
// the set of volumes and switches.
func CapacityShape(c protocol.Capacity) string {
	var b strings.Builder
	for _, s := range c.Storage {
		b.WriteString(s.Path + "|" + strconv.FormatInt(s.TotalBytes, 10) + ";")
	}
	for _, s := range c.VSwitches {
		b.WriteString(s.Name + "|" + s.NIC + ";")
	}
	return b.String()
}
