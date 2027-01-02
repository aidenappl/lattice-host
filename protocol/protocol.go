// Package protocol is the lattice-api ⇄ lattice-host wire contract. It mirrors
// lattice-api socket/host_protocol.go field for field: change both sides
// together (APL-921), never one alone.
package protocol

import (
	"encoding/json"
	"time"
)

// Host -> API message types.
const (
	MsgHostRegistration = "host_registration"
	MsgHostMetrics      = "host_metrics"
	MsgHostInventory    = "host_inventory"
	MsgHostHealth       = "host_health"
	MsgHostUpdates      = "host_updates"
	MsgHostCapacity     = "host_capacity"
	MsgHostJobStatus    = "host_job_status"
)

// API -> host message types. Everything past host_refresh needs a writable
// module (Phase 3/4); until then the host refuses them.
const (
	MsgHostRefresh    = "host_refresh"
	MsgVMCreate       = "vm_create"
	MsgVMStart        = "vm_start"
	MsgVMStop         = "vm_stop"
	MsgVMResize       = "vm_resize"
	MsgVMDelete       = "vm_delete"
	MsgVMConsole      = "vm_console"
	MsgVMSeedDetach   = "vm_seed_detach"
	MsgVMAdopt        = "vm_adopt"
	MsgVMRelease      = "vm_release"
	MsgUpdatesInstall = "updates_install"
	MsgLicenceRearm   = "licence_rearm"
	MsgHostReboot     = "host_reboot"
	MsgHostUpdate     = "host_update"
	MsgImageBuild     = "image_build"
	MsgConnected      = "connected"
)

// Modules a host may report in writable_modules, and the module each
// write command belongs to.
const (
	ModuleHyperV         = "hyperv"
	ModuleWindowsUpdates = "windows.updates"
	ModuleWindowsLicence = "windows.licence"
	ModuleWindowsReboot  = "windows.reboot"
	ModuleAgentUpdate    = "agent.update"
	ModuleImagesBuild    = "images.build"
)

// CommandModule maps a write command to the module that must be writable.
var CommandModule = map[string]string{
	MsgVMCreate:       ModuleHyperV,
	MsgVMStart:        ModuleHyperV,
	MsgVMStop:         ModuleHyperV,
	MsgVMResize:       ModuleHyperV,
	MsgVMDelete:       ModuleHyperV,
	MsgVMConsole:      ModuleHyperV,
	MsgVMSeedDetach:   ModuleHyperV,
	MsgVMAdopt:        ModuleHyperV,
	MsgVMRelease:      ModuleHyperV,
	MsgUpdatesInstall: ModuleWindowsUpdates,
	MsgLicenceRearm:   ModuleWindowsLicence,
	MsgHostReboot:     ModuleWindowsReboot,
	MsgHostUpdate:     ModuleAgentUpdate,
	MsgImageBuild:     ModuleImagesBuild,
}

// Job statuses and the refusal error.
const (
	JobRunning           = "running"
	JobSucceeded         = "succeeded"
	JobFailed            = "failed"
	ErrModuleNotWritable = "module_not_writable"
	ErrUnknownCommand    = "unknown_command"
)

// Health statuses.
const (
	StatusOK      = "ok"
	StatusWarn    = "warn"
	StatusCrit    = "crit"
	StatusUnknown = "unknown"
)

// Capabilities a read-only host reports.
var Capabilities = []string{"core", "metrics", "health", "windows.updates", "hyperv", "agent.update", "images.build"}

// Envelope is what the host sends (same shape as the worker socket).
type Envelope struct {
	Type      string     `json:"type"`
	CommandID string     `json:"command_id,omitempty"`
	RequestID string     `json:"request_id,omitempty"`
	TraceID   string     `json:"trace_id,omitempty"`
	IssuedAt  *time.Time `json:"issued_at,omitempty"`
	Status    string     `json:"status,omitempty"`
	Payload   any        `json:"payload,omitempty"`
}

// Incoming is a message from the API.
type Incoming struct {
	Type      string          `json:"type"`
	CommandID string          `json:"command_id,omitempty"`
	RequestID string          `json:"request_id,omitempty"`
	TraceID   string          `json:"trace_id,omitempty"`
	Status    string          `json:"status,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// JoinRequest is POST /api/hosts/join.
type JoinRequest struct {
	JoinToken    string `json:"join_token"`
	Hostname     string `json:"hostname"`
	OSFamily     string `json:"os_family"`
	OSVersion    string `json:"os_version"`
	Hypervisor   string `json:"hypervisor"`
	AgentVersion string `json:"agent_version"`
}

// JoinResponse is its answer (inside the responder's data).
type JoinResponse struct {
	ServerID  int64  `json:"server_id"`
	HostToken string `json:"host_token"`
}

// Registration is host_registration.
type Registration struct {
	AgentVersion    string   `json:"agent_version"`
	Hostname        string   `json:"hostname"`
	OSFamily        string   `json:"os_family"`
	OSVersion       string   `json:"os_version"`
	Build           string   `json:"build"`
	UBR             int      `json:"ubr"`
	Edition         string   `json:"edition"`
	Hypervisor      string   `json:"hypervisor"`
	Capabilities    []string `json:"capabilities"`
	WritableModules []string `json:"writable_modules"`
}

// Metrics is host_metrics.
type Metrics struct {
	TS        time.Time        `json:"ts"`
	CPU       CPUMetrics       `json:"cpu"`
	Memory    MemoryMetrics    `json:"memory"`
	Disks     []DiskMetrics    `json:"disks"`
	Volumes   []VolumeSpace    `json:"volumes"`
	NICs      []NICMetrics     `json:"nics"`
	VSwitches []VSwitchTraffic `json:"vswitches"`
	VMs       []VMMetrics      `json:"vms"`
	Agent     AgentMetrics     `json:"agent"`
}

type CPUMetrics struct {
	LPCount           int       `json:"lp_count"`
	TotalRunPct       float64   `json:"total_run_pct"`
	HypervisorRunPct  float64   `json:"hypervisor_run_pct"`
	ParentPct         float64   `json:"parent_pct"`
	WaitPerDispatchNS float64   `json:"wait_per_dispatch_ns"`
	PerLPPct          []float64 `json:"per_lp_pct"`
}

type MemoryMetrics struct {
	TotalMB       int64 `json:"total_mb"`
	AvailableMB   int64 `json:"available_mb"`
	CommittedMB   int64 `json:"committed_mb"`
	HostReserveMB int64 `json:"host_reserve_mb"`
}

type DiskMetrics struct {
	Name           string  `json:"name"`
	ReadIOPS       float64 `json:"read_iops"`
	WriteIOPS      float64 `json:"write_iops"`
	ReadBps        float64 `json:"read_bps"`
	WriteBps       float64 `json:"write_bps"`
	ReadLatencyMS  float64 `json:"read_latency_ms"`
	WriteLatencyMS float64 `json:"write_latency_ms"`
	QueueLen       float64 `json:"queue_len"`
}

type VolumeSpace struct {
	Path       string `json:"path"`
	TotalBytes int64  `json:"total_bytes"`
	FreeBytes  int64  `json:"free_bytes"`
}

type NICMetrics struct {
	Name      string  `json:"name"`
	RxBps     float64 `json:"rx_bps"`
	TxBps     float64 `json:"tx_bps"`
	Errors    int64   `json:"errors"`
	Drops     int64   `json:"drops"`
	LinkUp    bool    `json:"link_up"`
	SpeedMbps int64   `json:"speed_mbps"`
}

type VSwitchTraffic struct {
	Name  string  `json:"name"`
	RxBps float64 `json:"rx_bps"`
	TxBps float64 `json:"tx_bps"`
}

type VMMetrics struct {
	HVID          string          `json:"hv_id"`
	Name          string          `json:"name"`
	State         string          `json:"state"`
	VCPUs         int             `json:"vcpus"`
	CPUGuestPct   float64         `json:"cpu_guest_pct"`
	MemAssignedMB int64           `json:"mem_assigned_mb"`
	MemDemandMB   int64           `json:"mem_demand_mb"`
	MemPressure   float64         `json:"mem_pressure"`
	Disks         []VMDiskMetrics `json:"disks"`
	NICs          []VMNICMetrics  `json:"nics"`
}

type VMDiskMetrics struct {
	Path      string  `json:"path"`
	ReadIOPS  float64 `json:"read_iops"`
	WriteIOPS float64 `json:"write_iops"`
	ReadBps   float64 `json:"read_bps"`
	WriteBps  float64 `json:"write_bps"`
	SizeBytes int64   `json:"size_bytes"`
	MaxBytes  int64   `json:"max_bytes"`
}

type VMNICMetrics struct {
	MAC   string  `json:"mac"`
	RxBps float64 `json:"rx_bps"`
	TxBps float64 `json:"tx_bps"`
}

type AgentMetrics struct {
	CPUPct float64 `json:"cpu_pct"`
	RSSMB  float64 `json:"rss_mb"`
}

// Inventory is host_inventory.
type Inventory struct {
	System    SystemInfo    `json:"system"`
	CPU       CPUInfo       `json:"cpu"`
	Memory    MemoryInfo    `json:"memory"`
	Disks     []DiskInfo    `json:"disks"`
	Volumes   []VolumeInfo  `json:"volumes"`
	NICs      []NICInfo     `json:"nics"`
	VSwitches []VSwitchInfo `json:"vswitches"`
	OS        OSInfo        `json:"os"`
	HyperV    HyperVInfo    `json:"hyperv"`
}

type SystemInfo struct {
	Manufacturer string `json:"manufacturer"`
	Model        string `json:"model"`
	Serial       string `json:"serial"`
	BIOSVersion  string `json:"bios_version"`
	BIOSDate     string `json:"bios_date"`
	SecureBoot   *bool  `json:"secure_boot"`
	TPM          *bool  `json:"tpm"`
}

type CPUInfo struct {
	Model          string `json:"model"`
	Sockets        int    `json:"sockets"`
	Cores          int    `json:"cores"`
	Threads        int    `json:"threads"`
	BaseMHz        int    `json:"base_mhz"`
	MaxMHz         int    `json:"max_mhz"`
	Virtualization bool   `json:"virtualization"`
}

type MemoryInfo struct {
	TotalMB    int64      `json:"total_mb"`
	DIMMs      []DIMMInfo `json:"dimms"`
	SlotsTotal int        `json:"slots_total"`
	ECC        bool       `json:"ecc"`
}

type DIMMInfo struct {
	Slot         string `json:"slot"`
	SizeMB       int64  `json:"size_mb"`
	SpeedMHz     int    `json:"speed_mhz"`
	PartNumber   string `json:"part_number"`
	Manufacturer string `json:"manufacturer"`
}

type DiskInfo struct {
	ID        string `json:"id"`
	Model     string `json:"model"`
	Serial    string `json:"serial"`
	Firmware  string `json:"firmware"`
	SizeBytes int64  `json:"size_bytes"`
	MediaType string `json:"media_type"`
	BusType   string `json:"bus_type"`
}

type VolumeInfo struct {
	Path      string `json:"path"`
	Label     string `json:"label"`
	FS        string `json:"fs"`
	SizeBytes int64  `json:"size_bytes"`
	FreeBytes int64  `json:"free_bytes"`
	BitLocker string `json:"bitlocker"`
}

type NICInfo struct {
	Name          string `json:"name"`
	MAC           string `json:"mac"`
	SpeedMbps     int64  `json:"speed_mbps"`
	DriverVersion string `json:"driver_version"`
	VSwitch       string `json:"vswitch"`
}

type VSwitchInfo struct {
	Name string `json:"name"`
	Type string `json:"type"`
	NIC  string `json:"nic"`
	VLAN *int   `json:"vlan"`
}

type OSInfo struct {
	Edition     string `json:"edition"`
	Version     string `json:"version"`
	Build       string `json:"build"`
	UBR         int    `json:"ubr"`
	InstallDate string `json:"install_date"`
	Domain      string `json:"domain"`
	Timezone    string `json:"timezone"`
	TimeSource  string `json:"time_source"`
}

type HyperVInfo struct {
	Version       string `json:"version"`
	NUMANodes     int    `json:"numa_nodes"`
	VMPath        string `json:"vm_path"`
	VHDPath       string `json:"vhd_path"`
	LiveMigration bool   `json:"live_migration"`
}

// Health is host_health.
type Health struct {
	Checks []HealthCheck `json:"checks"`
}

type HealthCheck struct {
	Key        string         `json:"key"`
	Status     string         `json:"status"`
	Summary    string         `json:"summary"`
	Evidence   map[string]any `json:"evidence"`
	ObservedAt time.Time      `json:"observed_at"`
}

// Health check keys.
const (
	CheckDiskHealth         = "disk.health"
	CheckDiskReliability    = "disk.reliability"
	CheckHardwareWHEA       = "hardware.whea"
	CheckUnexpectedShutdown = "os.unexpected_shutdown"
	CheckNTFSEvents         = "disk.ntfs_events"
	CheckVSSWriters         = "vss.writers"
	CheckTimeDrift          = "time.drift"
	CheckHyperVServices     = "hyperv.services"
	CheckVMIntegration      = "vm.integration"
	CheckCheckpointsAge     = "checkpoints.age"
	CheckOverprovisioning   = "storage.overprovisioning"
	CheckCertsExpiring      = "certs.expiring"
)

// Updates is host_updates.
type Updates struct {
	CheckedAt          time.Time       `json:"checked_at"`
	CheckOK            bool            `json:"check_ok"`
	CheckError         string          `json:"check_error"`
	Source             string          `json:"source"`
	Pending            []PendingUpdate `json:"pending"`
	History            []UpdateHistory `json:"history"`
	RebootPending      bool            `json:"reboot_pending"`
	RebootPendingSince *time.Time      `json:"reboot_pending_since"`
	RebootReasons      []string        `json:"reboot_reasons"`
	Licence            Licence         `json:"licence"`
	Defender           Defender        `json:"defender"`
}

type PendingUpdate struct {
	ID             string     `json:"id"`
	Title          string     `json:"title"`
	Classification string     `json:"classification"`
	Severity       string     `json:"severity"`
	SizeBytes      int64      `json:"size_bytes"`
	ReleasedAt     *time.Time `json:"released_at"`
	RebootRequired bool       `json:"reboot_required"`
}

type UpdateHistory struct {
	ID          string     `json:"id"`
	Title       string     `json:"title"`
	Result      string     `json:"result"`
	HResult     string     `json:"hresult"`
	InstalledAt *time.Time `json:"installed_at"`
}

type Licence struct {
	Name            string     `json:"name"`
	Status          string     `json:"status"`
	Eval            bool       `json:"eval"`
	ExpiresAt       *time.Time `json:"expires_at"`
	RearmsRemaining *int       `json:"rearms_remaining"`
}

type Defender struct {
	Enabled             bool    `json:"enabled"`
	DefinitionsVersion  string  `json:"definitions_version"`
	DefinitionsAgeHours float64 `json:"definitions_age_hours"`
}

// Capacity is host_capacity.
type Capacity struct {
	LogicalProcessors int           `json:"logical_processors"`
	MemoryTotalMB     int64         `json:"memory_total_mb"`
	VMs               []CapacityVM  `json:"vms"`
	Storage           []VolumeSpace `json:"storage"`
	VSwitches         []VSwitchInfo `json:"vswitches"`
	Images            []Image       `json:"images"`
	// MaintHelper says how windows.* maintenance can run here (APL-931):
	// "not_needed" (the agent is elevated: LocalSystem on a domain
	// controller), "present" (not elevated; the SYSTEM task LatticeHostMaint
	// is registered and runnable by the service account) or "missing"
	// (neither: updates_install, licence_rearm and host_reboot are refused
	// with maint_helper_missing, so the API should not plan them).
	MaintHelper string `json:"maint_helper,omitempty"`
	// MaintHelperVersion is the release of the helper's protected copy
	// (C:\Program Files\Lattice Host Maint) when maint_helper is present. The
	// agent sends helper_update after its own update; an older value means
	// that failed (re-run lattice-host service install-helper).
	MaintHelperVersion string `json:"maint_helper_version,omitempty"`
}

// Values of Capacity.MaintHelper.
const (
	MaintHelperNotNeeded = "not_needed"
	MaintHelperPresent   = "present"
	MaintHelperMissing   = "missing"
)

type CapacityVM struct {
	HVID        string `json:"hv_id"`
	Name        string `json:"name"`
	Notes       string `json:"notes"`
	State       string `json:"state"`
	VCPUs       int    `json:"vcpus"`
	StartupMB   int64  `json:"startup_mb"`
	AssignedMB  int64  `json:"assigned_mb"`
	LatticeVMID *int64 `json:"lattice_vm_id"`
	// IPs are the guest's addresses from its network adapters' KVP data
	// (integration services), IPv4 and IPv6, link-local fe80:: dropped; MACs
	// are its adapters' MACs as 00:15:5d:0a:0b:0c. Both cover every VM,
	// managed or not, and are [] (never null) when there is nothing, e.g. a VM
	// that is off. lattice-api matches a VM to adopt to its worker by IP
	// (APL-1369). Absent from agents older than v0.0.18.
	IPs  []string `json:"ips"`
	MACs []string `json:"macs"`
}

type Image struct {
	Name      string     `json:"name"`
	OS        string     `json:"os"`
	Version   string     `json:"version"`
	Path      string     `json:"path"`
	SHA256    string     `json:"sha256"`
	SizeBytes int64      `json:"size_bytes"`
	BuiltAt   *time.Time `json:"built_at"`
}

// JobStatus is host_job_status.
type JobStatus struct {
	JobID  string         `json:"job_id"`
	Kind   string         `json:"kind"`
	Step   string         `json:"step"`
	Status string         `json:"status"`
	Error  string         `json:"error"`
	Detail map[string]any `json:"detail"`
}

// Refresh is host_refresh's payload.
type Refresh struct {
	What string `json:"what"`
}

// --- Hyper-V write commands (APL-930). The host runs them only when
// "hyperv" is in writable_modules, and only on VMs whose Notes carry
// "lattice-vm:<lattice_vm_id>". Every command reports host_job_status
// (running per step, then succeeded or failed) with job_id echoed.

// VMCreate is vm_create. Idempotent on LatticeVMID: a repeat resumes the
// step journal, or succeeds at once if the VM is already built.
type VMCreate struct {
	JobID       string `json:"job_id"`
	LatticeVMID int64  `json:"lattice_vm_id"`
	// Name is the Hyper-V VM name (default "lattice-vm-<id>").
	Name    string `json:"name"`
	VCPUs   int    `json:"vcpus"`
	RAMMB   int64  `json:"ram_mb"`
	DiskGB  int64  `json:"disk_gb"`
	Image   string `json:"image"`
	VSwitch string `json:"vswitch"`
	// MAC is the static MAC, 12 hex digits with or without separators.
	MAC    string `json:"mac"`
	VLANID *int   `json:"vlan_id,omitempty"`
	// StoragePath is where the VM's folder goes (default: the host's
	// VirtualHardDiskPath).
	StoragePath string `json:"storage_path,omitempty"`
	// Seed is the NoCloud data: user-data (with the single-use join
	// command), meta-data and optional network-config.
	Seed VMSeed `json:"seed"`
	// KeepOnFailure leaves a half-built VM for debugging (default true);
	// false rolls back every completed step.
	KeepOnFailure *bool `json:"keep_on_failure,omitempty"`
	// StartDelayS is the automatic start delay after a host boot.
	StartDelayS int `json:"start_delay_s,omitempty"`
}

type VMSeed struct {
	UserData      string `json:"user_data"`
	MetaData      string `json:"meta_data"`
	NetworkConfig string `json:"network_config,omitempty"`
}

// VMRef is vm_start and vm_delete.
type VMRef struct {
	JobID       string `json:"job_id"`
	LatticeVMID int64  `json:"lattice_vm_id"`
}

// VMStop is vm_stop: a guest shutdown, then a hard power-off after
// TimeoutS (default 120); Force skips straight to power-off.
type VMStop struct {
	JobID       string `json:"job_id"`
	LatticeVMID int64  `json:"lattice_vm_id"`
	TimeoutS    int    `json:"timeout_s,omitempty"`
	Force       bool   `json:"force,omitempty"`
}

// VMResize is vm_resize. CPU or RAM changes stop the VM (gracefully),
// apply, and start it again if it was running; a larger disk grows online.
// Disks never shrink.
type VMResize struct {
	JobID       string `json:"job_id"`
	LatticeVMID int64  `json:"lattice_vm_id"`
	VCPUs       *int   `json:"vcpus,omitempty"`
	RAMMB       *int64 `json:"ram_mb,omitempty"`
	DiskGB      *int64 `json:"disk_gb,omitempty"`
	TimeoutS    int    `json:"timeout_s,omitempty"`
}

// vm_seed_detach (payload VMRef): once the runner has joined, remove the
// seed DVD drive and delete seed.iso (it carries the worker token). Works on
// a running VM; idempotent. Detail {removed_drives, deleted_iso}.

// VMConsole is vm_console: the tail of COM1. The answer is a succeeded
// host_job_status with detail {lines: [...], truncated}.
type VMConsole struct {
	JobID       string `json:"job_id"`
	LatticeVMID int64  `json:"lattice_vm_id"`
	Lines       int    `json:"lines,omitempty"`
}

// VMAdopt is vm_adopt and vm_release (APL-1369): they only change the Notes
// of an existing VM, addressed by its Hyper-V id (a GUID). vm_adopt adds
// "lattice-vm:<lattice_vm_id>" and keeps the rest of the Notes; the same
// marker again succeeds with detail.already_adopted, another id's marker
// fails vm_already_adopted. vm_release removes exactly that marker (detail
// released false when it was not there). Neither starts, stops or changes
// the VM itself. Detail {hv_id, vm_name, state}.
type VMAdopt struct {
	JobID       string `json:"job_id"`
	HVID        string `json:"hv_id"`
	LatticeVMID int64  `json:"lattice_vm_id"`
}

// vm_create step names, in order, as reported in host_job_status.step.
const (
	StepCloneImage = "clone_image"
	StepResizeDisk = "resize_disk"
	StepSeedISO    = "seed_iso"
	StepNewVM      = "new_vm"
	StepConfigure  = "configure"
	StepStart      = "start"
	StepRollback   = "rollback"
)

// Errors in host_job_status.error besides module_not_writable.
const (
	ErrBadRequest = "bad_request"
	ErrNotManaged = "vm_not_managed"
	ErrNotFound   = "vm_not_found"
	ErrNoImage    = "image_not_found"
	ErrStepFailed = "step_failed"
	ErrBusy       = "vm_busy"
	// ErrAlreadyAdopted: vm_adopt found another Lattice id's marker on the VM.
	ErrAlreadyAdopted = "vm_already_adopted"
)

// --- Windows maintenance commands (APL-931). The API plans, drains and
// shuts VMs down; the host only does the one local step asked of it and
// reports host_job_status with job_id echoed.

// UpdatesInstall is updates_install: download and install pending Windows
// updates through the Windows Update Agent. It never reboots; detail
// reports reboot_required and the API sends host_reboot.
type UpdatesInstall struct {
	JobID string `json:"job_id"`
	// IDs are update ids from host_updates.pending; empty installs every
	// pending software update that needs no user input.
	IDs []string `json:"ids,omitempty"`
}

// LicenceRearm is licence_rearm: rearm an evaluation licence. Refused
// unless the edition is an evaluation with rearms left. Takes effect after
// host_reboot.
type LicenceRearm struct {
	JobID string `json:"job_id"`
}

// HostReboot is host_reboot. Refused while a Lattice-managed VM is running
// unless AllowRunningVMs. The job reports succeeded once the restart is
// scheduled; the agent reconnecting after boot is the verification.
type HostReboot struct {
	JobID           string `json:"job_id"`
	Reason          string `json:"reason"`
	DelayS          int    `json:"delay_s,omitempty"`
	AllowRunningVMs bool   `json:"allow_running_vms,omitempty"`
}

// Maintenance steps (host_job_status.step).
const (
	StepSearch   = "search"
	StepDownload = "download"
	StepInstall  = "install"
	StepRearm    = "rearm"
	StepSchedule = "schedule_reboot"
)

// Maintenance errors.
const (
	ErrNotEval     = "licence_not_eval"
	ErrNoRearms    = "no_rearms_left"
	ErrVMsRunning  = "vms_running"
	ErrNoneToApply = "nothing_to_install"
	// ErrMaintHelperMissing: the agent is not elevated and the SYSTEM
	// maintenance task is not installed (host_capacity.maint_helper
	// "missing"); run lattice-host service install-helper as an admin.
	ErrMaintHelperMissing = "maint_helper_missing"
)

// --- Agent self-update (APL-1024, module agent.update).

// HostUpdate is host_update: replace lattice-host with release Version
// (vX.Y.Z) from GitHub and restart. Same version succeeds as a no-op; an
// older one is refused (downgrade_refused) unless AllowDowngrade. Progress
// is host_job_status running with step downloading, verifying, swapping,
// restarting; the final succeeded (detail.version) comes from the NEW
// process after it is connected, or failed update_rolled_back from the old
// one when the new binary crashed twice or did not connect within 5 min.
type HostUpdate struct {
	JobID          string `json:"job_id"`
	Version        string `json:"version"`
	AllowDowngrade bool   `json:"allow_downgrade,omitempty"`
}

// host_update steps.
const (
	StepDownloading = "downloading"
	StepVerifying   = "verifying"
	StepSwapping    = "swapping"
	StepRestarting  = "restarting"
)

// --- Golden-image build (APL-928, module images.build).

// ImageBuild is image_build: rebuild a golden image on this host from
// Ubuntu's cloud image (the embedded build.ps1) and register it. Image is
// "ubuntu-2404" (the only one); RunnerRef "latest" (default) or vX.Y.Z.
// Progress is host_job_status running, step "build", detail {minutes,
// state, line} at most every 15 s; succeeded carries {image, version,
// build_dir}; failed (image_build_failed) carries {message, console: the
// last 40 build-VM console lines, redacted}. One build or maintenance
// command at a time (vm_busy).
type ImageBuild struct {
	JobID     string `json:"job_id"`
	Image     string `json:"image"`
	RunnerRef string `json:"runner_ref,omitempty"`
}

// image_build step and error.
const (
	StepBuild           = "build"
	ErrImageBuildFailed = "image_build_failed"
)
