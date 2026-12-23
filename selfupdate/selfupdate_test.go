package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aidenappl/lattice-host/protocol"
)

func TestValidVersion(t *testing.T) {
	for v, want := range map[string]bool{"v1.2.3": true, "v0.0.10": true, "1.2.3": false, "v1.2": false, "v1.2.3-rc1": false,
		"v1.2.3/../x": false, "latest": false, "": false, "v1.2.3\n": false} {
		if ValidVersion(v) != want {
			t.Errorf("ValidVersion(%q) = %v", v, !want)
		}
	}
}

func TestDecide(t *testing.T) {
	cases := []struct {
		running, target string
		allow           bool
		want            Plan
	}{
		{"v0.0.6", "v0.0.7", false, PlanUpgrade},
		{"v0.0.9", "v0.0.10", false, PlanUpgrade}, // numeric, not lexical
		{"v0.1.0", "v0.0.99", false, PlanRefuseDowngrade},
		{"v0.1.0", "v0.0.99", true, PlanUpgrade},
		{"v1.2.3", "v1.2.3", false, PlanNoop},
		{"v1.2.3", "v1.2.3", true, PlanNoop},
		{"dev", "v0.0.1", false, PlanUpgrade},
	}
	for _, c := range cases {
		if got := Decide(c.running, c.target, c.allow); got != c.want {
			t.Errorf("Decide(%s→%s, %v) = %v, want %v", c.running, c.target, c.allow, got, c.want)
		}
	}
}

func TestOnStart(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	pending := &Marker{From: "v0.0.6", To: "v0.0.7", SwappedAt: t0, State: StatePending}
	check := func(name string, m *Marker, running string, now time.Time, want Action, starts int) {
		t.Helper()
		act, next, _ := OnStart(m, running, now)
		if act != want || (m != nil && next.Starts != starts) {
			t.Errorf("%s: action %v starts %d, want %v %d", name, act, next.Starts, want, starts)
		}
	}
	check("no marker", nil, "v0.0.7", t0, ActNone, 0)
	check("first start of the new binary", pending, "v0.0.7", t0.Add(15*time.Second), ActWatch, 1)
	m := *pending
	m.Starts = 1
	check("after one crash", &m, "v0.0.7", t0.Add(time.Minute), ActWatch, 2)
	m.Starts = 2
	check("after two crashes", &m, "v0.0.7", t0.Add(2*time.Minute), ActRollback, 3)
	check("past the deadline", pending, "v0.0.7", t0.Add(Deadline), ActRollback, 1)
	rb := Marker{From: "v0.0.6", To: "v0.0.7", State: StateRolledBack, Reason: "x"}
	check("old binary after rollback", &rb, "v0.0.6", t0, ActReportRolledBack, 0)
	check("old binary, swap never happened", pending, "v0.0.6", t0, ActReportInterrupted, 0)
	check("some other version", pending, "v0.0.9", t0, ActClear, 0)
}

type rig struct {
	dir, exe string
	srv      *httptest.Server
	u        *Updater
	exited   bool
	reports  []protocol.JobStatus
}

// newRig: a "running" binary with content OLD and a release server for
// v0.0.7 serving body with sha256 sum (both overridable).
func newRig(t *testing.T, body, sum string) *rig {
	r := &rig{dir: t.TempDir()}
	r.exe = filepath.Join(r.dir, "lattice-host.exe")
	_ = os.WriteFile(r.exe, []byte("OLD"), 0o755)
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v0.0.7/" + Asset:
			_, _ = w.Write([]byte(body))
		case "/v0.0.7/" + Asset + ".sha256":
			_, _ = w.Write([]byte(sum + "  " + Asset + "\n"))
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(r.srv.Close)
	r.u = New(r.exe, r.dir, "v0.0.6")
	r.u.BaseURL, r.u.HTTP = r.srv.URL, r.srv.Client()
	r.u.IsService = func() bool { return true }
	r.u.RunVersion = func(_ context.Context, path string) (string, error) {
		b, _ := os.ReadFile(path)
		if strings.HasPrefix(string(b), "NEW") {
			return "v0.0.7", nil
		}
		return "v0.0.6", nil
	}
	r.u.Exit = func() { r.exited = true }
	r.u.Settle = 0
	return r
}

func sum(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func (r *rig) run(t *testing.T, payload string) protocol.JobStatus {
	t.Helper()
	r.u.Handle(context.Background(), protocol.MsgHostUpdate, json.RawMessage(payload), func(s protocol.JobStatus) { r.reports = append(r.reports, s) })
	return r.reports[len(r.reports)-1]
}

func content(t *testing.T, p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

func TestHashMismatchLeavesBinaryUntouched(t *testing.T) {
	r := newRig(t, "NEW binary", sum("something else"))
	st := r.run(t, `{"job_id":"j1","version":"v0.0.7"}`)
	if st.Status != protocol.JobFailed || st.Error != ErrChecksum || st.Step != protocol.StepVerifying {
		t.Fatalf("status %+v", st)
	}
	if content(t, r.exe) != "OLD" || r.exited {
		t.Error("the running binary was touched")
	}
	entries, _ := os.ReadDir(r.dir)
	if len(entries) != 1 {
		t.Errorf("left files behind: %v", entries)
	}
}

func TestUpdateSwapsAndRestarts(t *testing.T) {
	r := newRig(t, "NEW binary", sum("NEW binary"))
	st := r.run(t, `{"job_id":"j1","version":"v0.0.7"}`)
	var steps []string
	for _, s := range r.reports {
		steps = append(steps, s.Step)
	}
	if strings.Join(steps, ",") != "downloading,verifying,swapping,restarting" || st.Status != protocol.JobRunning || !r.exited {
		t.Fatalf("steps %v, last %+v, exited %v", steps, st, r.exited)
	}
	if content(t, r.exe) != "NEW binary" || content(t, r.exe+".old") != "OLD" {
		t.Error("swap did not happen")
	}
	m, err := r.u.loadMarker()
	if err != nil || m == nil || m.State != StatePending || m.From != "v0.0.6" || m.To != "v0.0.7" || m.JobID != "j1" {
		t.Fatalf("marker %+v %v", m, err)
	}
}

func TestRefusals(t *testing.T) {
	r := newRig(t, "NEW", sum("NEW"))
	for payload, code := range map[string]string{
		`{"job_id":"j","version":"0.0.7"}`:  protocol.ErrBadRequest,
		`{"job_id":"j","version":"v0.0.5"}`: ErrDowngrade,
	} {
		if st := r.run(t, payload); st.Status != protocol.JobFailed || st.Error != code {
			t.Errorf("%s: %+v", payload, st)
		}
	}
	if st := r.run(t, `{"job_id":"j","version":"v0.0.6"}`); st.Status != protocol.JobSucceeded || st.Detail["noop"] != true {
		t.Errorf("same version: %+v", st)
	}
	r.u.IsService = func() bool { return false }
	if st := r.run(t, `{"job_id":"j","version":"v0.0.7"}`); st.Error != ErrNotService {
		t.Errorf("console run: %+v", st)
	}
	r.u.IsService = func() bool { return true }
	r.u.Busy = func() bool { return true }
	if st := r.run(t, `{"job_id":"j","version":"v0.0.7"}`); st.Error != protocol.ErrBusy {
		t.Errorf("busy: %+v", st)
	}
	r.u.Busy = nil
	// The release reports another version: refused, untouched.
	r.u.RunVersion = func(context.Context, string) (string, error) { return "v0.0.8", nil }
	if st := r.run(t, `{"job_id":"j","version":"v0.0.7"}`); st.Error != ErrVersionMismatch {
		t.Errorf("version mismatch: %+v", st)
	}
	if content(t, r.exe) != "OLD" || r.exited {
		t.Error("binary touched by a refused update")
	}
}

type sink struct{ sent []protocol.Envelope }

func (s *sink) Send(e protocol.Envelope) error { s.sent = append(s.sent, e); return nil }

// The whole cycle across "processes": update, the new binary crashes twice,
// the third start rolls back, the old binary reports failed.
func TestRollbackCycle(t *testing.T) {
	r := newRig(t, "NEW binary", sum("NEW binary"))
	r.run(t, `{"job_id":"j1","version":"v0.0.7"}`)
	t0 := time.Now().UTC()
	start := func(version string) *Updater {
		u := New(r.exe, r.dir, version)
		u.Exit = func() { r.exited = true }
		r.exited = false
		u.Startup(t0.Add(30 * time.Second))
		return u
	}
	start("v0.0.7") // start 1
	start("v0.0.7") // start 2 (after a crash)
	if r.exited || content(t, r.exe) != "NEW binary" {
		t.Fatal("rolled back too early")
	}
	start("v0.0.7") // start 3: two crashes
	if !r.exited || content(t, r.exe) != "OLD" || content(t, r.exe+".failed") != "NEW binary" {
		t.Fatalf("no rollback: exited %v exe %q", r.exited, content(t, r.exe))
	}
	old := start("v0.0.6")
	s := &sink{}
	old.OnConnected(s)
	if len(s.sent) != 1 {
		t.Fatalf("sent %d", len(s.sent))
	}
	st := s.sent[0].Payload.(protocol.JobStatus)
	if st.Status != protocol.JobFailed || st.Error != ErrRolledBack || st.JobID != "j1" || !strings.Contains(st.Detail["message"].(string), "crashed 2 times") {
		t.Errorf("report %+v", st)
	}
	if m, _ := old.loadMarker(); m != nil {
		t.Error("marker kept after the report")
	}
}

func TestSuccessReportedByNewProcess(t *testing.T) {
	r := newRig(t, "NEW binary", sum("NEW binary"))
	r.run(t, `{"job_id":"j1","version":"v0.0.7"}`)
	u := New(r.exe, r.dir, "v0.0.7")
	u.Exit = func() { t.Error("exited") }
	u.Startup(time.Now().UTC())
	s := &sink{}
	u.OnConnected(s)
	u.OnConnected(s) // a reconnect reports nothing more
	if len(s.sent) != 1 {
		t.Fatalf("sent %d", len(s.sent))
	}
	st := s.sent[0].Payload.(protocol.JobStatus)
	if st.Status != protocol.JobSucceeded || st.Detail["version"] != "v0.0.7" || st.Detail["from_version"] != "v0.0.6" || st.JobID != "j1" {
		t.Errorf("report %+v", st)
	}
	if m, _ := u.loadMarker(); m != nil {
		t.Error("marker kept")
	}
}
