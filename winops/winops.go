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

	"github.com/aidenappl/lattice-host/console"
	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
)

// Commands are the message types this package handles.
var Commands = []string{protocol.MsgUpdatesInstall, protocol.MsgLicenceRearm, protocol.MsgHostReboot}

// Manager runs them, one at a time per host.
type Manager struct {
	PS ps.Executor
	// Lock is the host's maintenance lock, shared with image_build: one
	// maintenance command or image build at a time (vm_busy otherwise).
	Lock *sync.Mutex
}

func New(exec ps.Executor) *Manager { return &Manager{PS: exec, Lock: &sync.Mutex{}} }

type jobError struct {
	code, step string
	err        error
}

func (e *jobError) Error() string { return e.err.Error() }

func fail(code, step, format string, a ...any) error {
	return &jobError{code: code, step: step, err: fmt.Errorf(format, a...)}
}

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
	if !m.Lock.TryLock() {
		send("", protocol.JobFailed, nil, fail(protocol.ErrBusy, "", "another maintenance command or an image build is running"))
		return
	}
	defer m.Lock.Unlock()
	progress := func(step string) { send(step, protocol.JobRunning, nil, nil) }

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

type pending struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Input bool   `json:"input"`
}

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
	progress(protocol.StepSearch)
	var all ps.List[pending]
	if err := m.PS.JSON(ctx, "updates_search", scriptSearch, &all); err != nil {
		return nil, &jobError{code: protocol.ErrStepFailed, step: protocol.StepSearch, err: err}
	}
	var ids []string
	var skipped []string
	for _, u := range all {
		switch {
		case len(req.IDs) > 0 && !slices.Contains(req.IDs, u.ID):
		case u.Input:
			// Interactive updates can't be installed by a service.
			skipped = append(skipped, u.ID)
		default:
			ids = append(ids, u.ID)
		}
	}
	var missing []string
	for _, id := range req.IDs {
		if !slices.ContainsFunc(all, func(u pending) bool { return u.ID == id }) {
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
	if err := m.PS.JSON(ctx, "updates_install", ps.WithParams(scriptInstall, map[string]any{"ids": ids}), &out); err != nil {
		return detail, &jobError{code: protocol.ErrStepFailed, step: protocol.StepInstall, err: err}
	}
	var installed, failed []map[string]any
	for _, r := range out.Results {
		row := map[string]any{"id": r.ID, "title": r.Title, "result": resultName(r.Result), "hresult": r.HResult}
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

func (m *Manager) rearm(ctx context.Context, progress func(string)) (map[string]any, error) {
	var lic struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Rearms      int    `json:"rearms"`
		GraceMin    int64  `json:"grace_min"`
	}
	if err := m.PS.JSON(ctx, "licence_read", scriptLicence, &lic); err != nil {
		return nil, err
	}
	detail := map[string]any{"name": lic.Name, "rearms_before": lic.Rearms, "grace_minutes_before": lic.GraceMin}
	if !IsEval(lic.Name, lic.Description) {
		return detail, fail(protocol.ErrNotEval, "", "%q is not an evaluation licence", lic.Name)
	}
	if lic.Rearms < 1 {
		return detail, fail(protocol.ErrNoRearms, "", "no rearms left")
	}
	progress(protocol.StepRearm)
	var out struct {
		Code int64 `json:"code"`
	}
	if err := m.PS.JSON(ctx, "licence_rearm", scriptRearm, &out); err != nil {
		return detail, &jobError{code: protocol.ErrStepFailed, step: protocol.StepRearm, err: err}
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
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || len(reason) > 200 || strings.ContainsAny(reason, "\r\n") {
		return nil, fail(protocol.ErrBadRequest, "", "reason is required (one line, at most 200 characters)")
	}
	delay := req.DelayS
	if delay <= 0 {
		delay = 30
	}
	if delay > 600 {
		return nil, fail(protocol.ErrBadRequest, "", "delay_s must be at most 600")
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
	if err := m.PS.JSON(ctx, "host_reboot", ps.WithParams(scriptReboot, map[string]any{"delay_s": delay, "reason": "Lattice: " + reason}), &map[string]any{}); err != nil {
		return detail, &jobError{code: protocol.ErrStepFailed, step: protocol.StepSchedule, err: err}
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
