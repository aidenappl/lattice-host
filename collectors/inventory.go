package collectors

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
)

type inventoryRaw struct {
	System struct {
		Manufacturer string `json:"manufacturer"`
		Model        string `json:"model"`
		Serial       string `json:"serial"`
		BIOSVersion  string `json:"bios_version"`
		BIOSDate     string `json:"bios_date"`
		SecureBoot   *bool  `json:"secure_boot"`
		TPM          *bool  `json:"tpm"`
	} `json:"system"`
	CPU struct {
		Model                  string `json:"model"`
		Sockets                int    `json:"sockets"`
		Cores                  int    `json:"cores"`
		Threads                int    `json:"threads"`
		BaseMHz                int    `json:"base_mhz"`
		MaxMHz                 int    `json:"max_mhz"`
		HypervisorPresent      bool   `json:"hypervisor_present"`
		FirmwareVirtualization bool   `json:"firmware_virtualization"`
	} `json:"cpu"`
	Memory struct {
		TotalBytes      int64 `json:"total_bytes"`
		SlotsTotal      int   `json:"slots_total"`
		ErrorCorrection int   `json:"error_correction"`
		DIMMs           ps.List[struct {
			Slot         string `json:"slot"`
			SizeBytes    int64  `json:"size_bytes"`
			SpeedMHz     int    `json:"speed_mhz"`
			PartNumber   string `json:"part_number"`
			Manufacturer string `json:"manufacturer"`
		}] `json:"dimms"`
	} `json:"memory"`
	Disks ps.List[struct {
		ID        string `json:"id"`
		Model     string `json:"model"`
		Serial    string `json:"serial"`
		Firmware  string `json:"firmware"`
		SizeBytes int64  `json:"size_bytes"`
		MediaType string `json:"media_type"`
		BusType   string `json:"bus_type"`
	}] `json:"disks"`
	Volumes ps.List[protocol.VolumeInfo] `json:"volumes"`
	NICs    ps.List[struct {
		Name          string `json:"name"`
		MAC           string `json:"mac"`
		SpeedBps      int64  `json:"speed_bps"`
		DriverVersion string `json:"driver_version"`
		VSwitch       string `json:"vswitch"`
	}] `json:"nics"`
	VSwitches ps.List[vswitchRaw] `json:"vswitches"`
	OS        struct {
		protocol.OSInfo
		EditionID string `json:"edition_id"`
	} `json:"os"`
	HyperV protocol.HyperVInfo `json:"hyperv"`
}

// Get-PhysicalDisk enums arrive as numbers through CIM.
var mediaTypes = map[string]string{"0": "unspecified", "3": "hdd", "4": "ssd", "5": "scm"}
var busTypes = map[string]string{
	"1": "scsi", "3": "ata", "6": "fibre_channel", "7": "usb", "8": "raid", "9": "iscsi",
	"10": "sas", "11": "sata", "12": "sd", "13": "mmc", "15": "file_backed_virtual", "16": "storage_spaces", "17": "nvme",
}

func enumName(m map[string]string, v string) string {
	if n, ok := m[v]; ok {
		return n
	}
	if v == "" {
		return "unknown"
	}
	return strings.ToLower(v)
}

// Inventory is host_inventory.
func (c *Collector) Inventory(ctx context.Context) (protocol.Inventory, error) {
	var raw inventoryRaw
	if err := c.PS.JSON(ctx, "inventory", scriptInventory, &raw); err != nil {
		return protocol.Inventory{}, err
	}
	return buildInventory(raw), nil
}

func buildInventory(raw inventoryRaw) protocol.Inventory {
	inv := protocol.Inventory{
		System: protocol.SystemInfo(raw.System),
		CPU: protocol.CPUInfo{
			Model: raw.CPU.Model, Sockets: raw.CPU.Sockets, Cores: raw.CPU.Cores, Threads: raw.CPU.Threads,
			BaseMHz: raw.CPU.BaseMHz, MaxMHz: raw.CPU.MaxMHz,
			// Firmware reports VT-x off to the parent once the hypervisor owns
			// it, so a running hypervisor counts as virtualization on.
			Virtualization: raw.CPU.HypervisorPresent || raw.CPU.FirmwareVirtualization,
		},
		Memory: protocol.MemoryInfo{
			TotalMB: raw.Memory.TotalBytes >> 20, SlotsTotal: raw.Memory.SlotsTotal,
			// Win32_PhysicalMemoryArray.MemoryErrorCorrection: 5 single-bit
			// ECC, 6 multi-bit ECC, 7 CRC.
			ECC:   raw.Memory.ErrorCorrection >= 5,
			DIMMs: []protocol.DIMMInfo{},
		},
		Disks:     []protocol.DiskInfo{},
		Volumes:   append([]protocol.VolumeInfo{}, raw.Volumes...),
		NICs:      []protocol.NICInfo{},
		VSwitches: []protocol.VSwitchInfo{},
		OS:        raw.OS.OSInfo,
		HyperV:    raw.HyperV,
	}
	for _, d := range raw.Memory.DIMMs {
		inv.Memory.DIMMs = append(inv.Memory.DIMMs, protocol.DIMMInfo{Slot: d.Slot, SizeMB: d.SizeBytes >> 20,
			SpeedMHz: d.SpeedMHz, PartNumber: d.PartNumber, Manufacturer: d.Manufacturer})
	}
	for _, d := range raw.Disks {
		inv.Disks = append(inv.Disks, protocol.DiskInfo{ID: d.ID, Model: d.Model, Serial: d.Serial, Firmware: d.Firmware,
			SizeBytes: d.SizeBytes, MediaType: enumName(mediaTypes, d.MediaType), BusType: enumName(busTypes, d.BusType)})
	}
	for _, n := range raw.NICs {
		inv.NICs = append(inv.NICs, protocol.NICInfo{Name: n.Name, MAC: n.MAC, SpeedMbps: n.SpeedBps / 1_000_000,
			DriverVersion: n.DriverVersion, VSwitch: n.VSwitch})
	}
	for _, s := range raw.VSwitches {
		inv.VSwitches = append(inv.VSwitches, protocol.VSwitchInfo{Name: s.Name, Type: s.Type, NIC: s.NIC})
	}
	return inv
}

// InventoryHash fingerprints an inventory, ignoring free space (which moves
// every minute), so the agent sends it again only when hardware or config
// changed.
func InventoryHash(inv protocol.Inventory) string {
	vols := make([]protocol.VolumeInfo, len(inv.Volumes))
	copy(vols, inv.Volumes)
	for i := range vols {
		vols[i].FreeBytes = 0
	}
	inv.Volumes = vols
	b, _ := json.Marshal(inv)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Registration builds host_registration from an inventory.
func Registration(inv protocol.Inventory, hostname, version string, writable []string) protocol.Registration {
	if writable == nil {
		writable = []string{}
	}
	return protocol.Registration{
		AgentVersion: version, Hostname: hostname, OSFamily: "windows",
		OSVersion: inv.OS.Version, Build: inv.OS.Build, UBR: inv.OS.UBR, Edition: inv.OS.Edition,
		Hypervisor: "hyperv", Capabilities: protocol.Capabilities, WritableModules: writable,
	}
}
