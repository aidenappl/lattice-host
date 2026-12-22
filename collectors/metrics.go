package collectors

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aidenappl/lattice-host/pdh"
	"github.com/aidenappl/lattice-host/protocol"
)

// Counter paths (English names; PdhAddEnglishCounter works on any locale).
const (
	cLPTotalRun   = `\Hyper-V Hypervisor Logical Processor(_Total)\% Total Run Time`
	cLPHvRun      = `\Hyper-V Hypervisor Logical Processor(_Total)\% Hypervisor Run Time`
	cLPWait       = `\Hyper-V Hypervisor Logical Processor(_Total)\CPU Wait Time Per Dispatch`
	cLPEach       = `\Hyper-V Hypervisor Logical Processor(*)\% Total Run Time`
	cRootVPGuest  = `\Hyper-V Hypervisor Root Virtual Processor(_Total)\% Guest Run Time`
	cVPGuest      = `\Hyper-V Hypervisor Virtual Processor(*)\% Guest Run Time`
	cProcTotal    = `\Processor(_Total)\% Processor Time`
	cProcEach     = `\Processor(*)\% Processor Time`
	cMemAvail     = `\Memory\Available MBytes`
	cMemCommitted = `\Memory\Committed Bytes`
	cDMPhysical   = `\Hyper-V Dynamic Memory VM(*)\Physical Memory`
	cDMPressure   = `\Hyper-V Dynamic Memory VM(*)\Current Pressure`
	cDiskReads    = `\PhysicalDisk(*)\Disk Reads/sec`
	cDiskWrites   = `\PhysicalDisk(*)\Disk Writes/sec`
	cDiskRBytes   = `\PhysicalDisk(*)\Disk Read Bytes/sec`
	cDiskWBytes   = `\PhysicalDisk(*)\Disk Write Bytes/sec`
	cDiskRLat     = `\PhysicalDisk(*)\Avg. Disk sec/Read`
	cDiskWLat     = `\PhysicalDisk(*)\Avg. Disk sec/Write`
	cDiskQueue    = `\PhysicalDisk(*)\Current Disk Queue Length`
	cNICRx        = `\Network Interface(*)\Bytes Received/sec`
	cNICTx        = `\Network Interface(*)\Bytes Sent/sec`
	cNICRxErr     = `\Network Interface(*)\Packets Received Errors`
	cNICTxErr     = `\Network Interface(*)\Packets Outbound Errors`
	cNICRxDrop    = `\Network Interface(*)\Packets Received Discarded`
	cNICTxDrop    = `\Network Interface(*)\Packets Outbound Discarded`
	cNICBand      = `\Network Interface(*)\Current Bandwidth`
	cVSRx         = `\Hyper-V Virtual Switch(*)\Bytes Received/sec`
	cVSTx         = `\Hyper-V Virtual Switch(*)\Bytes Sent/sec`
	cVSDReads     = `\Hyper-V Virtual Storage Device(*)\Read Operations/Sec`
	cVSDWrites    = `\Hyper-V Virtual Storage Device(*)\Write Operations/Sec`
	cVSDRBytes    = `\Hyper-V Virtual Storage Device(*)\Read Bytes/sec`
	cVSDWBytes    = `\Hyper-V Virtual Storage Device(*)\Write Bytes/sec`
	cVNARx        = `\Hyper-V Virtual Network Adapter(*)\Bytes Received/sec`
	cVNATx        = `\Hyper-V Virtual Network Adapter(*)\Bytes Sent/sec`
	cAgentCPU     = `\Process(lattice-host)\% Processor Time`
	cAgentRSS     = `\Process(lattice-host)\Working Set - Private`
)

// CounterPaths is every counter the metrics loop reads.
var CounterPaths = []string{
	cLPTotalRun, cLPHvRun, cLPWait, cLPEach, cRootVPGuest, cVPGuest, cProcTotal, cProcEach,
	cMemAvail, cMemCommitted, cDMPhysical, cDMPressure,
	cDiskReads, cDiskWrites, cDiskRBytes, cDiskWBytes, cDiskRLat, cDiskWLat, cDiskQueue,
	cNICRx, cNICTx, cNICRxErr, cNICTxErr, cNICRxDrop, cNICTxDrop, cNICBand,
	cVSRx, cVSTx, cVSDReads, cVSDWrites, cVSDRBytes, cVSDWBytes, cVNARx, cVNATx,
	cAgentCPU, cAgentRSS,
}

// Metrics is host_metrics, from one PDH sample plus the latest capacity
// snapshot (VM list, volumes, total memory). Without PDH it still reports
// the capacity-derived parts.
func (c *Collector) Metrics(_ context.Context) protocol.Metrics {
	s := pdh.Sample{}
	if c.PDH != nil {
		if got, err := c.PDH.Collect(); err == nil {
			s = got
		}
	}
	return BuildMetrics(s, c.lastCapacity(), c.now())
}

func instances(s pdh.Sample, path string) []string {
	var out []string
	for k := range s[path] {
		if k != "_Total" && k != "" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// BuildMetrics is Metrics without the I/O, for tests.
func BuildMetrics(s pdh.Sample, capRaw *capacityRaw, now time.Time) protocol.Metrics {
	m := protocol.Metrics{TS: now.UTC(), Disks: []protocol.DiskMetrics{}, Volumes: []protocol.VolumeSpace{},
		NICs: []protocol.NICMetrics{}, VSwitches: []protocol.VSwitchTraffic{}, VMs: []protocol.VMMetrics{}}

	// CPU. On a Hyper-V parent the parent's own \Processor counters see only
	// the root partition, so the hypervisor's logical-processor counters are
	// the truth; fall back to \Processor when the role is absent.
	if _, ok := s[cLPTotalRun]; ok {
		m.CPU.TotalRunPct = s.Get(cLPTotalRun, "")
		m.CPU.HypervisorRunPct = s.Get(cLPHvRun, "")
		m.CPU.WaitPerDispatchNS = s.Get(cLPWait, "")
		m.CPU.ParentPct = s.Get(cRootVPGuest, "")
		m.CPU.PerLPPct = byIndex(s, cLPEach, "Hv LP ")
	} else {
		m.CPU.TotalRunPct = s.Get(cProcTotal, "")
		m.CPU.ParentPct = m.CPU.TotalRunPct
		m.CPU.PerLPPct = byIndex(s, cProcEach, "")
	}
	m.CPU.LPCount = len(m.CPU.PerLPPct)
	if capRaw != nil && capRaw.LogicalProcessors > 0 {
		m.CPU.LPCount = capRaw.LogicalProcessors
	}

	// Memory. host_reserve is what the parent keeps for itself: total minus
	// everything assigned to VMs.
	m.Memory.AvailableMB = int64(s.Get(cMemAvail, ""))
	m.Memory.CommittedMB = int64(s.Get(cMemCommitted, "")) >> 20
	if capRaw != nil {
		m.Memory.TotalMB = capRaw.MemoryTotalBytes >> 20
		var assigned int64
		for _, v := range capRaw.VMs {
			assigned += v.AssignedMB
		}
		m.Memory.HostReserveMB = max(0, m.Memory.TotalMB-assigned)
		for _, v := range capRaw.Volumes {
			m.Volumes = append(m.Volumes, protocol.VolumeSpace{Path: v.Path, TotalBytes: v.TotalBytes, FreeBytes: v.FreeBytes})
		}
	}

	for _, d := range instances(s, cDiskReads) {
		m.Disks = append(m.Disks, protocol.DiskMetrics{
			Name: d, ReadIOPS: s.Get(cDiskReads, d), WriteIOPS: s.Get(cDiskWrites, d),
			ReadBps: s.Get(cDiskRBytes, d), WriteBps: s.Get(cDiskWBytes, d),
			ReadLatencyMS: s.Get(cDiskRLat, d) * 1000, WriteLatencyMS: s.Get(cDiskWLat, d) * 1000,
			QueueLen: s.Get(cDiskQueue, d),
		})
	}
	for _, n := range instances(s, cNICRx) {
		band := s.Get(cNICBand, n)
		m.NICs = append(m.NICs, protocol.NICMetrics{
			Name: n, RxBps: s.Get(cNICRx, n), TxBps: s.Get(cNICTx, n),
			Errors: int64(s.Get(cNICRxErr, n) + s.Get(cNICTxErr, n)),
			Drops:  int64(s.Get(cNICRxDrop, n) + s.Get(cNICTxDrop, n)),
			LinkUp: band > 0, SpeedMbps: int64(band / 1e6),
		})
	}
	for _, v := range instances(s, cVSRx) {
		m.VSwitches = append(m.VSwitches, protocol.VSwitchTraffic{Name: v, RxBps: s.Get(cVSRx, v), TxBps: s.Get(cVSTx, v)})
	}

	if capRaw != nil {
		m.VMs = vmMetrics(s, capRaw)
	}

	cpus := float64(max(1, m.CPU.LPCount))
	m.Agent = protocol.AgentMetrics{CPUPct: s.Get(cAgentCPU, "") / cpus, RSSMB: s.Get(cAgentRSS, "") / (1 << 20)}
	return m
}

// byIndex orders per-processor instances ("Hv LP 3" or "3") numerically.
func byIndex(s pdh.Sample, path, prefix string) []float64 {
	type lp struct {
		i int
		v float64
	}
	var lps []lp
	for name, v := range s[path] {
		n, err := strconv.Atoi(strings.TrimPrefix(name, prefix))
		if err != nil {
			continue // _Total, or a "0,1" group name
		}
		lps = append(lps, lp{n, v})
	}
	sort.Slice(lps, func(a, b int) bool { return lps[a].i < lps[b].i })
	out := make([]float64, len(lps))
	for i, l := range lps {
		out[i] = l.v
	}
	return out
}

// vhdInstance is how the Virtual Storage Device counter names a VHD:
// the path with every backslash turned into a dash.
func vhdInstance(path string) string {
	return strings.ToLower(strings.ReplaceAll(path, `\`, "-"))
}

func vmMetrics(s pdh.Sample, capRaw *capacityRaw) []protocol.VMMetrics {
	// Guest run time per VM: instances are "<vm name>:Hv VP <n>"; average them.
	guest := map[string][]float64{}
	for name, v := range s[cVPGuest] {
		if i := strings.LastIndex(name, ":Hv VP "); i > 0 {
			guest[name[:i]] = append(guest[name[:i]], v)
		}
	}
	storage := map[string]string{}
	for name := range s[cVSDReads] {
		storage[strings.ToLower(name)] = name
	}
	// Virtual network adapter instances start with the VM name, then
	// "_Network Adapter_" and ids that carry no MAC: pair them with the VM's
	// adapters in order (exact for the usual one adapter per VM).
	nics := map[string][]string{}
	for name := range s[cVNARx] {
		if i := strings.Index(name, "_Network Adapter"); i > 0 {
			nics[name[:i]] = append(nics[name[:i]], name)
		}
	}
	out := []protocol.VMMetrics{}
	for _, v := range capRaw.VMs {
		vm := protocol.VMMetrics{
			HVID: v.HVID, Name: v.Name, State: v.State, VCPUs: v.VCPUs,
			MemAssignedMB: v.AssignedMB, MemDemandMB: v.DemandMB,
			Disks: []protocol.VMDiskMetrics{}, NICs: []protocol.VMNICMetrics{},
		}
		if g := guest[v.Name]; len(g) > 0 {
			var sum float64
			for _, x := range g {
				sum += x
			}
			vm.CPUGuestPct = sum / float64(len(g))
		}
		if p, ok := s[cDMPhysical][v.Name]; ok && p > 0 {
			vm.MemAssignedMB = int64(p)
		}
		vm.MemPressure = s.Get(cDMPressure, v.Name)
		for _, d := range v.Disks {
			dm := protocol.VMDiskMetrics{Path: d.Path, SizeBytes: d.SizeBytes, MaxBytes: d.MaxBytes}
			if inst, ok := storage[vhdInstance(d.Path)]; ok {
				dm.ReadIOPS, dm.WriteIOPS = s.Get(cVSDReads, inst), s.Get(cVSDWrites, inst)
				dm.ReadBps, dm.WriteBps = s.Get(cVSDRBytes, inst), s.Get(cVSDWBytes, inst)
			}
			vm.Disks = append(vm.Disks, dm)
		}
		insts := nics[v.Name]
		sort.Strings(insts)
		for i, mac := range v.MACs {
			nm := protocol.VMNICMetrics{MAC: mac}
			if i < len(insts) {
				nm.RxBps, nm.TxBps = s.Get(cVNARx, insts[i]), s.Get(cVNATx, insts[i])
			}
			vm.NICs = append(vm.NICs, nm)
		}
		out = append(out, vm)
	}
	return out
}
