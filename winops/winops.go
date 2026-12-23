// Package winops runs the Windows maintenance commands for APL-931:
// updates_install (module windows.updates), licence_rearm (windows.licence)
// and host_reboot (windows.reboot). The agent runs each only when its module
// is in writable_modules. Planning, draining and VM shutdown are the API's.
package winops

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aidenappl/lattice-host/console"
	"github.com/aidenappl/lattice-host/maint"
	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
)

// Commands are the message types this package handles.
var Commands = []string{protocol.MsgUpdatesInstall, protocol.MsgLicenceRearm, protocol.MsgHostReboot}

// Manager runs them, one at a time per host.
type Manager struct {
	// PS runs the steps the service account may run itself (the licence
	// read, the running-VM check).
	PS ps.Executor
	// Priv runs the steps that need an administrator (the Windows Update
	// search and install, the rearm, scheduling the reboot): in-process when
	// the agent is elevated, through the SYSTEM helper otherwise
	// (maint.Router).
	Priv maint.Runner
	// Mode is the maint helper capability; nil means not_needed.
	Mode func() string
	// Lock is the host's maintenance lock, shared with image_build: one
	// maintenance command or image build at a time (vm_busy otherwise).
	Lock *sync.Mutex
}

// New runs everything in-process through exec (an elevated agent, tests).
func New(exec ps.Executor) *Manager {
	return &Manager{PS: exec, Priv: maint.Local{Actions: HelperActions(), Exec: func(time.Duration) ps.Executor { return exec }}, Lock: &sync.Mutex{}}
}

type jobError struct {
	code, step string
	err        error
}

func (e *jobError) Error() string { return e.err.Error() }

func fail(code, step, format string, a ...any) error {
	return &jobError{code: code, step: step, err: fmt.Errorf(format, a...)}
}

func stepFailed(step string, err error) error {
	return &jobError{code: protocol.ErrStepFailed, step: step, err: err}
}

// helperWait is how long a maintenance step waits for the helper while a
// collector's Windows Update search is with it.
const helperWait = 15 * time.Minute

// Handle runs one command and reports host_job_status; the last report is
// the outcome.
func (m *Manager) Handle(ctx context.Context, kind string, payload json.RawMessage, report func(protocol.JobStatus)) {
	var ref struct {
		JobID string `json:"job_id"`
	}
	_ = json.Unmarshal(payload, &ref)
	send := func(step, status string, detail map[string]any, err error) {
		s := protocol.JobStatus{JobID: ref.JobID, Kind: kind, Step: step, Status: status, Detail: map[string]any{}}
		for k, v := range detail {
			s.Detail[k] = v
		}
		if err != nil {
			s.Error = protocol.ErrStepFailed
			if je, ok := err.(*jobError); ok {
				s.Error = je.code
				if je.step != "" {
					s.Step = je.step
				}
			}
			s.Detail["message"] = console.Redact(err.Error())
		}
		report(s)
	}
	// Without elevation and without the helper every step would fail at
	// the host: refuse before anything runs.
	if m.Mode != nil && m.Mode() == maint.Missing {
		send("", protocol.JobFailed, map[string]any{"maint_helper": maint.Missing}, fail(protocol.ErrMaintHelperMissing, "",
			"the agent is not elevated and the %s task is not installed: run `lattice-host service install-helper` as an administrator", maint.TaskName))
		return
	}
	if !m.Lock.TryLock() {
		send("", protocol.JobFailed, nil, fail(protocol.ErrBusy, "", "another maintenance command or an image build is running"))
		return
	}
	defer m.Lock.Unlock()
	progress := func(step string) { send(step, protocol.JobRunning, nil, nil) }
	ctx = maint.WithWait(maint.WithJobID(ctx, ref.JobID), helperWait)

	var detail map[string]any
	var err error
	switch kind {
	case protocol.MsgUpdatesInstall:
		var req protocol.UpdatesInstall
		if err = json.Unmarshal(payload, &req); err == nil {
			detail, err = m.install(ctx, req, progress)
		}
	case protocol.MsgLicenceRearm:
		detail, err = m.rearm(ctx, progress)
	case protocol.MsgHostReboot:
		var req protocol.HostReboot
		if err = json.Unmarshal(payload, &req); err == nil {
			detail, err = m.reboot(ctx, req, progress)
		}
	default:
		err = fail(protocol.ErrUnknownCommand, "", "unknown command %q", kind)
	}
	if err != nil {
		send("", protocol.JobFailed, detail, err)
		return
	}
	send("", protocol.JobSucceeded, detail, nil)
}

// SearchResult is what updates_search prints (collectors decode the same
// document for host_updates).
type SearchResult struct {
	CheckOK    bool                   `json:"check_ok"`
	CheckError *string                `json:"check_error"`
	Pending    ps.List[PendingUpdate] `json:"pending"`
}

// PendingUpdate is one pending update from the search.
type PendingUpdate struct {
	UpdateID string          `json:"update_id"`
	KB       ps.List[string] `json:"kb"`
	Title    string          `json:"title"`
	Type     int             `json:"type"`
	Input    bool            `json:"input"`
}

// ID is the update's id as host_updates reports it: KB<number>, else the
// update id.
func (u PendingUpdate) ID() string {
	if len(u.KB) > 0 {
		return "KB" + u.KB[0]
	}
	return u.UpdateID
}

func (u PendingUpdate) matches(id string) bool {
	if strings.EqualFold(id, u.UpdateID) {
		return true
	}
	for _, kb := range u.KB {
		if strings.EqualFold(id, "KB"+kb) {
			return true
		}
	}
	return false
}

// WUA UpdateType: 1 software, 2 driver. Only software updates are installed.
const updateTypeSoftware = 1

type result struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Result  int    `json:"result"`
	HResult string `json:"hresult"`
}

// WUA OperationResultCode: 2 succeeded, 3 succeeded with errors.
func resultName(c int) string {
	return map[int]string{0: "not_started", 1: "in_progress", 2: "succeeded", 3: "succeeded_with_errors", 4: "failed", 5: "aborted"}[c]
}

func (m *Manager) install(ctx context.Context, req protocol.UpdatesInstall, progress func(string)) (map[string]any, error) {
	if err := CheckUpdateIDs(req.IDs, false); err != nil {
		return nil, fail(protocol.ErrBadRequest, "", "%v", err)
	}
	progress(protocol.StepSearch)
	var found SearchResult
	if err := m.Priv.Do(ctx, ActionUpdatesSearch, nil, &found); err != nil {
		return nil, stepFailed(protocol.StepSearch, err)
	}
	if !found.CheckOK {
		msg := "the Windows Update search failed"
		if found.CheckError != nil {
			msg += ": " + *found.CheckError
		}
		return nil, fail(protocol.ErrStepFailed, protocol.StepSearch, "%s", msg)
	}
	var ids, skipped []string
	shown := map[string]string{} // update id -> the id host_updates reports
	for _, u := range found.Pending {
		switch {
		case u.Type != updateTypeSoftware:
		case len(req.IDs) > 0 && !slices.ContainsFunc(req.IDs, u.matches):
		case u.Input:
			// Interactive updates can't be installed by a service.
			skipped = append(skipped, u.ID())
		default:
			ids = append(ids, u.UpdateID)
			shown[strings.ToLower(u.UpdateID)] = u.ID()
		}
	}
	var missing []string
	for _, id := range req.IDs {
		if !slices.ContainsFunc(found.Pending, func(u PendingUpdate) bool { return u.Type == updateTypeSoftware && u.matches(id) }) {
			missing = append(missing, id)
		}
	}
	detail := map[string]any{"skipped_interactive": orEmpty(skipped), "not_pending": orEmpty(missing)}
	if len(ids) == 0 {
		return detail, fail(protocol.ErrNoneToApply, protocol.StepSearch, "no pending update matches")
	}
	progress(protocol.StepInstall)
	var out struct {
		Results        ps.List[result] `json:"results"`
		RebootRequired bool            `json:"reboot_required"`
	}
	if err := m.Priv.Do(ctx, ActionUpdatesInstall, InstallParams{IDs: ids}, &out); err != nil {
		return detail, stepFailed(protocol.StepInstall, err)
	}
	var installed, failed []map[string]any
	for _, r := range out.Results {
		id := r.ID
		if s, ok := shown[strings.ToLower(r.ID)]; ok {
			id = s
		}
		row := map[string]any{"id": id, "update_id": r.ID, "title": r.Title, "result": resultName(r.Result), "hresult": r.HResult}
		if r.Result == 2 || r.Result == 3 {
			installed = append(installed, row)
		} else {
			failed = append(failed, row)
		}
	}
	detail["installed"], detail["failed"], detail["reboot_required"] = orEmptyM(installed), orEmptyM(failed), out.RebootRequired
	if len(failed) > 0 {
		return detail, fail(protocol.ErrStepFailed, protocol.StepInstall, "%d of %d updates failed", len(failed), len(out.Results))
	}
	return detail, nil
}

// licence is scriptLicence's output.
type licence struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Rearms      int    `json:"rearms"`
	GraceMin    int64  `json:"grace_min"`
}

// rearmable refuses what licence_rearm must not touch.
func (l licence) rearmable() error {
	if !IsEval(l.Name, l.Description) {
		return fail(protocol.ErrNotEval, "", "%q is not an evaluation licence", l.Name)
	}
	if l.Rearms < 1 {
		return fail(protocol.ErrNoRearms, "", "no rearms left")
	}
	return nil
}

func (m *Manager) rearm(ctx context.Context, progress func(string)) (map[string]any, error) {
	// The licence read works for the service account (CIM); only
	// ReArmWindows needs an administrator.
	var lic licence
	if err := m.PS.JSON(ctx, "licence_read", scriptLicence, &lic); err != nil {
		return nil, err
	}
	detail := map[string]any{"name": lic.Name, "rearms_before": lic.Rearms, "grace_minutes_before": lic.GraceMin}
	if err := lic.rearmable(); err != nil {
		return detail, err
	}
	progress(protocol.StepRearm)
	var out struct {
		Code int64 `json:"code"`
	}
	if err := m.Priv.Do(ctx, ActionLicenceRearm, nil, &out); err != nil {
		return detail, stepFailed(protocol.StepRearm, err)
	}
	if out.Code != 0 {
		return detail, fail(protocol.ErrStepFailed, protocol.StepRearm, "ReArmWindows returned 0x%08X", uint32(out.Code))
	}
	detail["reboot_required"] = true
	return detail, nil
}

// IsEval reports whether a licence is an evaluation edition.
func IsEval(name, desc string) bool {
	s := strings.ToLower(name + " " + desc)
	return strings.Contains(s, "eval") || strings.Contains(s, "timebased_eval")
}

func (m *Manager) reboot(ctx context.Context, req protocol.HostReboot, progress func(string)) (map[string]any, error) {
	reason := SanitizeReason(req.Reason)
	if reason == "" {
		return nil, fail(protocol.ErrBadRequest, "", "reason is required")
	}
	delay := req.DelayS
	if delay == 0 {
		delay = DefaultRebootDelay
	}
	if delay < MinRebootDelay || delay > MaxRebootDelay {
		return nil, fail(protocol.ErrBadRequest, "", "delay_s must be %d-%d", MinRebootDelay, MaxRebootDelay)
	}
	var running ps.List[string]
	if err := m.PS.JSON(ctx, "vms_running", scriptRunningManaged, &running); err != nil {
		return nil, err
	}
	detail := map[string]any{"running_lattice_vms": orEmpty(running), "delay_s": delay}
	if len(running) > 0 && !req.AllowRunningVMs {
		return detail, fail(protocol.ErrVMsRunning, "", "%d Lattice VMs are still running", len(running))
	}
	progress(protocol.StepSchedule)
	if err := m.Priv.Do(ctx, ActionHostReboot, RebootParams{Reason: reason, DelayS: delay}, nil); err != nil {
		return detail, stepFailed(protocol.StepSchedule, err)
	}
	return detail, nil
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func orEmptyM(s []map[string]any) []map[string]any {
	if s == nil {
		return []map[string]any{}
	}
	return s
}
