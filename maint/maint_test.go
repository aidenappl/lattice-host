package maint

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aidenappl/lattice-host/ps"
)

var t0 = time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC)

// echo is a one-action table: "echo" {msg} prints {"msg": msg}; "boom"
// fails; "nope" refuses at run time.
func table(ran *int32) map[string]Action {
	return map[string]Action{
		"echo": {Timeout: time.Minute,
			Validate: func(raw json.RawMessage) (any, error) {
				var p struct {
					Msg string `json:"msg"`
				}
				if err := Strict(raw, &p); err != nil {
					return nil, err
				}
				if p.Msg == "" {
					return nil, errors.New("msg is required")
				}
				return p.Msg, nil
			},
			Run: func(ctx context.Context, exec ps.Executor, p any) (json.RawMessage, error) {
				atomic.AddInt32(ran, 1)
				b, _ := json.Marshal(map[string]any{"msg": p})
				return b, nil
			}},
		"boom": {Timeout: time.Minute, Validate: func(json.RawMessage) (any, error) { return nil, nil },
			Run: func(context.Context, ps.Executor, any) (json.RawMessage, error) {
				atomic.AddInt32(ran, 1)
				return nil, errors.New("WUA said no")
			}},
		"nope": {Timeout: time.Minute, Validate: func(json.RawMessage) (any, error) { return nil, nil },
			Run: func(context.Context, ps.Executor, any) (json.RawMessage, error) {
				return nil, &RefusedError{Reason: "not an evaluation licence"}
			}},
	}
}

func goodReq() Request {
	return Request{V: 1, JobID: "op-1-install", Nonce: strings.Repeat("ab", 16), Action: "echo", Params: json.RawMessage(`{"msg":"hi"}`), CreatedAt: t0}
}

func TestCheckRefusals(t *testing.T) {
	var ran int32
	acts := table(&ran)
	if _, p, err := Check(goodReq(), acts, t0.Add(time.Minute)); err != nil || p != "hi" {
		t.Fatalf("good request: %v %v", p, err)
	}
	cases := map[string]func(*Request){
		"version":         func(r *Request) { r.V = 2 },
		"no nonce":        func(r *Request) { r.Nonce = "" },
		"short nonce":     func(r *Request) { r.Nonce = "abcd" },
		"upper nonce":     func(r *Request) { r.Nonce = strings.Repeat("AB", 16) },
		"bad job id":      func(r *Request) { r.JobID = "x; rm -rf" },
		"no job id":       func(r *Request) { r.JobID = "" },
		"unknown action":  func(r *Request) { r.Action = "run_script" },
		"path action":     func(r *Request) { r.Action = `C:\Windows\System32\cmd.exe` },
		"no created_at":   func(r *Request) { r.CreatedAt = time.Time{} },
		"stale":           func(r *Request) { r.CreatedAt = t0.Add(-MaxAge - time.Second) },
		"future":          func(r *Request) { r.CreatedAt = t0.Add(time.Minute) },
		"bad params":      func(r *Request) { r.Params = json.RawMessage(`{"msg":""}`) },
		"unknown field":   func(r *Request) { r.Params = json.RawMessage(`{"msg":"hi","cmd":"calc"}`) },
		"trailing params": func(r *Request) { r.Params = json.RawMessage(`{"msg":"hi"}{"msg":"again"}`) },
	}
	for name, mut := range cases {
		r := goodReq()
		mut(&r)
		var re *RefusedError
		if _, _, err := Check(r, acts, t0); !errors.As(err, &re) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if ran != 0 {
		t.Error("Check ran an action")
	}
}

func writeReq(t *testing.T, dir string, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	if err := os.WriteFile(filepath.Join(dir, RequestFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readRes(t *testing.T, dir string) Result {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, ResultFile))
	if err != nil {
		t.Fatal(err)
	}
	var r Result
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func serve(dir string, acts map[string]Action, now time.Time) (Result, error) {
	return Serve(context.Background(), dir, acts, func(time.Duration) ps.Executor { return &ps.Fake{} }, func() time.Time { return now }, nil)
}

func TestServe(t *testing.T) {
	var ran int32
	acts := table(&ran)
	dir := t.TempDir()

	writeReq(t, dir, goodReq())
	res, err := serve(dir, acts, t0.Add(10*time.Second))
	if err != nil || !res.OK || string(res.Output) != `{"msg":"hi"}` || res.Nonce != goodReq().Nonce || res.JobID != "op-1-install" {
		t.Fatalf("serve = %+v %v", res, err)
	}
	if got := readRes(t, dir); !got.OK || string(got.Output) != `{"msg":"hi"}` {
		t.Errorf("result file = %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, RequestFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("request not consumed")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}

	// A stale request is refused, consumed, and never run.
	ran = 0
	writeReq(t, dir, goodReq())
	res, _ = serve(dir, acts, t0.Add(3*time.Minute))
	if res.OK || res.Code != CodeRefused || !strings.Contains(res.Error, "stale") || ran != 0 {
		t.Errorf("stale = %+v ran %d", res, ran)
	}
	if _, err := os.Stat(filepath.Join(dir, RequestFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("stale request not consumed")
	}

	// Malformed and unknown-field requests are refused.
	for _, body := range []any{"not json", map[string]any{"v": 1, "nonce": goodReq().Nonce, "job_id": "j", "action": "echo", "params": map[string]string{"msg": "x"}, "created_at": t0, "script": "calc.exe"}} {
		if s, ok := body.(string); ok {
			_ = os.WriteFile(filepath.Join(dir, RequestFile), []byte(s), 0o600)
		} else {
			writeReq(t, dir, body)
		}
		if res, _ := serve(dir, acts, t0); res.OK || res.Code != CodeRefused || ran != 0 {
			t.Errorf("%v = %+v", body, res)
		}
	}

	// Failures and run-time refusals.
	r := goodReq()
	r.Action, r.Params = "boom", nil
	writeReq(t, dir, r)
	if res, _ := serve(dir, acts, t0); res.OK || res.Code != CodeFailed || res.Error != "WUA said no" || res.Action != "boom" {
		t.Errorf("boom = %+v", res)
	}
	r.Action = "nope"
	writeReq(t, dir, r)
	if res, _ := serve(dir, acts, t0); res.Code != CodeRefused {
		t.Errorf("nope = %+v", res)
	}

	// No request: nothing to do, no result.
	_ = os.Remove(filepath.Join(dir, ResultFile))
	if _, err := serve(dir, acts, t0); err == nil {
		t.Error("no request: want an error")
	}
	if _, err := os.Stat(filepath.Join(dir, ResultFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("result written without a request")
	}

	// Oversized requests are refused unread.
	_ = os.WriteFile(filepath.Join(dir, RequestFile), make([]byte, MaxRequestBytes+1), 0o600)
	if _, err := serve(dir, acts, t0); err == nil {
		t.Error("oversized request accepted")
	}
}

// The service account can write in the maint dir; the helper (SYSTEM) must
// not follow links it plants.
func TestServeRefusesLinks(t *testing.T) {
	var ran int32
	acts := table(&ran)
	dir := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim.json")
	b, _ := json.Marshal(goodReq())
	_ = os.WriteFile(victim, b, 0o600)
	if err := os.Symlink(victim, filepath.Join(dir, RequestFile)); err != nil {
		t.Skip("no symlinks:", err)
	}
	if _, err := serve(dir, acts, t0); err == nil || ran != 0 {
		t.Errorf("symlinked request: err %v ran %d", err, ran)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Error("the link's target was removed")
	}

	// A planted result link is replaced, not written through.
	writeReq(t, dir, goodReq())
	target := filepath.Join(t.TempDir(), "system-file")
	_ = os.WriteFile(target, []byte("keep"), 0o600)
	_ = os.Symlink(target, filepath.Join(dir, ResultFile))
	if res, err := serve(dir, acts, t0); err != nil || !res.OK {
		t.Fatalf("serve = %+v %v", res, err)
	}
	if b, _ := os.ReadFile(target); string(b) != "keep" {
		t.Errorf("wrote through the result link: %q", b)
	}
	if fi, _ := os.Lstat(filepath.Join(dir, ResultFile)); fi.Mode()&os.ModeSymlink != 0 {
		t.Error("result is still a link")
	}

	// The directory itself must not be a link.
	link := filepath.Join(t.TempDir(), "maint")
	_ = os.Symlink(dir, link)
	writeReq(t, dir, goodReq())
	if _, err := serve(link, acts, t0); err == nil {
		t.Error("served through a linked directory")
	}
}

// helperTask simulates the scheduled task: Start serves the request in the
// background, as schtasks /Run does.
func helperTask(dir string, acts map[string]Action, now time.Time, delay time.Duration) func(context.Context) error {
	return func(context.Context) error {
		go func() {
			time.Sleep(delay)
			_, _ = serve(dir, acts, now)
		}()
		return nil
	}
}

func newClient(dir string, acts map[string]Action, start func(context.Context) error) *Client {
	return &Client{Dir: dir, Actions: acts, Start: start, Poll: 5 * time.Millisecond, Now: func() time.Time { return t0 }}
}

func TestClientRoundTrip(t *testing.T) {
	var ran int32
	acts := table(&ran)
	dir := t.TempDir()
	c := newClient(dir, acts, helperTask(dir, acts, t0, 10*time.Millisecond))
	var out struct {
		Msg string `json:"msg"`
	}
	ctx := WithJobID(context.Background(), "op-7-rearm")
	if err := c.Do(ctx, "echo", map[string]string{"msg": "hello"}, &out); err != nil || out.Msg != "hello" {
		t.Fatalf("Do = %v %+v", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, ResultFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("result not cleared")
	}
	var he *HelperError
	if err := c.Do(ctx, "boom", nil, nil); !errors.As(err, &he) || he.Code != CodeFailed || !strings.Contains(err.Error(), "WUA said no") {
		t.Errorf("boom = %v", err)
	}
}

func TestClientRefusesBeforeStarting(t *testing.T) {
	var ran int32
	acts := table(&ran)
	dir := t.TempDir()
	started := false
	c := newClient(dir, acts, func(context.Context) error { started = true; return nil })
	for _, tc := range []struct {
		action string
		params any
	}{{"run_script", nil}, {"echo", map[string]string{"msg": ""}}, {"echo", map[string]any{"msg": "x", "cmd": "calc"}}} {
		var he *HelperError
		if err := c.Do(context.Background(), tc.action, tc.params, nil); !errors.As(err, &he) || he.Code != CodeRefused {
			t.Errorf("%v: err %v", tc, err)
		}
	}
	if started {
		t.Error("task started for a refused request")
	}
	if _, err := os.Stat(filepath.Join(dir, RequestFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("request written for a refused call")
	}
}

func TestClientTaskNeverRuns(t *testing.T) {
	var ran int32
	acts := table(&ran)
	dir := t.TempDir()
	c := newClient(dir, acts, func(context.Context) error { return nil })
	clock := t0
	c.Now = func() time.Time { clock = clock.Add(30 * time.Second); return clock }
	err := c.Do(context.Background(), "echo", map[string]string{"msg": "x"}, nil)
	if err == nil || !strings.Contains(err.Error(), "did not pick up") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, RequestFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("unread request left behind")
	}

	// A failing schtasks /Run removes the request too.
	c = newClient(dir, acts, func(context.Context) error { return errors.New("access denied") })
	if err := c.Do(context.Background(), "echo", map[string]string{"msg": "x"}, nil); err == nil || !strings.Contains(err.Error(), "start task") {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, RequestFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("request left after a failed start")
	}
}

func TestClientIgnoresOtherResults(t *testing.T) {
	var ran int32
	acts := table(&ran)
	dir := t.TempDir()
	c := newClient(dir, acts, func(context.Context) error {
		// Someone else's result appears first, then ours.
		other := Result{V: 1, Nonce: strings.Repeat("cd", 16), OK: true, Output: json.RawMessage(`{"msg":"forged"}`)}
		_ = writeAtomic(dir, ResultFile, other)
		go func() {
			time.Sleep(20 * time.Millisecond)
			_, _ = serve(dir, acts, t0)
		}()
		return nil
	})
	var out struct {
		Msg string `json:"msg"`
	}
	if err := c.Do(context.Background(), "echo", map[string]string{"msg": "mine"}, &out); err != nil || out.Msg != "mine" {
		t.Errorf("Do = %v %+v", err, out)
	}
}

func TestClientOneAtATime(t *testing.T) {
	var ran int32
	acts := table(&ran)
	dir := t.TempDir()
	release := make(chan struct{})
	c := newClient(dir, acts, func(context.Context) error {
		go func() {
			<-release
			_, _ = serve(dir, acts, t0)
		}()
		return nil
	})
	done := make(chan error)
	go func() { done <- c.Do(context.Background(), "echo", map[string]string{"msg": "long"}, nil) }()
	time.Sleep(20 * time.Millisecond)
	// A collector does not queue behind a running install.
	if err := c.Do(context.Background(), "echo", map[string]string{"msg": "x"}, nil); !errors.Is(err, ErrBusy) {
		t.Errorf("concurrent Do = %v, want ErrBusy", err)
	}
	// A maintenance step waits.
	waited := make(chan error)
	go func() {
		waited <- c.Do(WithWait(context.Background(), time.Minute), "echo", map[string]string{"msg": "next"}, nil)
	}()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// The second request is served by its own task run (release is closed).
	if err := <-waited; err != nil {
		t.Errorf("waiting Do = %v", err)
	}
}

func TestLocalValidatesAndRuns(t *testing.T) {
	var ran int32
	l := Local{Actions: table(&ran), Exec: func(time.Duration) ps.Executor { return &ps.Fake{} }}
	var out map[string]string
	if err := l.Do(context.Background(), "echo", map[string]string{"msg": "x"}, &out); err != nil || out["msg"] != "x" {
		t.Errorf("Do = %v %v", err, out)
	}
	if err := l.Do(context.Background(), "echo", map[string]string{"msg": ""}, nil); err == nil || ran != 1 {
		t.Errorf("invalid params ran: %v %d", err, ran)
	}
	if err := l.Do(context.Background(), "run_script", nil, nil); err == nil {
		t.Error("unknown action accepted")
	}
}

type named string

func (n named) Do(context.Context, string, any, any) error { return errors.New(string(n)) }

func TestRouterAndDetector(t *testing.T) {
	for mode, want := range map[string]string{NotNeeded: "local", Missing: "local", Present: "helper"} {
		r := Router{Mode: func() string { return mode }, Local: named("local"), Helper: named("helper")}
		if err := r.Do(context.Background(), "x", nil, nil); err.Error() != want {
			t.Errorf("%s routed to %v, want %s", mode, err, want)
		}
	}

	queries := 0
	exists := false
	clock := t0
	d := &Detector{Elevated: func() bool { return false }, TaskExists: func() bool { queries++; return exists },
		TTL: time.Minute, Now: func() time.Time { return clock }}
	if d.Mode() != Missing || d.Mode() != Missing || queries != 1 {
		t.Errorf("missing: queries %d", queries)
	}
	exists, clock = true, clock.Add(time.Minute)
	if d.Mode() != Present || queries != 2 {
		t.Errorf("present after TTL: queries %d", queries)
	}
	e := &Detector{Elevated: func() bool { return true }, TaskExists: func() bool { t.Error("task queried while elevated"); return false }}
	if e.Mode() != NotNeeded {
		t.Error("elevated is not_needed")
	}
}

func TestServiceSID(t *testing.T) {
	// Well-known: NT SERVICE\TrustedInstaller.
	if got := ServiceSID("TrustedInstaller"); got != "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464" {
		t.Errorf("TrustedInstaller = %s", got)
	}
	if ServiceSID("LatticeHost") != ServiceSID("latticehost") || !strings.HasPrefix(ServiceSID("LatticeHost"), "S-1-5-80-") {
		t.Error("service SIDs are case-insensitive S-1-5-80-…")
	}
}

func TestTaskDefinition(t *testing.T) {
	exe := `C:\Program Files\Lattice Host\lattice-host.exe`
	x := TaskXML(exe)
	var task struct {
		Triggers *struct {
			Inner string `xml:",innerxml"`
		} `xml:"Triggers"`
		Principals struct {
			Principal []struct {
				UserID   string `xml:"UserId"`
				RunLevel string `xml:"RunLevel"`
				Logon    string `xml:"LogonType"`
			} `xml:"Principal"`
		} `xml:"Principals"`
		Settings struct {
			Multiple  string `xml:"MultipleInstancesPolicy"`
			Limit     string `xml:"ExecutionTimeLimit"`
			OnDemand  bool   `xml:"AllowStartOnDemand"`
			StartLate bool   `xml:"StartWhenAvailable"`
		} `xml:"Settings"`
		Actions struct {
			Exec []struct {
				Command   string `xml:"Command"`
				Arguments string `xml:"Arguments"`
			} `xml:"Exec"`
		} `xml:"Actions"`
	}
	if err := xml.Unmarshal([]byte(x), &task); err != nil {
		t.Fatal(err)
	}
	if task.Triggers != nil || strings.Contains(x, "Trigger>") {
		t.Error("the task must have no trigger (on demand only)")
	}
	if p := task.Principals.Principal; len(p) != 1 || p[0].UserID != SystemSID || p[0].RunLevel != "HighestAvailable" {
		t.Errorf("principal = %+v", p)
	}
	s := task.Settings
	if s.Multiple != "IgnoreNew" || s.Limit != "PT4H" || !s.OnDemand || s.StartLate {
		t.Errorf("settings = %+v", s)
	}
	if a := task.Actions.Exec; len(a) != 1 || a[0].Command != exe || a[0].Arguments != "maint-helper" {
		t.Errorf("actions = %+v", a)
	}
	if !strings.Contains(TaskXML(`C:\a&b<c\x.exe`), `C:\a&amp;b&lt;c\x.exe`) {
		t.Error("exe not escaped")
	}

	sid := ServiceSID("LatticeHost")
	sd := TaskSDDL(sid)
	if sd != "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GRGX;;;"+sid+")" {
		t.Errorf("task SDDL = %s", sd)
	}
	if strings.Count(sd, sid) != 1 || strings.Contains(sd, "GW;;;"+sid) || strings.Contains(sd, "FA;;;"+sid) {
		t.Error("the service account must only read and run the task")
	}
	dd := DirSDDL(sid)
	if !strings.HasPrefix(dd, "O:BAD:PAI") || !strings.Contains(dd, "(A;;0x1200ab;;;"+sid+")") || !strings.Contains(dd, "(A;OIIO;0x1301bf;;;"+sid+")") {
		t.Errorf("dir SDDL = %s", dd)
	}
	for _, a := range []string{"LocalSystem", `.\LocalSystem`, `NT AUTHORITY\SYSTEM`, "S-1-5-18"} {
		if !IsLocalSystem(a) {
			t.Errorf("%s is LocalSystem", a)
		}
	}
	if IsLocalSystem(`NT SERVICE\LatticeHost`) || IsLocalSystem("") {
		t.Error("the virtual account is not LocalSystem")
	}
}
