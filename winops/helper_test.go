package winops

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aidenappl/lattice-host/maint"
	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
)

// recorder is a maint.Runner standing in for the SYSTEM helper: it
// validates like the helper (the same action table) and answers from out.
type recorder struct {
	actions []string
	params  []json.RawMessage
	out     map[string]string
	err     map[string]error
}

func (r *recorder) Do(_ context.Context, action string, params, out any) error {
	b, _ := json.Marshal(params)
	if params == nil {
		b = nil
	}
	r.actions = append(r.actions, action)
	r.params = append(r.params, b)
	if _, err := HelperActions()[action].Validate(b); err != nil {
		return err
	}
	if err := r.err[action]; err != nil {
		return err
	}
	if s, ok := r.out[action]; ok && out != nil {
		return json.Unmarshal([]byte(s), out)
	}
	return nil
}

// helperManager is a non-elevated agent with the helper present: only the
// steps that need an administrator go to the helper.
func helperManager(local *ps.Fake, helper *recorder) *Manager {
	return &Manager{PS: local, Priv: helper, Mode: func() string { return maint.Present }, Lock: &sync.Mutex{}}
}

func handle(m *Manager, kind string, payload any) []protocol.JobStatus {
	b, _ := json.Marshal(payload)
	var out []protocol.JobStatus
	m.Handle(context.Background(), kind, b, func(s protocol.JobStatus) { out = append(out, s) })
	return out
}

func TestStepsGoThroughTheHelper(t *testing.T) {
	local := &ps.Fake{Outputs: map[string]string{
		"licence_read": `{"name":"Windows(R), ServerDatacenterEval edition","rearms":3,"grace_min":10}`,
		"vms_running":  `[]`,
	}}
	h := &recorder{out: map[string]string{
		ActionUpdatesSearch:  searchOut,
		ActionUpdatesInstall: `{"results":[{"id":"` + guidA + `","title":"KB1","result":2,"hresult":"0x00000000"}],"reboot_required":true}`,
		ActionLicenceRearm:   `{"code":0}`,
	}}
	m := helperManager(local, h)

	st := handle(m, protocol.MsgUpdatesInstall, protocol.UpdatesInstall{JobID: "u", IDs: []string{"KB5040001"}})
	if d := last(st); d.Status != protocol.JobSucceeded || st[0].Step != protocol.StepSearch || st[1].Step != protocol.StepInstall {
		t.Fatalf("install = %+v", st)
	}
	if !slices.Equal(h.actions, []string{ActionUpdatesSearch, ActionUpdatesInstall}) || string(h.params[1]) != `{"ids":["`+guidA+`"]}` {
		t.Errorf("helper got %v %s", h.actions, h.params)
	}

	h.actions = nil
	if d := last(handle(m, protocol.MsgLicenceRearm, protocol.LicenceRearm{JobID: "l"})); d.Status != protocol.JobSucceeded {
		t.Errorf("rearm = %+v", d)
	}
	if !slices.Equal(h.actions, []string{ActionLicenceRearm}) {
		t.Errorf("helper got %v; the licence read stays in-process", h.actions)
	}

	h.actions = nil
	if d := last(handle(m, protocol.MsgHostReboot, protocol.HostReboot{JobID: "r", Reason: "patch run 7"})); d.Status != protocol.JobSucceeded {
		t.Errorf("reboot = %+v", d)
	}
	if !slices.Equal(h.actions, []string{ActionHostReboot}) || string(h.params[len(h.params)-1]) != `{"reason":"patch run 7","delay_s":30}` {
		t.Errorf("helper got %v %s", h.actions, h.params)
	}
	if slices.Contains(local.Calls, "updates_search") || slices.Contains(local.Calls, "host_reboot") || slices.Contains(local.Calls, "licence_rearm") {
		t.Errorf("privileged step ran in-process: %v", local.Calls)
	}
}

func TestHelperFailureFailsTheStep(t *testing.T) {
	h := &recorder{out: map[string]string{ActionUpdatesSearch: searchOut},
		err: map[string]error{ActionUpdatesInstall: &maint.HelperError{Code: maint.CodeFailed, Message: "updates_install: Exception 0x80240022"}}}
	d := last(handle(helperManager(&ps.Fake{}, h), protocol.MsgUpdatesInstall, protocol.UpdatesInstall{JobID: "u"}))
	if d.Status != protocol.JobFailed || d.Error != protocol.ErrStepFailed || d.Step != protocol.StepInstall || !strings.Contains(d.Detail["message"].(string), "0x80240022") {
		t.Errorf("install = %+v", d)
	}
	h = &recorder{err: map[string]error{ActionUpdatesSearch: errors.New("task LatticeHostMaint did not pick up the request within 2m0s")}}
	d = last(handle(helperManager(&ps.Fake{}, h), protocol.MsgUpdatesInstall, protocol.UpdatesInstall{JobID: "u"}))
	if d.Step != protocol.StepSearch || !strings.Contains(d.Detail["message"].(string), "pick up") {
		t.Errorf("search = %+v", d)
	}
}

// Not elevated and no helper: refused before anything runs, so nothing
// half-happens at the host.
func TestMissingHelperRefusesUpFront(t *testing.T) {
	for _, kind := range Commands {
		local, h := &ps.Fake{}, &recorder{}
		m := helperManager(local, h)
		m.Mode = func() string { return maint.Missing }
		st := handle(m, kind, map[string]any{"job_id": "j", "reason": "x"})
		if len(st) != 1 || st[0].Status != protocol.JobFailed || st[0].Error != protocol.ErrMaintHelperMissing || st[0].Detail["maint_helper"] != maint.Missing {
			t.Errorf("%s = %+v", kind, st)
		}
		if len(local.Calls)+len(h.actions) != 0 {
			t.Errorf("%s ran %v %v", kind, local.Calls, h.actions)
		}
		if !m.Lock.TryLock() {
			t.Errorf("%s left the lock held", kind)
		}
	}
	// Elevated (not_needed) runs in-process as before.
	m := New(&ps.Fake{Outputs: map[string]string{"vms_running": `[]`, "host_reboot": `{"scheduled":true}`}})
	m.Mode = func() string { return maint.NotNeeded }
	if d := last(handle(m, protocol.MsgHostReboot, protocol.HostReboot{Reason: "x"})); d.Status != protocol.JobSucceeded {
		t.Errorf("elevated reboot = %+v", d)
	}
}

func TestHelperActionTable(t *testing.T) {
	acts := HelperActions()
	var names []string
	for n := range acts {
		names = append(names, n)
	}
	slices.Sort(names)
	if strings.Join(names, ",") != "host_reboot,licence_rearm,updates_install,updates_search" {
		t.Fatalf("actions = %v: the helper runs exactly these", names)
	}
	refused := map[string][]string{
		ActionUpdatesSearch: {`{"x":1}`, `[]`, `{"script":"Get-Process"}`},
		ActionLicenceRearm:  {`{"force":true}`},
		ActionUpdatesInstall: {``, `{}`, `{"ids":[]}`, `{"ids":["a"]}`, `{"ids":["KB12"]}`, `{"ids":["KB5040001","kb5040001"]}`,
			`{"ids":["` + guidA + `"],"path":"C:\\x.msu"}`, `{"ids":["` + guidA + `;rm"]}`, `{"ids":"` + guidA + `"}`,
			`{"ids":[` + strings.Repeat(`"KB5040001",`, MaxInstallIDs) + `"KB5040002"]}`},
		ActionHostReboot: {``, `{"delay_s":30}`, `{"reason":"","delay_s":30}`, `{"reason":"a\"b","delay_s":30}`, `{"reason":"a\nb","delay_s":30}`,
			`{"reason":"caf\u00e9","delay_s":30}`, `{"reason":" x","delay_s":30}`, `{"reason":"x","delay_s":29}`, `{"reason":"x","delay_s":601}`,
			`{"reason":"x"}`, `{"reason":"x","delay_s":30,"allow_running_vms":true}`, `{"reason":"` + strings.Repeat("x", MaxReasonLen+1) + `","delay_s":30}`},
	}
	for name, cases := range refused {
		for _, c := range cases {
			if _, err := acts[name].Validate(json.RawMessage(c)); err == nil {
				t.Errorf("%s accepted %s", name, c)
			}
		}
	}
	accepted := map[string][]string{
		ActionUpdatesSearch:  {``, `{}`, `null`},
		ActionLicenceRearm:   {``, `{}`},
		ActionUpdatesInstall: {`{"ids":["KB5040001","` + guidA + `"]}`},
		ActionHostReboot:     {`{"reason":"patch run 7","delay_s":30}`, `{"reason":"x","delay_s":600}`},
	}
	for name, cases := range accepted {
		for _, c := range cases {
			if _, err := acts[name].Validate(json.RawMessage(c)); err != nil {
				t.Errorf("%s refused %s: %v", name, c, err)
			}
		}
	}
}

// The helper re-checks the licence: a request alone can't rearm a retail
// edition or one with no rearms left.
func TestHelperRearmRechecks(t *testing.T) {
	act := HelperActions()[ActionLicenceRearm]
	for _, lic := range []string{`{"name":"Windows(R), ServerStandard edition","rearms":5}`, `{"name":"ServerDatacenterEval","rearms":0}`} {
		f := &ps.Fake{Outputs: map[string]string{"licence_read": lic, "licence_rearm": `{"code":0}`}}
		_, err := act.Run(context.Background(), f, nil)
		var re *maint.RefusedError
		if !errors.As(err, &re) || slices.Contains(f.Calls, "licence_rearm") {
			t.Errorf("%s: err %v, calls %v", lic, err, f.Calls)
		}
	}
	f := &ps.Fake{Outputs: map[string]string{"licence_read": `{"name":"ServerDatacenterEval","rearms":2}`, "licence_rearm": `{"code":0}`}}
	if out, err := act.Run(context.Background(), f, nil); err != nil || string(out) != `{"code":0}` {
		t.Errorf("rearm = %s %v", out, err)
	}
}

func TestHelperRebootAddsPrefix(t *testing.T) {
	act := HelperActions()[ActionHostReboot]
	p, err := act.Validate(json.RawMessage(`{"reason":"patch run 7","delay_s":45}`))
	if err != nil {
		t.Fatal(err)
	}
	f := &ps.Fake{Outputs: map[string]string{"host_reboot": `{"scheduled":true}`}}
	if _, err := act.Run(context.Background(), f, p); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = ps.ParamsOf(f.Scripts[0], &got)
	if got["reason"] != "Lattice: patch run 7" || got["delay_s"] != 45.0 {
		t.Errorf("params = %v", got)
	}
}

func TestSanitizeReason(t *testing.T) {
	for in, want := range map[string]string{
		"patch run 7":            "patch run 7",
		"  a\r\nb\t ":            "a  b",
		`say "hi"`:               "say 'hi'",
		"caf\u00e9 \x07":         "caf? ?",
		"":                       "",
		strings.Repeat("x", 250): strings.Repeat("x", MaxReasonLen),
	} {
		if got := SanitizeReason(in); got != want {
			t.Errorf("SanitizeReason(%q) = %q, want %q", in, got, want)
		}
	}
}
