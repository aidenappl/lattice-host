package winops

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
)

func run(t *testing.T, f *ps.Fake, kind string, payload any) []protocol.JobStatus {
	t.Helper()
	b, _ := json.Marshal(payload)
	var out []protocol.JobStatus
	New(f).Handle(context.Background(), kind, b, func(s protocol.JobStatus) { out = append(out, s) })
	return out
}

func last(s []protocol.JobStatus) protocol.JobStatus { return s[len(s)-1] }

const (
	guidA = "a1b2c3d4-0000-4000-8000-00000000000a"
	guidB = "a1b2c3d4-0000-4000-8000-00000000000b"
	guidC = "a1b2c3d4-0000-4000-8000-00000000000c"
	guidD = "a1b2c3d4-0000-4000-8000-00000000000d"
)

// searchOut is updates_search's document: one KB update, an interactive
// one, one without a KB and a driver.
const searchOut = `{"check_ok":true,"check_error":null,"pending":[
{"update_id":"` + guidA + `","kb":"5040001","title":"KB1","type":1},
{"update_id":"` + guidB + `","kb":["5040002"],"title":"KB2","type":1,"input":true},
{"update_id":"` + guidC + `","title":"no KB","type":1},
{"update_id":"` + guidD + `","kb":"5040004","title":"driver","type":2}],"history":[]}`

// host_updates reports pending ids as KB<number> (else the update GUID);
// the API sends exactly those back, so both forms must match.
func TestInstallSelectsAndReports(t *testing.T) {
	var installIDs []string
	f := &ps.Fake{Handler: func(name, script string) (string, error, bool) {
		switch name {
		case "updates_search":
			return searchOut, nil, true
		case "updates_install":
			var p struct {
				IDs []string `json:"ids"`
			}
			_ = ps.ParamsOf(script, &p)
			installIDs = p.IDs
			return `{"results":[{"id":"` + guidA + `","title":"KB1","result":2,"hresult":"0x00000000"},{"id":"` + guidC + `","title":"no KB","result":3,"hresult":"0x00000000"}],"reboot_required":true}`, nil, true
		}
		return "", nil, false
	}}
	st := run(t, f, protocol.MsgUpdatesInstall, protocol.UpdatesInstall{JobID: "u1", IDs: []string{"KB5040001", "KB5040002", strings.ToUpper(guidC), "KB5040004", "KB9999999"}})
	d := last(st)
	if d.Status != protocol.JobSucceeded || d.JobID != "u1" || d.Detail["reboot_required"] != true {
		t.Fatalf("result = %+v", d)
	}
	if strings.Join(installIDs, ",") != guidA+","+guidC {
		t.Errorf("installed %v; want the selected, non-interactive software updates by GUID", installIDs)
	}
	if sk := d.Detail["skipped_interactive"].([]string); len(sk) != 1 || sk[0] != "KB5040002" {
		t.Errorf("skipped = %v", sk)
	}
	if np := d.Detail["not_pending"].([]string); strings.Join(np, ",") != "KB5040004,KB9999999" {
		t.Errorf("not_pending = %v (a driver is not installable)", np)
	}
	inst := d.Detail["installed"].([]map[string]any)
	if len(inst) != 2 || inst[0]["id"] != "KB5040001" || inst[0]["update_id"] != guidA || inst[1]["id"] != guidC || inst[1]["result"] != "succeeded_with_errors" {
		t.Errorf("installed = %v", inst)
	}
	if st[0].Step != protocol.StepSearch || st[1].Step != protocol.StepInstall {
		t.Errorf("steps = %+v", st)
	}
	if strings.Contains(scriptInstall, "Restart") || strings.Contains(scriptInstall, "shutdown") {
		t.Error("install script must never reboot")
	}
}

func TestInstallFailures(t *testing.T) {
	f := &ps.Fake{Handler: func(name, _ string) (string, error, bool) {
		switch name {
		case "updates_search":
			return searchOut, nil, true
		case "updates_install":
			return `{"results":[{"id":"` + guidA + `","title":"KB1","result":4,"hresult":"0x80240022"}],"reboot_required":false}`, nil, true
		}
		return "", nil, false
	}}
	if d := last(run(t, f, protocol.MsgUpdatesInstall, protocol.UpdatesInstall{JobID: "u", IDs: []string{"KB5040001"}})); d.Status != protocol.JobFailed || d.Step != protocol.StepInstall || len(d.Detail["failed"].([]map[string]any)) != 1 {
		t.Errorf("failed install = %+v", d)
	}
	empty := &ps.Fake{Handler: func(string, string) (string, error, bool) { return `{"check_ok":true,"pending":[]}`, nil, true }}
	if d := last(run(t, empty, protocol.MsgUpdatesInstall, protocol.UpdatesInstall{})); d.Error != protocol.ErrNoneToApply {
		t.Errorf("nothing pending = %+v", d)
	}
	denied := &ps.Fake{Handler: func(string, string) (string, error, bool) {
		return `{"check_ok":false,"check_error":"Exception from HRESULT: 0x80070005 (E_ACCESSDENIED)"}`, nil, true
	}}
	if d := last(run(t, denied, protocol.MsgUpdatesInstall, protocol.UpdatesInstall{})); d.Error != protocol.ErrStepFailed || d.Step != protocol.StepSearch ||
		!strings.Contains(d.Detail["message"].(string), "E_ACCESSDENIED") {
		t.Errorf("failed search = %+v", d)
	}
	for _, ids := range [][]string{{"a"}, {"KB1; Restart-Computer"}, {guidA, strings.ToUpper(guidA)}} {
		f := &ps.Fake{}
		if d := last(run(t, f, protocol.MsgUpdatesInstall, protocol.UpdatesInstall{IDs: ids})); d.Error != protocol.ErrBadRequest || len(f.Calls) != 0 {
			t.Errorf("ids %v = %+v, calls %v", ids, d, f.Calls)
		}
	}
}

func TestRearm(t *testing.T) {
	lic := func(name string, rearms int) *ps.Fake {
		return &ps.Fake{Handler: func(n, _ string) (string, error, bool) {
			switch n {
			case "licence_read":
				b, _ := json.Marshal(map[string]any{"name": name, "description": "", "rearms": rearms, "grace_min": 1000})
				return string(b), nil, true
			case "licence_rearm":
				return `{"code":0}`, nil, true
			}
			return "", nil, false
		}}
	}
	if d := last(run(t, lic("Windows(R), ServerDatacenterEval edition", 5), protocol.MsgLicenceRearm, protocol.LicenceRearm{JobID: "l"})); d.Status != protocol.JobSucceeded || d.Detail["reboot_required"] != true {
		t.Errorf("rearm = %+v", d)
	}
	f := lic("Windows(R), ServerStandard edition", 5)
	if d := last(run(t, f, protocol.MsgLicenceRearm, protocol.LicenceRearm{})); d.Error != protocol.ErrNotEval || len(f.Calls) != 1 {
		t.Errorf("retail = %+v calls %v", d, f.Calls)
	}
	if d := last(run(t, lic("ServerDatacenterEval", 0), protocol.MsgLicenceRearm, protocol.LicenceRearm{})); d.Error != protocol.ErrNoRearms {
		t.Errorf("no rearms = %+v", d)
	}
}

func TestReboot(t *testing.T) {
	mk := func(running string) (*ps.Fake, *map[string]any) {
		got := &map[string]any{}
		return &ps.Fake{Handler: func(n, script string) (string, error, bool) {
			switch n {
			case "vms_running":
				return running, nil, true
			case "host_reboot":
				_ = ps.ParamsOf(script, got)
				return `{"scheduled":true}`, nil, true
			}
			return "", nil, false
		}}, got
	}
	f, _ := mk(`["lattice-vm-12"]`)
	if d := last(run(t, f, protocol.MsgHostReboot, protocol.HostReboot{Reason: "patch"})); d.Error != protocol.ErrVMsRunning {
		t.Errorf("running VMs = %+v", d)
	}
	f, got := mk(`[]`)
	if d := last(run(t, f, protocol.MsgHostReboot, protocol.HostReboot{JobID: "r", Reason: "patch Tuesday"})); d.Status != protocol.JobSucceeded {
		t.Fatalf("reboot = %+v", d)
	}
	if (*got)["reason"] != "Lattice: patch Tuesday" || (*got)["delay_s"] != 30.0 {
		t.Errorf("params = %v", *got)
	}
	f, _ = mk(`["x"]`)
	if d := last(run(t, f, protocol.MsgHostReboot, protocol.HostReboot{Reason: "x", AllowRunningVMs: true})); d.Status != protocol.JobSucceeded {
		t.Errorf("allow running = %+v", d)
	}
	// The reason is sanitised to one line of printable ASCII without double
	// quotes (one shutdown.exe argument).
	f, got = mk(`[]`)
	if d := last(run(t, f, protocol.MsgHostReboot, protocol.HostReboot{Reason: "a\nb \"c\" \x00\u00e9 " + strings.Repeat("x", 300)})); d.Status != protocol.JobSucceeded {
		t.Fatalf("reboot = %+v", d)
	}
	if r := (*got)["reason"].(string); !strings.HasPrefix(r, "Lattice: a b 'c' ?? x") || len(r) != len("Lattice: ")+MaxReasonLen {
		t.Errorf("reason = %q", r)
	}
	for _, bad := range []protocol.HostReboot{{}, {Reason: " \n "}, {Reason: "x", DelayS: 9999}, {Reason: "x", DelayS: 10}} {
		if d := last(run(t, &ps.Fake{}, protocol.MsgHostReboot, bad)); d.Error != protocol.ErrBadRequest {
			t.Errorf("%+v = %+v", bad, d)
		}
	}
	errF := &ps.Fake{Handler: func(n, _ string) (string, error, bool) {
		if n == "host_reboot" {
			return "", errors.New("shutdown.exe exited 1190"), true
		}
		return `[]`, nil, true
	}}
	if d := last(run(t, errF, protocol.MsgHostReboot, protocol.HostReboot{Reason: "x"})); d.Step != protocol.StepSchedule || d.Status != protocol.JobFailed {
		t.Errorf("schedule failure = %+v", d)
	}
}

func TestIsEval(t *testing.T) {
	if !IsEval("Windows(R), ServerDatacenterEval edition", "") || !IsEval("x", "Windows(R) Operating System, TIMEBASED_EVAL channel") || IsEval("ServerStandard", "RETAIL channel") {
		t.Error("IsEval")
	}
}
