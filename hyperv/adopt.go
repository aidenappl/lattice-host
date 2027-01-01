package hyperv

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/aidenappl/lattice-host/protocol"
)

// vm_adopt / vm_release (APL-1369): bring a VM Lattice did not create under
// its management, or let go of it, by adding or removing the
// "lattice-vm:<id>" marker in its Notes. They address the VM by Hyper-V id
// (the API takes it from host_capacity) and change nothing but the Notes:
// the VM is never started, stopped or reconfigured.

var reGUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// anyMarker matches any Lattice marker the way collectors.LatticeVMID does
// (no word boundary), so adopt refuses whatever capacity would report as
// another id.
var anyMarker = regexp.MustCompile(`lattice-vm:(\d+)`)

// hostVM is one VM as scriptGet reads it.
type hostVM struct {
	Found bool   `json:"found"`
	HVID  string `json:"hv_id"`
	Name  string `json:"name"`
	State string `json:"state"`
	Notes string `json:"notes"`
}

func validateMark(r protocol.VMAdopt) error {
	if !reGUID.MatchString(r.HVID) {
		return fail(protocol.ErrBadRequest, "hv_id must be a Hyper-V VM id (a GUID)")
	}
	if r.LatticeVMID <= 0 {
		return fail(protocol.ErrBadRequest, "lattice_vm_id must be greater than 0")
	}
	return nil
}

// otherMarkers returns the Lattice ids other than id found in notes; a
// marker whose number does not fit an int64 counts as another id (-1).
func otherMarkers(notes string, id int64) []int64 {
	var out []int64
	for _, m := range anyMarker.FindAllStringSubmatch(notes, -1) {
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			n = -1
		}
		if n != id {
			out = append(out, n)
		}
	}
	return out
}

// addMarker appends the marker to notes, after a space when there is text.
func addMarker(notes string, id int64) string {
	if strings.TrimSpace(notes) == "" {
		return Marker(id)
	}
	return notes + " " + Marker(id)
}

// removeMarker deletes every whole-word occurrence of the marker along with
// the whitespace that separated it from the text before it (or after it, at
// the start), so addMarker then removeMarker gives the notes back.
func removeMarker(notes string, id int64) string {
	re := regexp.MustCompile(`(^|\s)(` + regexp.QuoteMeta(Marker(id)) + `)(\s|$)`)
	for {
		loc := re.FindStringSubmatchIndex(notes)
		if loc == nil {
			return notes
		}
		start, end := loc[4], loc[5]
		l := start
		for l > 0 && isSpace(notes[l-1]) {
			l--
		}
		if l > 0 {
			notes = notes[:l] + notes[end:]
			continue
		}
		r := end
		for r < len(notes) && isSpace(notes[r]) {
			r++
		}
		notes = notes[r:]
	}
}

// isSpace is RE2's \s, the class IsManaged's boundaries use.
func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}

func (m *Manager) getVM(ctx context.Context, hvID string) (*hostVM, error) {
	var vm hostVM
	if err := m.run(ctx, "vm_get", scriptGet, map[string]any{"hv_id": hvID}, &vm); err != nil {
		return nil, err
	}
	if !vm.Found {
		return nil, fail(protocol.ErrNotFound, "no VM has Hyper-V id %s", hvID)
	}
	return &vm, nil
}

// setNotes writes notes if the VM's Notes still equal expect, and returns
// what Hyper-V then reports.
func (m *Manager) setNotes(ctx context.Context, hvID, expect, notes string) (string, error) {
	var out struct {
		Notes string `json:"notes"`
	}
	err := m.run(ctx, "vm_set_notes", scriptSetNotes, map[string]any{"hv_id": hvID, "expect": expect, "notes": notes}, &out)
	return out.Notes, err
}

func (m *Manager) refreshCapacity() {
	if m.Refresh != nil {
		m.Refresh()
	}
}

func (m *Manager) adopt(ctx context.Context, req protocol.VMAdopt) (map[string]any, error) {
	if err := validateMark(req); err != nil {
		return nil, err
	}
	m.notesMu.Lock()
	defer m.notesMu.Unlock()
	id := req.LatticeVMID
	vm, err := m.getVM(ctx, req.HVID)
	if err != nil {
		return nil, err
	}
	detail := map[string]any{"hv_id": vm.HVID, "vm_name": vm.Name, "state": vm.State}
	if other := otherMarkers(vm.Notes, id); len(other) > 0 {
		detail["other_lattice_vm_id"] = other[0]
		return detail, fail(protocol.ErrAlreadyAdopted, "VM %s already carries another Lattice marker (lattice-vm:%d)", vm.Name, other[0])
	}
	if IsManaged(vm.Notes, id) {
		detail["already_adopted"] = true
		return detail, nil
	}
	// One marker, one VM: refuse to hand an id that already marks another
	// VM to a second one (find would then refuse every command on it).
	owner, err := m.find(ctx, id)
	if err != nil {
		return detail, err
	}
	if owner != nil && !strings.EqualFold(owner.HVID, vm.HVID) {
		return detail, fail(protocol.ErrBadRequest, "%s already marks VM %s (%s)", Marker(id), owner.Name, owner.HVID)
	}
	got, err := m.setNotes(ctx, vm.HVID, vm.Notes, addMarker(vm.Notes, id))
	if err != nil {
		return detail, err
	}
	if !IsManaged(got, id) {
		return detail, fail(protocol.ErrStepFailed, "Hyper-V did not keep %s in the Notes", Marker(id))
	}
	detail["already_adopted"] = false
	m.refreshCapacity()
	return detail, nil
}

func (m *Manager) release(ctx context.Context, req protocol.VMAdopt) (map[string]any, error) {
	if err := validateMark(req); err != nil {
		return nil, err
	}
	m.notesMu.Lock()
	defer m.notesMu.Unlock()
	id := req.LatticeVMID
	vm, err := m.getVM(ctx, req.HVID)
	if err != nil {
		return nil, err
	}
	detail := map[string]any{"hv_id": vm.HVID, "vm_name": vm.Name, "state": vm.State, "released": false}
	if !IsManaged(vm.Notes, id) {
		return detail, nil
	}
	got, err := m.setNotes(ctx, vm.HVID, vm.Notes, removeMarker(vm.Notes, id))
	if err != nil {
		return detail, err
	}
	if IsManaged(got, id) {
		return detail, fail(protocol.ErrStepFailed, "Hyper-V still has %s in the Notes", Marker(id))
	}
	detail["released"] = true
	m.refreshCapacity()
	return detail, nil
}
