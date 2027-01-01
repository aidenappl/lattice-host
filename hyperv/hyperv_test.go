package hyperv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aidenappl/lattice-host/console"
	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
)

// fakeHost is a tiny Hyper-V: VMs by id, answering the scripts by name.
type fakeHost struct {
	mu      sync.Mutex
	vms     map[string]*managedVM
	next    int
	failOn  map[string]error
	calls   []string
	params  map[string][]map[string]any
	storage string
}

func newFakeHost(storage string) *fakeHost {
	return &fakeHost{vms: map[string]*managedVM{}, failOn: map[string]error{}, params: map[string][]map[string]any{}, storage: storage}
}

func (h *fakeHost) handler(name, script string) (string, error, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var p map[string]any
	_ = ps.ParamsOf(script, &p)
	h.calls = append(h.calls, name)
	h.params[name] = append(h.params[name], p)
	if err := h.failOn[name]; err != nil {
		return "", err, true
	}
	str := func(k string) string { s, _ := p[k].(string); return s }
	switch name {
	case "vm_find":
		var out []managedVM
		for _, v := range h.vms {
			out = append(out, *v) // Go filters by marker, as the script does
		}
		b, _ := json.Marshal(out)
		return string(b), nil, true
	case "vm_host_paths":
		return fmt.Sprintf(`{"vhd_path":%q}`, h.storage), nil, true
	case "vm_resize_vhd":
		return `{"size_bytes":1}`, nil, true
	case "vm_new":
		h.next++
		id := fmt.Sprintf("hv-%d", h.next)
		h.vms[id] = &managedVM{HVID: id, Name: str("name"), State: "Off", Notes: str("notes"), VCPUs: 1, StartupMB: 1024,
			Disks: ps.List[string]{str("vhd_path")}, DVDs: ps.List[string]{filepath.Join(filepath.Dir(str("vhd_path")), "seed.iso")}}
		return fmt.Sprintf(`{"hv_id":%q}`, id), nil, true
	case "vm_seed_detach":
		v := h.vms[str("hv_id")]
		if v == nil || !IsManaged(v.Notes, int64(p["id"].(float64))) {
			return "", errors.New("refusing to change a VM Lattice does not manage"), true
		}
		isos, _ := p["isos"].([]any)
		n := 0
		v.DVDs = slices.DeleteFunc(v.DVDs, func(d string) bool {
			if slices.Contains(isos, any(d)) {
				n++
				return true
			}
			return false
		})
		return fmt.Sprintf(`{"removed":%d}`, n), nil, true
	case "vm_get":
		v := h.vms[str("hv_id")]
		if v == nil {
			return `{"found":false}`, nil, true
		}
		b, _ := json.Marshal(map[string]any{"found": true, "hv_id": v.HVID, "name": v.Name, "state": v.State, "notes": v.Notes})
		return string(b), nil, true
	case "vm_set_notes":
		// As the script: compare-and-set on the Notes, nothing else changes.
		v := h.vms[str("hv_id")]
		if v == nil || v.Notes != str("expect") {
			return "", errors.New("the VM Notes changed while Lattice was updating them; retry"), true
		}
		v.Notes = str("notes")
		b, _ := json.Marshal(map[string]any{"notes": v.Notes})
		return string(b), nil, true
	case "vm_configure", "vm_set_size":
		return `{"ok":true}`, nil, true
	case "vm_start":
		if v := h.vms[str("hv_id")]; v != nil {
			v.State = "Running"
		}
		return `{"state":"Running"}`, nil, true
	case "vm_stop":
		if v := h.vms[str("hv_id")]; v != nil {
			v.State = "Off"
		}
		return `{"state":"Off"}`, nil, true
	case "vm_remove":
		v := h.vms[str("hv_id")]
		if v != nil && !IsManaged(v.Notes, int64(p["id"].(float64))) {
			return "", errors.New("refusing to remove a VM Lattice does not manage"), true
		}
		delete(h.vms, str("hv_id"))
		return `{"ok":true}`, nil, true
	}
	return "", fmt.Errorf("unexpected script %s", name), true
}

func (h *fakeHost) count(name string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, c := range h.calls {
		if c == name {
			n++
		}
	}
	return n
}

type rig struct {
	m       *Manager
	host    *fakeHost
	dir     string
	storage string
}

func newRig(t *testing.T) *rig {
	dir, storage := t.TempDir(), t.TempDir()
	img := filepath.Join(dir, "images", "ubuntu-2404")
	_ = os.MkdirAll(img, 0o755)
	_ = os.WriteFile(filepath.Join(img, "golden.vhdx"), []byte("golden"), 0o644)
	h := newFakeHost(storage)
	m := New(&ps.Fake{Handler: h.handler}, dir, nil)
	m.Now = func() time.Time { return time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC) }
	return &rig{m: m, host: h, dir: dir, storage: storage}
}

func createReq(keep *bool) protocol.VMCreate {
	return protocol.VMCreate{JobID: "job-1", LatticeVMID: 12, VCPUs: 4, RAMMB: 8192, DiskGB: 100, Image: "ubuntu-2404",
		VSwitch: "External", MAC: "00-15-5d-0a-0b-0c",
		Seed:          protocol.VMSeed{UserData: "#cloud-config\nruncmd: [lattice-runner join --token " + fakeKey("ljt") + "]\n", MetaData: "instance-id: lattice-vm-12\n"},
		KeepOnFailure: keep}
}

func (r *rig) run(t *testing.T, kind string, payload any) []protocol.JobStatus {
	t.Helper()
	b, _ := json.Marshal(payload)
	var out []protocol.JobStatus
	r.m.Handle(context.Background(), kind, b, func(s protocol.JobStatus) { out = append(out, s) })
	return out
}

func last(s []protocol.JobStatus) protocol.JobStatus { return s[len(s)-1] }

func TestCreateRunsEveryStepAndBuildsTheVM(t *testing.T) {
	r := newRig(t)
	st := r.run(t, protocol.MsgVMCreate, createReq(nil))
	var steps []string
	for _, s := range st[:len(st)-1] {
		if s.Status != protocol.JobRunning || s.JobID != "job-1" || s.Kind != protocol.MsgVMCreate {
			t.Errorf("progress %+v", s)
		}
		steps = append(steps, s.Step)
	}
	want := []string{protocol.StepCloneImage, protocol.StepResizeDisk, protocol.StepSeedISO, protocol.StepNewVM, protocol.StepConfigure, protocol.StepStart}
	if !slices.Equal(steps, want) {
		t.Fatalf("steps = %v", steps)
	}
	done := last(st)
	if done.Status != protocol.JobSucceeded || done.Detail["mac"] != "00155D0A0B0C" || done.Detail["hv_id"] != "hv-1" {
		t.Fatalf("result = %+v", done)
	}
	vmDir := filepath.Join(r.storage, "lattice-vm-12")
	if b, _ := os.ReadFile(filepath.Join(vmDir, "disk0.vhdx")); string(b) != "golden" {
		t.Error("golden image not copied (full copy, no differencing disk)")
	}
	iso, err := os.ReadFile(filepath.Join(vmDir, "seed.iso"))
	if err != nil || !strings.Contains(string(iso), "lattice-runner join") {
		t.Error("seed ISO missing or without user-data")
	}
	newVM := r.host.params["vm_new"][0]
	if newVM["notes"] != "lattice-vm:12" || newVM["name"] != "lattice-vm-12" || newVM["ram_mb"] != 8192.0 {
		t.Errorf("vm_new params = %v", newVM)
	}
	conf := r.host.params["vm_configure"][0]
	if conf["pipe"] != `\\.\pipe\lattice-vm-12` || conf["mac"] != "00155D0A0B0C" || conf["vcpus"] != 4.0 {
		t.Errorf("configure params = %v", conf)
	}
	if r.host.params["vm_resize_vhd"][0]["size_bytes"] != float64(int64(100)<<30) {
		t.Errorf("resize = %v", r.host.params["vm_resize_vhd"][0])
	}
	// The journal never holds the seed (it carries a join token).
	jb, _ := os.ReadFile(r.m.journalPath(12))
	if strings.Contains(string(jb), "ljt_") || !strings.Contains(string(jb), "seed_sha256") {
		t.Errorf("journal = %s", jb)
	}
	if !strings.Contains(scriptConfigure, "MicrosoftUEFICertificateAuthority") || !strings.Contains(scriptConfigure, "-DynamicMemoryEnabled $false") ||
		!strings.Contains(scriptNewVM, "-Generation 2") || !strings.Contains(scriptConfigure, "-AutomaticStartAction Start") {
		t.Error("create scripts lost Gen 2, static memory, the Secure Boot template or automatic start")
	}

	// A repeat is idempotent: nothing is rebuilt.
	again := r.run(t, protocol.MsgVMCreate, createReq(nil))
	if last(again).Status != protocol.JobSucceeded || r.host.count("vm_new") != 1 || len(again) != 1 {
		t.Errorf("repeat create = %+v, vm_new ran %d times", again, r.host.count("vm_new"))
	}
}

func TestCreateKeepsAFailedVMAndResumes(t *testing.T) {
	r := newRig(t)
	r.host.failOn["vm_configure"] = errors.New("Set-VMFirmware: the template is unknown")
	st := r.run(t, protocol.MsgVMCreate, createReq(nil))
	f := last(st)
	if f.Status != protocol.JobFailed || f.Error != protocol.ErrStepFailed || f.Step != protocol.StepConfigure || f.Detail["kept"] != true {
		t.Fatalf("failure = %+v", f)
	}
	if r.host.count("vm_remove") != 0 || len(r.host.vms) != 1 {
		t.Fatal("keep_on_failure (the default) removed the VM")
	}
	// Retry with a fresh join token: resumes at configure, rewrites the seed.
	delete(r.host.failOn, "vm_configure")
	req := createReq(nil)
	req.Seed.UserData = "#cloud-config\n# new token\n"
	st = r.run(t, protocol.MsgVMCreate, req)
	var steps []string
	for _, s := range st[:len(st)-1] {
		steps = append(steps, s.Step)
	}
	if last(st).Status != protocol.JobSucceeded || !slices.Equal(steps, []string{protocol.StepSeedISO, protocol.StepConfigure, protocol.StepStart}) {
		t.Fatalf("resume steps = %v, result %+v", steps, last(st))
	}
	if r.host.count("vm_new") != 1 || r.host.count("vm_clone") != 0 {
		t.Error("resume rebuilt finished steps")
	}
	iso, _ := os.ReadFile(filepath.Join(r.storage, "lattice-vm-12", "seed.iso"))
	if !strings.Contains(string(iso), "new token") {
		t.Error("retry did not rewrite the seed")
	}
}

func TestCreateRollsBackWhenAsked(t *testing.T) {
	r := newRig(t)
	keep := false
	r.host.failOn["vm_start"] = errors.New("not enough memory")
	st := r.run(t, protocol.MsgVMCreate, createReq(&keep))
	f := last(st)
	if f.Status != protocol.JobFailed || f.Step != protocol.StepStart || f.Detail["kept"] != false {
		t.Fatalf("failure = %+v", f)
	}
	if st[len(st)-2].Step != protocol.StepRollback {
		t.Error("no rollback step reported")
	}
	if len(r.host.vms) != 0 || r.host.count("vm_remove") != 1 {
		t.Error("rollback left the VM")
	}
	if _, err := os.Stat(filepath.Join(r.storage, "lattice-vm-12")); !errors.Is(err, os.ErrNotExist) {
		t.Error("rollback left the VM folder")
	}
	if _, err := os.Stat(r.m.journalPath(12)); !errors.Is(err, os.ErrNotExist) {
		t.Error("rollback left the journal")
	}
}

func TestNeverTouchesUnmanagedVMs(t *testing.T) {
	r := newRig(t)
	// Another VM's marker shares a prefix; a hand-made VM has none.
	r.host.vms["x"] = &managedVM{HVID: "x", Name: "lattice-vm-120", Notes: "lattice-vm:120", State: "Running"}
	r.host.vms["y"] = &managedVM{HVID: "y", Name: "APLB Authority", Notes: "", State: "Running"}
	for _, kind := range []string{protocol.MsgVMStart, protocol.MsgVMStop, protocol.MsgVMResize} {
		st := r.run(t, kind, map[string]any{"job_id": "j", "lattice_vm_id": 12, "vcpus": 2})
		if last(st).Error != protocol.ErrNotFound {
			t.Errorf("%s on an unmanaged VM = %+v", kind, last(st))
		}
	}
	st := r.run(t, protocol.MsgVMDelete, map[string]any{"job_id": "j", "lattice_vm_id": 12})
	if last(st).Status != protocol.JobSucceeded || last(st).Detail["already_gone"] != true {
		t.Errorf("delete = %+v", last(st))
	}
	if r.host.count("vm_stop")+r.host.count("vm_remove")+r.host.count("vm_start") != 0 || len(r.host.vms) != 2 {
		t.Fatal("an unmanaged VM was touched")
	}
	// Even if Go were fooled, the remove script re-checks the Notes.
	if !strings.Contains(scriptRemove, "refusing to remove a VM Lattice does not manage") {
		t.Error("remove script lost its Notes check")
	}
}

func TestDeleteRemovesOnlyItsOwnFiles(t *testing.T) {
	r := newRig(t)
	if last(r.run(t, protocol.MsgVMCreate, createReq(nil))).Status != protocol.JobSucceeded {
		t.Fatal("create failed")
	}
	outside := filepath.Join(r.storage, "data.vhdx")
	_ = os.WriteFile(outside, []byte("keep me"), 0o644)
	for _, v := range r.host.vms {
		v.Disks = append(v.Disks, outside)
	}
	st := r.run(t, protocol.MsgVMDelete, protocol.VMRef{JobID: "d", LatticeVMID: 12})
	d := last(st)
	if d.Status != protocol.JobSucceeded || len(r.host.vms) != 0 {
		t.Fatalf("delete = %+v", d)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Error("deleted a disk outside the VM's folder")
	}
	if sk, _ := d.Detail["skipped_files"].([]string); len(sk) != 1 || sk[0] != outside {
		t.Errorf("skipped = %v", d.Detail["skipped_files"])
	}
	if _, err := os.Stat(filepath.Join(r.storage, "lattice-vm-12")); !errors.Is(err, os.ErrNotExist) {
		t.Error("VM folder left behind")
	}
	if _, err := removeVMDir(r.storage, 12, nil); err == nil {
		t.Error("removeVMDir accepted a folder that isn't lattice-vm-12")
	}
}

func TestResizeStopsAppliesAndRestarts(t *testing.T) {
	r := newRig(t)
	r.host.vms["a"] = &managedVM{HVID: "a", Name: "w", Notes: "lattice-vm:12", State: "Running", VCPUs: 2, StartupMB: 4096, Disks: ps.List[string]{`D:\x\disk0.vhdx`}}
	cpus, disk := 4, int64(200)
	st := r.run(t, protocol.MsgVMResize, protocol.VMResize{JobID: "r", LatticeVMID: 12, VCPUs: &cpus, DiskGB: &disk})
	if last(st).Status != protocol.JobSucceeded {
		t.Fatalf("resize = %+v", last(st))
	}
	order := slices.DeleteFunc(slices.Clone(r.host.calls), func(c string) bool { return c == "vm_find" })
	if !slices.Equal(order, []string{"vm_resize_vhd", "vm_stop", "vm_set_size", "vm_start"}) {
		t.Errorf("calls = %v", order)
	}
	if p := r.host.params["vm_set_size"][0]; p["vcpus"] != 4.0 || p["ram_mb"] != nil {
		t.Errorf("set_size = %v", p)
	}
	if r.host.params["vm_stop"][0]["force"] != false || r.host.params["vm_stop"][0]["timeout_s"] != 120.0 {
		t.Errorf("stop = %v", r.host.params["vm_stop"][0])
	}

	// A failed change still brings the worker back up.
	r.host.failOn["vm_set_size"] = errors.New("boom")
	ram := int64(16384)
	st = r.run(t, protocol.MsgVMResize, protocol.VMResize{JobID: "r2", LatticeVMID: 12, RAMMB: &ram})
	if last(st).Status != protocol.JobFailed || r.host.vms["a"].State != "Running" {
		t.Errorf("failed resize = %+v, state %s", last(st), r.host.vms["a"].State)
	}
}

func TestValidationAndBusy(t *testing.T) {
	r := newRig(t)
	bad := createReq(nil)
	bad.MAC = "nope"
	if f := last(r.run(t, protocol.MsgVMCreate, bad)); f.Error != protocol.ErrBadRequest {
		t.Errorf("bad mac = %+v", f)
	}
	img := createReq(nil)
	img.Image = `..\..\Windows`
	if f := last(r.run(t, protocol.MsgVMCreate, img)); f.Error != protocol.ErrBadRequest {
		t.Errorf("path in image = %+v", f)
	}
	missing := createReq(nil)
	missing.Image = "debian-12"
	if f := last(r.run(t, protocol.MsgVMCreate, missing)); f.Error != protocol.ErrNoImage || f.Step != protocol.StepCloneImage {
		t.Errorf("missing image = %+v", f)
	}
	if f := last(r.run(t, protocol.MsgVMStart, map[string]any{"job_id": "x"})); f.Error != protocol.ErrBadRequest {
		t.Errorf("no id = %+v", f)
	}
	mu := r.m.lock(12)
	mu.Lock()
	if f := last(r.run(t, protocol.MsgVMStart, protocol.VMRef{LatticeVMID: 12})); f.Error != protocol.ErrBusy {
		t.Errorf("busy = %+v", f)
	}
	mu.Unlock()
}

type rc struct{ io.Reader }

func (rc) Close() error { return nil }

func TestConsoleTail(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.m.Console = console.New(ctx, func(int64) (io.ReadCloser, error) {
		return rc{strings.NewReader("cloud-init: join --token " + fakeKey("ljt") + "\nlogin:\n")}, nil
	})
	r.host.vms["a"] = &managedVM{HVID: "a", Notes: "lattice-vm:12", State: "Running"}
	r.m.Console.Watch(12)
	time.Sleep(50 * time.Millisecond)
	d := last(r.run(t, protocol.MsgVMConsole, protocol.VMConsole{JobID: "c", LatticeVMID: 12, Lines: 10}))
	lines, _ := d.Detail["lines"].([]string)
	if d.Status != protocol.JobSucceeded || len(lines) != 2 || strings.Contains(lines[0], "ljt_") || lines[1] != "login:" {
		t.Fatalf("console = %+v", d)
	}
}

// fakeKey builds a token-shaped string at runtime (no credential-like literals).
func fakeKey(prefix string) string { return prefix + "_" + strings.Repeat("Ab3", 7) }

func TestNormalizeMAC(t *testing.T) {
	for in, want := range map[string]string{"00:15:5d:0a:0b:0c": "00155D0A0B0C", "00155D0A0B0C": "00155D0A0B0C"} {
		if got, err := NormalizeMAC(in); err != nil || got != want {
			t.Errorf("%s = %s %v", in, got, err)
		}
	}
	if _, err := NormalizeMAC("00155D0A0B"); err == nil {
		t.Error("short MAC accepted")
	}
}

func TestSeedDetach(t *testing.T) {
	r := newRig(t)
	if last(r.run(t, protocol.MsgVMCreate, createReq(nil))).Status != protocol.JobSucceeded {
		t.Fatal("create failed")
	}
	iso := filepath.Join(r.storage, "lattice-vm-12", "seed.iso")
	other := filepath.Join(r.storage, "tools.iso")
	_ = os.WriteFile(other, []byte("x"), 0o644)
	for _, v := range r.host.vms {
		v.DVDs = append(v.DVDs, other)
	}
	d := last(r.run(t, protocol.MsgVMSeedDetach, protocol.VMRef{JobID: "s", LatticeVMID: 12}))
	if d.Status != protocol.JobSucceeded || d.Detail["removed_drives"] != 1 || d.Detail["deleted_iso"] != true {
		t.Fatalf("detach = %+v", d)
	}
	if _, err := os.Stat(iso); !errors.Is(err, os.ErrNotExist) {
		t.Error("seed.iso still on disk")
	}
	if _, err := os.Stat(other); err != nil {
		t.Error("deleted an ISO that isn't the seed")
	}
	for _, v := range r.host.vms {
		if !slices.Equal([]string(v.DVDs), []string{other}) {
			t.Errorf("DVDs left = %v", v.DVDs)
		}
	}
	// Idempotent.
	if d := last(r.run(t, protocol.MsgVMSeedDetach, protocol.VMRef{LatticeVMID: 12})); d.Status != protocol.JobSucceeded || d.Detail["deleted_iso"] != false {
		t.Errorf("repeat = %+v", d)
	}
	// Unmanaged VMs are never touched.
	r.host.vms["y"] = &managedVM{HVID: "y", Notes: "", DVDs: ps.List[string]{iso}}
	if d := last(r.run(t, protocol.MsgVMSeedDetach, protocol.VMRef{LatticeVMID: 99})); d.Error != protocol.ErrNotFound {
		t.Errorf("unmanaged = %+v", d)
	}
	if !strings.Contains(scriptSeedDetach, "refusing to change a VM Lattice does not manage") {
		t.Error("detach script lost its Notes check")
	}
}
