package hyperv

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aidenappl/lattice-host/collectors"
	"github.com/aidenappl/lattice-host/protocol"
)

const (
	guidA = "6f1c2b3a-9d4e-4f7a-8b2c-1d0e5f6a7b8c"
	guidB = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
)

// notesOnly is the whole set of scripts adopt and release may run: nothing
// that starts, stops, resizes or removes a VM.
var notesOnly = []string{"vm_get", "vm_find", "vm_set_notes"}

func onlyNotes(t *testing.T, h *fakeHost) {
	t.Helper()
	for _, c := range h.calls {
		if !slices.Contains(notesOnly, c) {
			t.Fatalf("adopt/release ran %s (calls %v)", c, h.calls)
		}
	}
}

func adoptReq(hv string, id int64) protocol.VMAdopt {
	return protocol.VMAdopt{JobID: "job-a", HVID: hv, LatticeVMID: id}
}

func TestAdoptAddsTheMarkerAndKeepsTheNotes(t *testing.T) {
	r := newRig(t)
	refreshed := 0
	r.m.Refresh = func() { refreshed++ }
	r.host.vms[guidA] = &managedVM{HVID: guidA, Name: "worker-1", State: "Running", Notes: "Ubuntu worker\r\nowner: aiden"}

	st := r.run(t, protocol.MsgVMAdopt, adoptReq(guidA, 42))
	d := last(st)
	if d.Status != protocol.JobSucceeded || d.JobID != "job-a" || d.Kind != protocol.MsgVMAdopt || d.Detail["hv_id"] != guidA ||
		d.Detail["vm_name"] != "worker-1" || d.Detail["state"] != "Running" || d.Detail["already_adopted"] != false || d.Detail["lattice_vm_id"] != int64(42) {
		t.Fatalf("adopt = %+v", d)
	}
	notes := r.host.vms[guidA].Notes
	if notes != "Ubuntu worker\r\nowner: aiden lattice-vm:42" {
		t.Errorf("notes = %q", notes)
	}
	// What host_capacity reports for it, and every vm_* command now finds it.
	if id := collectors.LatticeVMID(notes); id == nil || *id != 42 {
		t.Errorf("capacity would report lattice_vm_id %v", id)
	}
	if refreshed != 1 {
		t.Errorf("capacity refreshes = %d, want 1", refreshed)
	}
	if r.host.vms[guidA].State != "Running" {
		t.Error("adopt changed the VM's state")
	}
	onlyNotes(t, r.host)
	if vm, err := r.m.find(t.Context(), 42); err != nil || vm == nil || vm.HVID != guidA {
		t.Errorf("find after adopt = %+v %v", vm, err)
	}

	// The same id again is idempotent: no write, no refresh.
	writes := r.host.count("vm_set_notes")
	d = last(r.run(t, protocol.MsgVMAdopt, adoptReq(guidA, 42)))
	if d.Status != protocol.JobSucceeded || d.Detail["already_adopted"] != true || r.host.count("vm_set_notes") != writes || refreshed != 1 {
		t.Errorf("repeat adopt = %+v", d)
	}
	if r.host.vms[guidA].Notes != notes {
		t.Error("repeat adopt changed the notes")
	}
}

func TestAdoptEmptyNotes(t *testing.T) {
	r := newRig(t)
	r.host.vms[guidA] = &managedVM{HVID: guidA, Name: "geo", State: "Off", Notes: ""}
	if d := last(r.run(t, protocol.MsgVMAdopt, adoptReq(guidA, 7))); d.Status != protocol.JobSucceeded || d.Detail["state"] != "Off" {
		t.Fatalf("adopt = %+v", d)
	}
	if r.host.vms[guidA].Notes != "lattice-vm:7" || r.host.vms[guidA].State != "Off" {
		t.Errorf("vm = %+v", r.host.vms[guidA])
	}
}

func TestAdoptRefusesAnotherLatticeID(t *testing.T) {
	for _, notes := range []string{"lattice-vm:41", "worker lattice-vm:41", "xlattice-vm:41", "lattice-vm:42 lattice-vm:41", "lattice-vm:99999999999999999999"} {
		r := newRig(t)
		r.host.vms[guidA] = &managedVM{HVID: guidA, Name: "worker-1", State: "Running", Notes: notes}
		d := last(r.run(t, protocol.MsgVMAdopt, adoptReq(guidA, 42)))
		if d.Status != protocol.JobFailed || d.Error != protocol.ErrAlreadyAdopted || d.Detail["other_lattice_vm_id"] == nil {
			t.Errorf("notes %q: adopt = %+v", notes, d)
		}
		if r.host.count("vm_set_notes") != 0 || r.host.vms[guidA].Notes != notes {
			t.Errorf("notes %q: changed to %q", notes, r.host.vms[guidA].Notes)
		}
	}
}

func TestAdoptRefusesAnIDThatMarksAnotherVM(t *testing.T) {
	r := newRig(t)
	r.host.vms[guidA] = &managedVM{HVID: guidA, Name: "worker-1", Notes: "", State: "Running"}
	r.host.vms[guidB] = &managedVM{HVID: guidB, Name: "lattice-vm-42", Notes: "lattice-vm:42", State: "Running"}
	d := last(r.run(t, protocol.MsgVMAdopt, adoptReq(guidA, 42)))
	if d.Status != protocol.JobFailed || d.Error != protocol.ErrBadRequest || !strings.Contains(d.Detail["message"].(string), guidB) {
		t.Fatalf("adopt = %+v", d)
	}
	if r.host.vms[guidA].Notes != "" {
		t.Error("the marker was copied to a second VM")
	}
}

func TestAdoptAndReleaseMissingVM(t *testing.T) {
	r := newRig(t)
	for _, kind := range []string{protocol.MsgVMAdopt, protocol.MsgVMRelease} {
		if d := last(r.run(t, kind, adoptReq(guidA, 42))); d.Status != protocol.JobFailed || d.Error != protocol.ErrNotFound {
			t.Errorf("%s of a missing VM = %+v", kind, d)
		}
	}
	onlyNotes(t, r.host)
}

func TestAdoptAndReleaseValidate(t *testing.T) {
	r := newRig(t)
	r.host.vms[guidA] = &managedVM{HVID: guidA, Name: "w", Notes: ""}
	bad := []map[string]any{
		{"job_id": "j", "hv_id": "worker-1", "lattice_vm_id": 42},
		{"job_id": "j", "hv_id": "", "lattice_vm_id": 42},
		{"job_id": "j", "hv_id": "'; Remove-VM -Name *; '", "lattice_vm_id": 42},
		{"job_id": "j", "hv_id": "{" + guidA + "}", "lattice_vm_id": 42},
		{"job_id": "j", "hv_id": guidA + "\n", "lattice_vm_id": 42},
		{"job_id": "j", "hv_id": guidA, "lattice_vm_id": 0},
		{"job_id": "j", "hv_id": guidA, "lattice_vm_id": -3},
		{"job_id": "j", "hv_id": guidA},
	}
	for _, kind := range []string{protocol.MsgVMAdopt, protocol.MsgVMRelease} {
		for _, p := range bad {
			if d := last(r.run(t, kind, p)); d.Status != protocol.JobFailed || d.Error != protocol.ErrBadRequest {
				t.Errorf("%s %v = %+v", kind, p, d)
			}
		}
	}
	if len(r.host.calls) != 0 {
		t.Errorf("validation failures still ran %v", r.host.calls)
	}
	// Upper-case GUIDs are GUIDs too.
	if d := last(r.run(t, protocol.MsgVMRelease, adoptReq(strings.ToUpper(guidB), 1))); d.Error != protocol.ErrNotFound {
		t.Errorf("upper-case GUID = %+v", d)
	}
}

func TestReleaseRemovesOnlyThatMarker(t *testing.T) {
	r := newRig(t)
	refreshed := 0
	r.m.Refresh = func() { refreshed++ }
	orig := "Ubuntu worker\r\nowner: aiden"
	r.host.vms[guidA] = &managedVM{HVID: guidA, Name: "worker-1", State: "Running", Notes: orig}
	if d := last(r.run(t, protocol.MsgVMAdopt, adoptReq(guidA, 42))); d.Status != protocol.JobSucceeded {
		t.Fatalf("adopt = %+v", d)
	}
	d := last(r.run(t, protocol.MsgVMRelease, adoptReq(guidA, 42)))
	if d.Status != protocol.JobSucceeded || d.Detail["released"] != true || d.Detail["hv_id"] != guidA {
		t.Fatalf("release = %+v", d)
	}
	if r.host.vms[guidA].Notes != orig {
		t.Errorf("notes after release = %q, want the original %q", r.host.vms[guidA].Notes, orig)
	}
	if collectors.LatticeVMID(r.host.vms[guidA].Notes) != nil || refreshed != 2 || r.host.vms[guidA].State != "Running" {
		t.Errorf("after release: capacity id %v, refreshes %d, state %s", collectors.LatticeVMID(r.host.vms[guidA].Notes), refreshed, r.host.vms[guidA].State)
	}
	onlyNotes(t, r.host)

	// Absent marker: a no-op success, even when another id's marker is there.
	for _, notes := range []string{"", "hand-made", "lattice-vm:420", "lattice-vm:41"} {
		r.host.vms[guidA].Notes = notes
		writes := r.host.count("vm_set_notes")
		d := last(r.run(t, protocol.MsgVMRelease, adoptReq(guidA, 42)))
		if d.Status != protocol.JobSucceeded || d.Detail["released"] != false || r.host.count("vm_set_notes") != writes || r.host.vms[guidA].Notes != notes {
			t.Errorf("release with notes %q = %+v", notes, d)
		}
	}
}

func TestNotesChangedMeanwhile(t *testing.T) {
	r := newRig(t)
	r.host.vms[guidA] = &managedVM{HVID: guidA, Name: "w", Notes: "a"}
	r.host.failOn["vm_set_notes"] = errors.New("the VM Notes changed while Lattice was updating them; retry")
	d := last(r.run(t, protocol.MsgVMAdopt, adoptReq(guidA, 42)))
	if d.Status != protocol.JobFailed || d.Error != protocol.ErrStepFailed || !strings.Contains(d.Detail["message"].(string), "retry") {
		t.Errorf("adopt = %+v", d)
	}
	if !strings.Contains(scriptSetNotes, "-cne [string]$p.expect") || !strings.Contains(scriptSetNotes, "Set-VM -VM $vm -Notes") {
		t.Error("scriptSetNotes lost its compare-and-set")
	}
	// The scripts only read the VM and write its Notes.
	for name, s := range map[string]string{"scriptGet": scriptGet, "scriptSetNotes": scriptSetNotes} {
		for _, verb := range []string{"Start-VM", "Stop-VM", "Remove-VM", "Set-VMProcessor", "Set-VMMemory", "Resize-VHD", "-State"} {
			if strings.Contains(s, verb) {
				t.Errorf("%s contains %s", name, verb)
			}
		}
	}
}

func TestMarkerText(t *testing.T) {
	for _, c := range []struct {
		in   string
		want string
	}{
		{"lattice-vm:42", ""},
		{"notes lattice-vm:42", "notes"},
		{"lattice-vm:42 notes", "notes"},
		{"a lattice-vm:42 b", "a b"},
		{"a\r\nlattice-vm:42\r\nb", "a\r\nb"},
		{"lattice-vm:42 lattice-vm:42", ""},
		{"a lattice-vm:420 lattice-vm:42", "a lattice-vm:420"},
		{"lattice-vm:420", "lattice-vm:420"},
		{"xlattice-vm:42", "xlattice-vm:42"},
	} {
		if got := removeMarker(c.in, 42); got != c.want {
			t.Errorf("removeMarker(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	for _, notes := range []string{"", "a", "a\r\nb", "two words"} {
		if got := removeMarker(addMarker(notes, 9), 9); got != notes {
			t.Errorf("round trip %q = %q", notes, got)
		}
		if !IsManaged(addMarker(notes, 9), 9) {
			t.Errorf("addMarker(%q) is not managed", notes)
		}
	}
	if addMarker("   ", 3) != "lattice-vm:3" {
		t.Error("blank notes kept")
	}
}

func TestCommandsIncludeAdoptAndRelease(t *testing.T) {
	for _, c := range []string{protocol.MsgVMAdopt, protocol.MsgVMRelease} {
		if !slices.Contains(Commands, c) || protocol.CommandModule[c] != protocol.ModuleHyperV {
			t.Errorf("%s is not a hyperv command", c)
		}
	}
}
