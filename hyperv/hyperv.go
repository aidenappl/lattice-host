// Package hyperv runs the Hyper-V write commands (vm_create, vm_start,
// vm_stop, vm_resize, vm_delete, vm_console) for APL-930, and vm_adopt /
// vm_release (APL-1369), which only add or remove that marker in an existing
// VM's Notes. It only acts on
// VMs whose Notes carry "lattice-vm:<id>", keeps a step journal per VM under
// the agent directory so a create can resume or roll back, and is reached
// only when "hyperv" is in writable_modules (the agent checks).
package hyperv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aidenappl/lattice-host/console"
	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
	"github.com/aidenappl/lattice-host/seed"
)

// Report sends one host_job_status.
type Report = func(protocol.JobStatus)

// Manager runs the commands.
type Manager struct {
	PS ps.Executor
	// Dir is the agent directory: jobs/ (journals) and images/.
	Dir     string
	Console *console.Manager
	Now     func() time.Time
	// CopyFile copies the golden image (swapped in tests).
	CopyFile func(src, dst string) error
	// Refresh asks for a capacity collection after vm_adopt/vm_release
	// changed the Notes, so host_capacity shows it at once (optional).
	Refresh func()

	locks sync.Map // lattice VM id -> *sync.Mutex
	// notesMu serialises vm_adopt/vm_release: the per-id lock alone would
	// let two ids race for one VM.
	notesMu sync.Mutex
}

// New builds a manager.
func New(exec ps.Executor, dir string, con *console.Manager) *Manager {
	return &Manager{PS: exec, Dir: dir, Console: con, Now: time.Now, CopyFile: copyFile}
}

// Commands are the message types this module handles.
var Commands = []string{protocol.MsgVMCreate, protocol.MsgVMStart, protocol.MsgVMStop, protocol.MsgVMResize, protocol.MsgVMDelete, protocol.MsgVMConsole, protocol.MsgVMSeedDetach,
	protocol.MsgVMAdopt, protocol.MsgVMRelease}

// jobError carries a protocol error code with its cause.
type jobError struct {
	code string
	step string
	err  error
}

func (e *jobError) Error() string { return e.err.Error() }

func fail(code string, format string, a ...any) error {
	return &jobError{code: code, err: fmt.Errorf(format, a...)}
}

// Handle runs one command to completion, reporting as it goes. It never
// returns an error: the outcome is the last host_job_status.
func (m *Manager) Handle(ctx context.Context, kind string, payload json.RawMessage, report Report) {
	var ref protocol.VMRef
	_ = json.Unmarshal(payload, &ref)
	st := protocol.JobStatus{JobID: ref.JobID, Kind: kind, Detail: map[string]any{}}
	send := func(step, status string, detail map[string]any, err error) {
		s := st
		s.Step, s.Status = step, status
		s.Detail = map[string]any{"lattice_vm_id": ref.LatticeVMID}
		for k, v := range detail {
			s.Detail[k] = v
		}
		if err != nil {
			var je *jobError
			if errors.As(err, &je) {
				s.Error = je.code
				if je.step != "" {
					s.Step = je.step
				}
			} else {
				s.Error = protocol.ErrStepFailed
			}
			s.Detail["message"] = console.Redact(err.Error())
		}
		report(s)
	}
	if ref.LatticeVMID <= 0 {
		send("", protocol.JobFailed, nil, fail(protocol.ErrBadRequest, "lattice_vm_id is required"))
		return
	}
	mu := m.lock(ref.LatticeVMID)
	if !mu.TryLock() {
		send("", protocol.JobFailed, nil, fail(protocol.ErrBusy, "another command is running on lattice VM %d", ref.LatticeVMID))
		return
	}
	defer mu.Unlock()
	progress := func(step string, detail map[string]any) { send(step, protocol.JobRunning, detail, nil) }

	var detail map[string]any
	var err error
	switch kind {
	case protocol.MsgVMCreate:
		var req protocol.VMCreate
		if err = json.Unmarshal(payload, &req); err == nil {
			detail, err = m.create(ctx, req, progress)
		}
	case protocol.MsgVMStart:
		detail, err = m.start(ctx, ref.LatticeVMID)
	case protocol.MsgVMStop:
		var req protocol.VMStop
		if err = json.Unmarshal(payload, &req); err == nil {
			detail, err = m.stop(ctx, req)
		}
	case protocol.MsgVMResize:
		var req protocol.VMResize
		if err = json.Unmarshal(payload, &req); err == nil {
			detail, err = m.resize(ctx, req, progress)
		}
	case protocol.MsgVMDelete:
		detail, err = m.delete(ctx, ref.LatticeVMID, progress)
	case protocol.MsgVMSeedDetach:
		detail, err = m.seedDetach(ctx, ref.LatticeVMID)
	case protocol.MsgVMConsole:
		var req protocol.VMConsole
		if err = json.Unmarshal(payload, &req); err == nil {
			detail, err = m.consoleTail(ctx, req)
		}
	case protocol.MsgVMAdopt, protocol.MsgVMRelease:
		var req protocol.VMAdopt
		if err = json.Unmarshal(payload, &req); err == nil {
			if kind == protocol.MsgVMAdopt {
				detail, err = m.adopt(ctx, req)
			} else {
				detail, err = m.release(ctx, req)
			}
		}
	default:
		err = fail(protocol.ErrUnknownCommand, "unknown command %q", kind)
	}
	if err != nil {
		send("", protocol.JobFailed, detail, err)
		return
	}
	send("", protocol.JobSucceeded, detail, nil)
}

func (m *Manager) lock(id int64) *sync.Mutex {
	v, _ := m.locks.LoadOrStore(id, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// --- finding managed VMs ---

type managedVM struct {
	HVID      string          `json:"hv_id"`
	Name      string          `json:"name"`
	State     string          `json:"state"`
	Notes     string          `json:"notes"`
	Path      string          `json:"path"`
	VCPUs     int             `json:"vcpus"`
	StartupMB int64           `json:"startup_mb"`
	Disks     ps.List[string] `json:"disks"`
	DVDs      ps.List[string] `json:"dvds"`
}

// Marker is the Notes text that makes a VM Lattice's.
func Marker(id int64) string { return "lattice-vm:" + strconv.FormatInt(id, 10) }

// IsManaged reports whether notes carry exactly this id's marker.
func IsManaged(notes string, id int64) bool {
	return regexp.MustCompile(`(^|\s)` + regexp.QuoteMeta(Marker(id)) + `(\s|$)`).MatchString(notes)
}

// find returns the one VM marked with id, nil if none. Two marked VMs is an
// error: something outside Lattice copied the marker.
func (m *Manager) find(ctx context.Context, id int64) (*managedVM, error) {
	var vms ps.List[managedVM]
	if err := m.PS.JSON(ctx, "vm_find", ps.WithParams(scriptFind, map[string]any{"id": id}), &vms); err != nil {
		return nil, err
	}
	var hits []managedVM
	for _, v := range vms {
		if IsManaged(v.Notes, id) {
			hits = append(hits, v)
		}
	}
	switch len(hits) {
	case 0:
		return nil, nil
	case 1:
		return &hits[0], nil
	}
	return nil, fail(protocol.ErrBadRequest, "%d VMs carry %s; refusing to guess", len(hits), Marker(id))
}

func (m *Manager) mustFind(ctx context.Context, id int64) (*managedVM, error) {
	vm, err := m.find(ctx, id)
	if err != nil {
		return nil, err
	}
	if vm == nil {
		return nil, fail(protocol.ErrNotFound, "no VM carries %s", Marker(id))
	}
	return vm, nil
}

func (m *Manager) run(ctx context.Context, name, script string, params any, out any) error {
	if out == nil {
		out = &map[string]any{}
	}
	return m.PS.JSON(ctx, name, ps.WithParams(script, params), out)
}

// --- vm_create ---

// journal is jobs/vm-<id>.json: the steps a create completed and what they
// made, so a repeat resumes and a failure can roll back. It never holds the
// seed itself (it carries a join token), only its hash.
type journal struct {
	LatticeVMID int64     `json:"lattice_vm_id"`
	Name        string    `json:"name"`
	Dir         string    `json:"dir"`
	VHDPath     string    `json:"vhd_path"`
	ISOPath     string    `json:"iso_path"`
	HVID        string    `json:"hv_id,omitempty"`
	SeedSHA256  string    `json:"seed_sha256"`
	Done        []string  `json:"done"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func (m *Manager) journalPath(id int64) string {
	return filepath.Join(m.Dir, "jobs", fmt.Sprintf("vm-%d.json", id))
}

func (m *Manager) loadJournal(id int64) (*journal, error) {
	b, err := os.ReadFile(m.journalPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var j journal
	return &j, json.Unmarshal(b, &j)
}

func (m *Manager) saveJournal(j *journal) error {
	j.UpdatedAt = m.Now().UTC()
	b, _ := json.MarshalIndent(j, "", "  ")
	if err := os.MkdirAll(filepath.Dir(m.journalPath(j.LatticeVMID)), 0o750); err != nil {
		return err
	}
	return os.WriteFile(m.journalPath(j.LatticeVMID), b, 0o640)
}

func (j *journal) done(step string) bool { return slices.Contains(j.Done, step) }

var reMAC = regexp.MustCompile(`^[0-9A-F]{12}$`)

// NormalizeMAC turns "00-15-5D-0A-0B-0C" or "00:15:5d:…" into Hyper-V's
// "00155D0A0B0C".
func NormalizeMAC(s string) (string, error) {
	m := strings.ToUpper(strings.NewReplacer("-", "", ":", "", ".", "").Replace(s))
	if !reMAC.MatchString(m) {
		return "", fmt.Errorf("mac %q is not 12 hex digits", s)
	}
	return m, nil
}

var reVMName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

func validateCreate(r *protocol.VMCreate) error {
	switch {
	case r.VCPUs < 1 || r.VCPUs > 240:
		return fail(protocol.ErrBadRequest, "vcpus must be 1-240")
	case r.RAMMB < 512 || r.RAMMB%2 != 0:
		return fail(protocol.ErrBadRequest, "ram_mb must be an even number of at least 512")
	case r.DiskGB < 8 || r.DiskGB > 64*1024:
		return fail(protocol.ErrBadRequest, "disk_gb must be 8-65536")
	case r.Image == "" || strings.ContainsAny(r.Image, `/\.:`):
		return fail(protocol.ErrBadRequest, "image must be a registered image name")
	case r.VSwitch == "":
		return fail(protocol.ErrBadRequest, "vswitch is required")
	case r.Seed.UserData == "" || r.Seed.MetaData == "":
		return fail(protocol.ErrBadRequest, "seed.user_data and seed.meta_data are required")
	}
	if r.Name == "" {
		r.Name = fmt.Sprintf("lattice-vm-%d", r.LatticeVMID)
	}
	if !reVMName.MatchString(r.Name) {
		return fail(protocol.ErrBadRequest, "name %q is not a valid VM name", r.Name)
	}
	mac, err := NormalizeMAC(r.MAC)
	if err != nil {
		return fail(protocol.ErrBadRequest, "%v", err)
	}
	r.MAC = mac
	if r.VLANID != nil && (*r.VLANID < 1 || *r.VLANID > 4094) {
		return fail(protocol.ErrBadRequest, "vlan_id must be 1-4094")
	}
	if r.StartDelayS < 0 || r.StartDelayS > 3600 {
		return fail(protocol.ErrBadRequest, "start_delay_s must be 0-3600")
	}
	return nil
}

// imagePath finds a registered image: images/<name>/manifest.json's path,
// else the only .vhdx in that folder.
func (m *Manager) imagePath(name string) (string, error) {
	dir := filepath.Join(m.Dir, "images", name)
	var man protocol.Image
	if b, err := os.ReadFile(filepath.Join(dir, "manifest.json")); err == nil && json.Unmarshal(b, &man) == nil && man.Path != "" {
		if _, err := os.Stat(man.Path); err == nil {
			return man.Path, nil
		}
	}
	vhdx, _ := filepath.Glob(filepath.Join(dir, "*.vhdx"))
	if len(vhdx) == 1 {
		return vhdx[0], nil
	}
	return "", fail(protocol.ErrNoImage, "image %q is not registered on this host", name)
}

func seedHash(s protocol.VMSeed) string {
	h := sha256.Sum256([]byte(s.UserData + "\x00" + s.MetaData + "\x00" + s.NetworkConfig))
	return hex.EncodeToString(h[:])
}

func (m *Manager) create(ctx context.Context, req protocol.VMCreate, progress func(string, map[string]any)) (map[string]any, error) {
	if err := validateCreate(&req); err != nil {
		return nil, err
	}
	id := req.LatticeVMID
	j, err := m.loadJournal(id)
	if err != nil {
		return nil, err
	}
	existing, err := m.find(ctx, id)
	if err != nil {
		return nil, err
	}
	if j == nil {
		if existing != nil {
			// Built before (journal lost, or made by an earlier agent): adopt it.
			return map[string]any{"hv_id": existing.HVID, "vm_name": existing.Name, "adopted": true}, nil
		}
		storage := req.StoragePath
		if storage == "" {
			var paths struct {
				VHDPath string `json:"vhd_path"`
			}
			if err := m.run(ctx, "vm_host_paths", scriptHostPaths, map[string]any{}, &paths); err != nil {
				return nil, err
			}
			storage = paths.VHDPath
		}
		if storage == "" {
			return nil, fail(protocol.ErrBadRequest, "no storage_path and the host has no VirtualHardDiskPath")
		}
		dir := filepath.Join(storage, fmt.Sprintf("lattice-vm-%d", id))
		j = &journal{LatticeVMID: id, Name: req.Name, Dir: dir, VHDPath: filepath.Join(dir, "disk0.vhdx"),
			ISOPath: filepath.Join(dir, "seed.iso"), Done: []string{}}
	}
	j.SeedSHA256 = seedHash(req.Seed)
	if existing != nil {
		j.HVID = existing.HVID
	} else if j.HVID != "" {
		// The VM was removed by hand after a kept failure: build it again.
		j.HVID = ""
		j.Done = slices.DeleteFunc(j.Done, func(s string) bool {
			return s == protocol.StepNewVM || s == protocol.StepConfigure || s == protocol.StepStart
		})
	}
	keep := req.KeepOnFailure == nil || *req.KeepOnFailure

	steps := []struct {
		name string
		do   func() error
	}{
		{protocol.StepCloneImage, func() error {
			src, err := m.imagePath(req.Image)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(j.Dir, 0o750); err != nil {
				return err
			}
			tmp := j.VHDPath + ".partial"
			if err := m.CopyFile(src, tmp); err != nil {
				_ = os.Remove(tmp)
				return err
			}
			return os.Rename(tmp, j.VHDPath)
		}},
		{protocol.StepResizeDisk, func() error {
			return m.run(ctx, "vm_resize_vhd", scriptResizeVHD, map[string]any{"path": j.VHDPath, "size_bytes": req.DiskGB << 30}, nil)
		}},
		{protocol.StepSeedISO, func() error {
			var b bytes.Buffer
			if err := seed.WriteISO(&b, seed.Files{UserData: []byte(req.Seed.UserData), MetaData: []byte(req.Seed.MetaData),
				NetworkConfig: []byte(req.Seed.NetworkConfig)}, m.Now()); err != nil {
				return err
			}
			return os.WriteFile(j.ISOPath, b.Bytes(), 0o640)
		}},
		{protocol.StepNewVM, func() error {
			if j.HVID != "" {
				return nil
			}
			var out struct {
				HVID string `json:"hv_id"`
			}
			err := m.run(ctx, "vm_new", scriptNewVM, map[string]any{"name": req.Name, "ram_mb": req.RAMMB, "vhd_path": j.VHDPath,
				"dir": j.Dir, "vswitch": req.VSwitch, "notes": Marker(id)}, &out)
			if err != nil {
				return err
			}
			j.HVID = out.HVID
			return nil
		}},
		{protocol.StepConfigure, func() error {
			return m.run(ctx, "vm_configure", scriptConfigure, map[string]any{"hv_id": j.HVID, "vcpus": req.VCPUs, "ram_mb": req.RAMMB,
				"mac": req.MAC, "vlan_id": req.VLANID, "iso_path": j.ISOPath, "pipe": console.PipePath(id),
				"start_delay_s": req.StartDelayS, "notes": Marker(id)}, nil)
		}},
		{protocol.StepStart, func() error {
			if err := m.run(ctx, "vm_start", scriptStart, map[string]any{"hv_id": j.HVID}, nil); err != nil {
				return err
			}
			if m.Console != nil {
				m.Console.Watch(id)
			}
			return nil
		}},
	}
	// The seed is the one step whose input can change on a retry (a fresh
	// join token): rewrite it unless the VM has already booted from it.
	if !j.done(protocol.StepStart) {
		j.Done = slices.DeleteFunc(j.Done, func(s string) bool { return s == protocol.StepSeedISO })
	}
	for _, s := range steps {
		if j.done(s.name) {
			continue
		}
		progress(s.name, nil)
		if err := s.do(); err != nil {
			_ = m.saveJournal(j)
			detail := map[string]any{"vm_name": req.Name, "dir": j.Dir, "kept": keep}
			if !keep {
				progress(protocol.StepRollback, nil)
				if rbErr := m.rollback(ctx, id, j); rbErr != nil {
					detail["rollback_error"] = console.Redact(rbErr.Error())
				}
			}
			var je *jobError
			if errors.As(err, &je) {
				je.step = s.name
				return detail, je
			}
			return detail, &jobError{code: protocol.ErrStepFailed, step: s.name, err: err}
		}
		j.Done = append(j.Done, s.name)
		if err := m.saveJournal(j); err != nil {
			return nil, err
		}
	}
	return map[string]any{"hv_id": j.HVID, "vm_name": req.Name, "mac": req.MAC, "vhd_path": j.VHDPath, "dir": j.Dir}, nil
}

// rollback undoes a create in reverse: remove the VM (only if marked),
// then the files it made inside its own folder, then the journal.
func (m *Manager) rollback(ctx context.Context, id int64, j *journal) error {
	var errs []error
	if j.HVID != "" {
		if err := m.run(ctx, "vm_remove", scriptRemove, map[string]any{"hv_id": j.HVID, "id": id}, nil); err != nil {
			errs = append(errs, err)
		}
	}
	if m.Console != nil {
		m.Console.Unwatch(id)
	}
	if _, err := removeVMDir(j.Dir, id, []string{j.VHDPath, j.ISOPath, j.VHDPath + ".partial"}); err != nil {
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		_ = os.Remove(m.journalPath(id))
	}
	return errors.Join(errs...)
}

// removeVMDir deletes files only when they sit directly in this VM's own
// folder (named lattice-vm-<id>), then the folder if it is empty. Files
// elsewhere (an attached disk someone added by hand) are skipped.
func removeVMDir(dir string, id int64, files []string) (skipped []string, err error) {
	if filepath.Base(dir) != fmt.Sprintf("lattice-vm-%d", id) {
		return files, fmt.Errorf("refusing to delete from %q: not a lattice-vm-%d folder", dir, id)
	}
	var errs []error
	for _, f := range files {
		if f == "" {
			continue
		}
		if !strings.EqualFold(filepath.Clean(filepath.Dir(f)), filepath.Clean(dir)) {
			skipped = append(skipped, f)
			continue
		}
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	// Hyper-V leaves its own config folders under the VM path; remove the
	// folder only when nothing we didn't make is left.
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		entries, _ := os.ReadDir(dir)
		if len(entries) == 0 {
			errs = append(errs, err)
		}
	}
	return skipped, errors.Join(errs...)
}

// --- start / stop / resize / delete / console ---

func (m *Manager) start(ctx context.Context, id int64) (map[string]any, error) {
	vm, err := m.mustFind(ctx, id)
	if err != nil {
		return nil, err
	}
	var out struct {
		State string `json:"state"`
	}
	if err := m.run(ctx, "vm_start", scriptStart, map[string]any{"hv_id": vm.HVID}, &out); err != nil {
		return nil, err
	}
	if m.Console != nil {
		m.Console.Watch(id)
	}
	return map[string]any{"hv_id": vm.HVID, "state": out.State}, nil
}

func stopTimeout(s int) int {
	if s <= 0 {
		return 120
	}
	return min(s, 1800)
}

func (m *Manager) stopVM(ctx context.Context, vm *managedVM, timeout int, force bool) (string, error) {
	var out struct {
		State string `json:"state"`
	}
	err := m.run(ctx, "vm_stop", scriptStop, map[string]any{"hv_id": vm.HVID, "timeout_s": stopTimeout(timeout), "force": force}, &out)
	return out.State, err
}

func (m *Manager) stop(ctx context.Context, req protocol.VMStop) (map[string]any, error) {
	vm, err := m.mustFind(ctx, req.LatticeVMID)
	if err != nil {
		return nil, err
	}
	state, err := m.stopVM(ctx, vm, req.TimeoutS, req.Force)
	if err != nil {
		return nil, err
	}
	return map[string]any{"hv_id": vm.HVID, "state": state}, nil
}

func (m *Manager) resize(ctx context.Context, req protocol.VMResize, progress func(string, map[string]any)) (map[string]any, error) {
	if req.VCPUs == nil && req.RAMMB == nil && req.DiskGB == nil {
		return nil, fail(protocol.ErrBadRequest, "nothing to resize")
	}
	if req.VCPUs != nil && (*req.VCPUs < 1 || *req.VCPUs > 240) {
		return nil, fail(protocol.ErrBadRequest, "vcpus must be 1-240")
	}
	if req.RAMMB != nil && (*req.RAMMB < 512 || *req.RAMMB%2 != 0) {
		return nil, fail(protocol.ErrBadRequest, "ram_mb must be an even number of at least 512")
	}
	vm, err := m.mustFind(ctx, req.LatticeVMID)
	if err != nil {
		return nil, err
	}
	detail := map[string]any{"hv_id": vm.HVID}
	if req.DiskGB != nil {
		if len(vm.Disks) == 0 {
			return nil, fail(protocol.ErrBadRequest, "the VM has no disk")
		}
		progress("resize_disk", nil)
		var out struct {
			SizeBytes int64 `json:"size_bytes"`
		}
		if err := m.run(ctx, "vm_resize_vhd", scriptResizeVHD, map[string]any{"path": vm.Disks[0], "size_bytes": *req.DiskGB << 30}, &out); err != nil {
			return detail, err
		}
		if out.SizeBytes > 0 && out.SizeBytes > *req.DiskGB<<30 {
			detail["disk_note"] = "disks never shrink; kept the larger size"
		}
		detail["disk_bytes"] = out.SizeBytes
	}
	cpuChange := req.VCPUs != nil && *req.VCPUs != vm.VCPUs
	ramChange := req.RAMMB != nil && *req.RAMMB != vm.StartupMB
	if cpuChange || ramChange {
		wasRunning := vm.State != "Off"
		if wasRunning {
			progress("stop", nil)
			if _, err := m.stopVM(ctx, vm, req.TimeoutS, false); err != nil {
				return detail, err
			}
		}
		progress("set_size", nil)
		params := map[string]any{"hv_id": vm.HVID, "vcpus": nil, "ram_mb": nil}
		if cpuChange {
			params["vcpus"] = *req.VCPUs
		}
		if ramChange {
			params["ram_mb"] = *req.RAMMB
		}
		setErr := m.run(ctx, "vm_set_size", scriptSetSize, params, nil)
		// Bring it back even when the change failed: a stopped worker is
		// worse than an unresized one.
		if wasRunning {
			progress("start", nil)
			if err := m.run(ctx, "vm_start", scriptStart, map[string]any{"hv_id": vm.HVID}, nil); err != nil && setErr == nil {
				return detail, err
			}
		}
		if setErr != nil {
			return detail, setErr
		}
	}
	return detail, nil
}

func (m *Manager) delete(ctx context.Context, id int64, progress func(string, map[string]any)) (map[string]any, error) {
	vm, err := m.find(ctx, id)
	if err != nil {
		return nil, err
	}
	j, _ := m.loadJournal(id)
	detail := map[string]any{}
	dir := ""
	var files []string
	if vm != nil {
		detail["hv_id"] = vm.HVID
		progress("remove_vm", nil)
		if err := m.run(ctx, "vm_remove", scriptRemove, map[string]any{"hv_id": vm.HVID, "id": id}, nil); err != nil {
			return detail, err
		}
		files = append(files, vm.Disks...)
		files = append(files, vm.DVDs...)
		for _, f := range vm.Disks {
			if filepath.Base(filepath.Dir(f)) == fmt.Sprintf("lattice-vm-%d", id) {
				dir = filepath.Dir(f)
			}
		}
	}
	if j != nil {
		files = append(files, j.VHDPath, j.ISOPath, j.VHDPath+".partial")
		dir = j.Dir
	}
	if vm == nil && j == nil {
		// Already gone: deleting is idempotent.
		detail["already_gone"] = true
		return detail, nil
	}
	if m.Console != nil {
		m.Console.Unwatch(id)
	}
	if dir != "" {
		progress("remove_files", nil)
		skipped, err := removeVMDir(dir, id, files)
		if len(skipped) > 0 {
			detail["skipped_files"] = skipped
		}
		if err != nil {
			return detail, err
		}
	} else if len(files) > 0 {
		detail["skipped_files"] = files
	}
	_ = os.Remove(m.journalPath(id))
	return detail, nil
}

// seedDetach drops the seed ISO once the runner has joined: only ISOs named
// seed.iso inside this VM's own lattice-vm-<id> folder are detached and deleted.
func (m *Manager) seedDetach(ctx context.Context, id int64) (map[string]any, error) {
	vm, err := m.mustFind(ctx, id)
	if err != nil {
		return nil, err
	}
	own := fmt.Sprintf("lattice-vm-%d", id)
	var isos []string
	for _, p := range vm.DVDs {
		if strings.EqualFold(filepath.Base(p), "seed.iso") && filepath.Base(filepath.Dir(p)) == own {
			isos = append(isos, p)
		}
	}
	if j, _ := m.loadJournal(id); j != nil && j.ISOPath != "" && !slices.Contains(isos, j.ISOPath) {
		isos = append(isos, j.ISOPath)
	}
	detail := map[string]any{"hv_id": vm.HVID, "removed_drives": 0, "deleted_iso": false}
	if len(isos) == 0 {
		return detail, nil
	}
	var out struct {
		Removed int `json:"removed"`
	}
	if err := m.run(ctx, "vm_seed_detach", scriptSeedDetach, map[string]any{"hv_id": vm.HVID, "id": id, "isos": isos}, &out); err != nil {
		return detail, err
	}
	detail["removed_drives"] = out.Removed
	for _, p := range isos {
		if filepath.Base(filepath.Dir(p)) != own {
			continue
		}
		if err := os.Remove(p); err == nil {
			detail["deleted_iso"] = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return detail, err
		}
	}
	return detail, nil
}

func (m *Manager) consoleTail(ctx context.Context, req protocol.VMConsole) (map[string]any, error) {
	if _, err := m.mustFind(ctx, req.LatticeVMID); err != nil {
		return nil, err
	}
	if m.Console == nil {
		return nil, fail(protocol.ErrBadRequest, "console capture is not running")
	}
	n := req.Lines
	if n <= 0 {
		n = 200
	}
	n = min(n, 2000)
	m.Console.Watch(req.LatticeVMID)
	lines, truncated := m.Console.Tail(req.LatticeVMID, n)
	return map[string]any{"lines": lines, "truncated": truncated}, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	if _, err := io.CopyBuffer(out, in, make([]byte, 4<<20)); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
