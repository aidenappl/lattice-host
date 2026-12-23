package imagebuild

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
	"github.com/aidenappl/lattice-host/winops"
)

func TestThrottle(t *testing.T) {
	th := &Throttle{Every: 15 * time.Second}
	t0 := time.Unix(1000, 0)
	var got []int
	for _, s := range []int{0, 5, 14, 15, 16, 29, 31, 60} {
		if th.Allow(t0.Add(time.Duration(s) * time.Second)) {
			got = append(got, s)
		}
	}
	if want := []int{0, 15, 31, 60}; !equal(got, want) {
		t.Errorf("allowed %v, want %v", got, want)
	}
}

func equal(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestParseProgress(t *testing.T) {
	p, ok := ParseProgress("[10:04:05]  7 min  Running  [  OK  ] Started cloud-final.service")
	if !ok || p.Minutes != 7 || p.State != "Running" || p.Line != "[  OK  ] Started cloud-final.service" {
		t.Errorf("minute line: %+v %v", p, ok)
	}
	if p, ok := ParseProgress("[10:00:01] cloud image ok (sha256 8b30889c4dd7)"); !ok || p.Minutes != 0 || p.Line != "cloud image ok (sha256 8b30889c4dd7)" {
		t.Errorf("say line: %+v", p)
	}
	for _, l := range []string{"  copying 40%", `{"name": "ubuntu-2404"}`, ""} {
		if _, ok := ParseProgress(l); ok {
			t.Errorf("%q parsed as progress", l)
		}
	}
	if doneVersion("done: ubuntu-2404 2026.12.23 registered; console log at D:\\x") != "2026.12.23" {
		t.Error("done version")
	}
}

func TestFailureConsole(t *testing.T) {
	out := []string{"[10:00:00] started", "[10:40:00] timed out after 40 min", "[10:40:03] build FAILED; last 40 console lines:"}
	for i := 0; i < 45; i++ {
		out = append(out, "console line")
	}
	out = append(out, "runner: WORKER_TOKEN=lwt_abcdefabcdefabcdef", "[10:40:04] console log kept at D:\\b\\log")
	got := FailureConsole(out)
	if len(got) != 40 || strings.Contains(strings.Join(got, "\n"), "abcdefabcdef") || strings.Contains(got[39], "kept at") {
		t.Errorf("console = %q", got)
	}
	// No dump (the script failed before the VM): the last lines of output.
	got = FailureConsole([]string{"a", "Invoke-WebRequest : 404"})
	if len(got) != 2 || got[1] != "Invoke-WebRequest : 404" {
		t.Errorf("no dump: %q", got)
	}
}

// fakeRun plays lines with a fake clock (each line 5 s later).
type fakeRun struct {
	lines []string
	err   error
	clock *time.Time
	block chan struct{}
	path  string
	args  []string
}

func (f *fakeRun) RunFile(_ context.Context, path string, args []string, onLine func(string)) error {
	f.path, f.args = path, args
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "scripts", "provision.sh")); err != nil {
		return errors.New("scripts not extracted beside build.ps1")
	}
	if f.block != nil {
		<-f.block
	}
	for _, l := range f.lines {
		*f.clock = f.clock.Add(5 * time.Second)
		onLine(l)
	}
	return f.err
}

func newBuilder(t *testing.T, run *fakeRun) (*Builder, *[]protocol.JobStatus, *int) {
	clock := time.Unix(1000, 0)
	run.clock = &clock
	refreshed := 0
	b := &Builder{Run: run, Exe: `C:\Program Files\Lattice Host\lattice-host.exe`, BuildDir: t.TempDir(), Lock: &sync.Mutex{},
		Refresh: func() { refreshed++ }, Now: func() time.Time { return *run.clock }}
	return b, &[]protocol.JobStatus{}, &refreshed
}

func (b *Builder) run(reports *[]protocol.JobStatus, payload string) protocol.JobStatus {
	b.Handle(context.Background(), protocol.MsgImageBuild, json.RawMessage(payload), func(s protocol.JobStatus) { *reports = append(*reports, s) })
	return (*reports)[len(*reports)-1]
}

func TestBuildSucceeds(t *testing.T) {
	var lines []string
	for i := 1; i <= 12; i++ { // a minute line every 5 s of fake time
		lines = append(lines, "[10:00:00] "+strconv.Itoa(i)+" min  Running  boot "+strconv.Itoa(i))
		lines = append(lines, "  native output, not progress")
	}
	lines = append(lines, "[10:30:00] done: ubuntu-2404 2026.12.23 registered; console log at D:\\b\\x.log")
	run := &fakeRun{lines: lines}
	b, reports, refreshed := newBuilder(t, run)
	st := b.run(reports, `{"job_id":"b1","image":"ubuntu-2404"}`)
	if st.Status != protocol.JobSucceeded || st.Detail["version"] != "2026.12.23" || st.Detail["runner_ref"] != "latest" || *refreshed != 1 {
		t.Fatalf("final %+v refreshed %d", st, *refreshed)
	}
	running := (*reports)[:len(*reports)-1]
	// 12 minute lines over 120 s of fake time (10 s apart): at most one per 15 s.
	if n := len(running); n < 5 || n > 10 {
		t.Errorf("%d running reports", n)
	}
	for _, r := range running[1:] {
		if r.Detail["minutes"] == nil && !strings.HasPrefix(r.Detail["line"].(string), "done:") {
			t.Errorf("progress without minutes: %+v", r.Detail)
		}
	}
	if strings.Join(run.args, " ") != `-WorkDir `+b.BuildDir+` -RunnerRef latest -LatticeHost C:\Program Files\Lattice Host\lattice-host.exe -TimeoutMinutes 40` {
		t.Errorf("args %q", run.args)
	}
	if _, err := os.Stat(filepath.Dir(run.path)); !os.IsNotExist(err) {
		t.Error("extracted files left behind")
	}
}

func itoa(i int) string {
	return strings.TrimSpace(strings.Repeat(" ", 0) + string(rune('0'+i/10)) + string(rune('0'+i%10)))
}

func TestBuildFails(t *testing.T) {
	run := &fakeRun{lines: []string{"[10:40:03] build FAILED; last 40 console lines:", "cloud-init: token=supersecretvalue", "LATTICE_BUILD_FAILED provision"},
		err: errors.New("build.ps1 exited 1")}
	b, reports, refreshed := newBuilder(t, run)
	st := b.run(reports, `{"job_id":"b1","image":"ubuntu-2404","runner_ref":"v0.4.1"}`)
	con, _ := st.Detail["console"].([]string)
	if st.Status != protocol.JobFailed || st.Error != protocol.ErrImageBuildFailed || len(con) != 2 || strings.Contains(con[0], "supersecret") || *refreshed != 0 {
		t.Errorf("final %+v", st)
	}
}

func TestRefusals(t *testing.T) {
	b, reports, _ := newBuilder(t, &fakeRun{})
	for payload, code := range map[string]string{
		`{"job_id":"j","image":"windows-2022"}`:                    protocol.ErrBadRequest,
		`{"job_id":"j","image":"ubuntu-2404","runner_ref":"main"}`: protocol.ErrBadRequest,
		`not json`: protocol.ErrBadRequest,
	} {
		if st := b.run(reports, payload); st.Status != protocol.JobFailed || st.Error != code {
			t.Errorf("%s: %+v", payload, st)
		}
	}
}

// image_build and the Windows maintenance commands share one lock.
func TestMaintenanceLockIsShared(t *testing.T) {
	wo := winops.New(&ps.Fake{})
	run := &fakeRun{block: make(chan struct{})}
	b, reports, _ := newBuilder(t, run)
	b.Lock = wo.Lock

	wo.Lock.Lock()
	if st := b.run(reports, `{"job_id":"j","image":"ubuntu-2404"}`); st.Error != protocol.ErrBusy {
		t.Errorf("build during maintenance: %+v", st)
	}
	wo.Lock.Unlock()

	done := make(chan struct{})
	go func() {
		b.Handle(context.Background(), protocol.MsgImageBuild, json.RawMessage(`{"job_id":"j","image":"ubuntu-2404"}`), func(protocol.JobStatus) {})
		close(done)
	}()
	for wo.Lock.TryLock() { // wait until the build holds it
		wo.Lock.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	var st protocol.JobStatus
	wo.Handle(context.Background(), protocol.MsgHostReboot, json.RawMessage(`{"job_id":"r"}`), func(s protocol.JobStatus) { st = s })
	if st.Error != protocol.ErrBusy {
		t.Errorf("reboot during a build: %+v", st)
	}
	close(run.block)
	<-done
}

func TestBuildDirDefault(t *testing.T) {
	if got := winParent(`D:\Hyper-V\Virtual Hard Disks\`); got != `D:\Hyper-V` {
		t.Errorf("winParent = %q", got)
	}
	if winParent(`D:\`) != "" || winParent("") != "" {
		t.Error("no parent expected")
	}
	b := &Builder{PS: &ps.Fake{Outputs: map[string]string{"vm_host_paths": `{"vhd_path":"D:\\Hyper-V\\Virtual Hard Disks"}`}}, AgentDir: "/agent"}
	if got := b.buildDir(context.Background()); got != `D:\Hyper-V\lattice-build` {
		t.Errorf("from Hyper-V: %q", got)
	}
	b.PS = &ps.Fake{Errors: map[string]error{"vm_host_paths": errors.New("no hyper-v")}}
	if got := b.buildDir(context.Background()); got != filepath.Join("/agent", "build") {
		t.Errorf("fallback: %q", got)
	}
	b.BuildDir = `E:\b`
	if b.buildDir(context.Background()) != `E:\b` {
		t.Error("host.yaml build_dir ignored")
	}
}

func TestExtractLayout(t *testing.T) {
	src, err := Extract(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"build.ps1", "build/user-data.tmpl", "scripts/provision.sh", "scripts/cleanup.sh"} {
		if _, err := os.Stat(filepath.Join(src, f)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}
