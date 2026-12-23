package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aidenappl/lattice-host/agent"
	"github.com/aidenappl/lattice-host/protocol"
)

// Asset is the release asset (a contract with lattice-api /install/host).
const Asset = "lattice-host_windows_amd64.exe"

// MarkerFile is the pending-update marker in the agent dir.
const MarkerFile = "update-pending.json"

// Sender is the live socket.
type Sender interface {
	Send(protocol.Envelope) error
}

// Updater runs host_update and the startup half of it.
type Updater struct {
	ExePath string // the running binary
	Dir     string // agent dir (marker)
	Version string // running version
	BaseURL string // https://github.com/aidenappl/lattice-host/releases/download
	HTTP    *http.Client

	// IsService reports whether the SCM runs us; RestartArmed whether the
	// service restarts on failure (recovery actions). Both must hold, or
	// nothing would start the new binary.
	IsService    func() bool
	RestartArmed func() error
	// Busy reports another write job in flight (an update would kill it).
	Busy func() bool
	// RunVersion runs "<path> version"; Exit ends the process so the SCM
	// restarts it (abruptly: the SCM must see a failure).
	RunVersion func(ctx context.Context, path string) (string, error)
	Exit       func()
	Logf       func(string, ...any)
	// Settle is the pause before Exit so the restarting report leaves.
	Settle time.Duration

	mu       sync.Mutex
	watch    *time.Timer
	resume   Action
	marker   Marker
	resumeMu sync.Mutex
}

// New fills the production defaults.
func New(exe, dir, version string) *Updater {
	return &Updater{
		ExePath: exe, Dir: dir, Version: version,
		BaseURL: "https://github.com/aidenappl/lattice-host/releases/download",
		HTTP:    &http.Client{Timeout: 10 * time.Minute},
		RunVersion: func(ctx context.Context, path string) (string, error) {
			b, err := exec.CommandContext(ctx, path, "version").Output()
			return strings.TrimSpace(string(b)), err
		},
		Exit:   func() { os.Exit(3) },
		Logf:   func(string, ...any) {},
		Settle: 2 * time.Second,
	}
}

func (u *Updater) oldPath() string    { return u.ExePath + ".old" }
func (u *Updater) newPath() string    { return strings.TrimSuffix(u.ExePath, ".exe") + ".new.exe" }
func (u *Updater) failedPath() string { return u.ExePath + ".failed" }
func (u *Updater) markerPath() string { return filepath.Join(u.Dir, MarkerFile) }

type jobErr struct{ code, step, msg string }

func (e *jobErr) Error() string { return e.msg }

func fail(code, step, format string, a ...any) error {
	return &jobErr{code: code, step: step, msg: fmt.Sprintf(format, a...)}
}

// Errors in host_job_status.error for host_update.
const (
	ErrDowngrade         = "downgrade_refused"
	ErrNotService        = "not_a_service"
	ErrNoRestart         = "restart_not_armed"
	ErrNotWritable       = "install_dir_not_writable"
	ErrDownload          = "download_failed"
	ErrChecksum          = "checksum_mismatch"
	ErrVersionMismatch   = "version_mismatch"
	ErrSwap              = "swap_failed"
	ErrRolledBack        = "update_rolled_back"
	ErrUpdateInterrupted = "update_interrupted"
)

// Handle is the agent Writer for host_update.
func (u *Updater) Handle(ctx context.Context, kind string, payload json.RawMessage, report func(protocol.JobStatus)) {
	var req protocol.HostUpdate
	_ = json.Unmarshal(payload, &req)
	send := func(step, status string, detail map[string]any, err error) {
		s := protocol.JobStatus{JobID: req.JobID, Kind: kind, Step: step, Status: status, Detail: map[string]any{"version": req.Version, "from_version": u.Version}}
		for k, v := range detail {
			s.Detail[k] = v
		}
		if err != nil {
			s.Error = protocol.ErrStepFailed
			var je *jobErr
			if errors.As(err, &je) {
				s.Error, s.Step = je.code, je.step
			}
			s.Detail["message"] = err.Error()
		}
		report(s)
	}
	if !u.mu.TryLock() {
		send("", protocol.JobFailed, nil, fail(protocol.ErrBusy, "", "an update is already running"))
		return
	}
	defer u.mu.Unlock()
	restart, err := u.prepare(ctx, req, func(step string) { send(step, protocol.JobRunning, nil, nil) })
	if err != nil {
		send("", protocol.JobFailed, nil, err)
		return
	}
	if !restart {
		send("", protocol.JobSucceeded, map[string]any{"noop": true}, nil)
		return
	}
	// The final status comes from the new process once it is connected.
	send(protocol.StepRestarting, protocol.JobRunning, nil, nil)
	time.Sleep(u.Settle)
	u.Exit()
}

// prepare runs everything up to the restart; restart is false for a no-op.
// Until the swap nothing touches the running binary.
func (u *Updater) prepare(ctx context.Context, req protocol.HostUpdate, progress func(string)) (bool, error) {
	if !ValidVersion(req.Version) {
		return false, fail(protocol.ErrBadRequest, "", "version %q is not vX.Y.Z", req.Version)
	}
	switch Decide(u.Version, req.Version, req.AllowDowngrade) {
	case PlanNoop:
		return false, nil
	case PlanRefuseDowngrade:
		return false, fail(ErrDowngrade, "", "%s is older than the running %s (allow_downgrade not set)", req.Version, u.Version)
	}
	if u.Busy != nil && u.Busy() {
		return false, fail(protocol.ErrBusy, "", "another write command is running")
	}
	if u.IsService == nil || !u.IsService() {
		return false, fail(ErrNotService, "", "lattice-host is not running as the LatticeHost service; nothing would restart it")
	}
	if u.RestartArmed != nil {
		if err := u.RestartArmed(); err != nil {
			return false, fail(ErrNoRestart, "", "the service does not restart on failure: %v (run lattice-host service install again)", err)
		}
	}
	dir := filepath.Dir(u.ExePath)
	probe := filepath.Join(dir, ".lattice-update-probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		return false, fail(ErrNotWritable, "", "%s is not writable by the service account: %v", dir, err)
	}
	_ = os.Remove(probe)

	progress(protocol.StepDownloading)
	staged := u.newPath()
	defer os.Remove(staged) // after a swap it no longer exists
	if err := Fetch(ctx, u.HTTP, u.BaseURL, req.Version, staged); err != nil {
		var fe *FetchError
		if errors.As(err, &fe) {
			step := protocol.StepDownloading
			if fe.Code == ErrChecksum {
				step = protocol.StepVerifying
			}
			return false, fail(fe.Code, step, "%s", fe.Msg)
		}
		return false, fail(ErrDownload, protocol.StepDownloading, "%v", err)
	}

	progress(protocol.StepVerifying)
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	v, err := u.RunVersion(vctx, staged)
	cancel()
	if err != nil || v != req.Version {
		return false, fail(ErrVersionMismatch, protocol.StepVerifying, "the new binary reports %q (%v), want %s", v, err, req.Version)
	}

	progress(protocol.StepSwapping)
	ids := agent.EnvelopeIDs(ctx)
	m := Marker{JobID: req.JobID, CommandID: ids.CommandID, RequestID: ids.RequestID, TraceID: ids.TraceID,
		From: u.Version, To: req.Version, SwappedAt: time.Now().UTC(), State: StatePending}
	if err := u.saveMarker(m); err != nil {
		return false, fail(ErrSwap, protocol.StepSwapping, "write marker: %v", err)
	}
	if err := swap(u.ExePath, staged, u.oldPath()); err != nil {
		_ = os.Remove(u.markerPath())
		return false, fail(ErrSwap, protocol.StepSwapping, "%v", err)
	}
	return true, nil
}

// swap renames the running exe to old (Windows allows renaming a running
// image) and moves staged into its place, undoing the first rename if the
// second fails.
func swap(exe, staged, old string) error {
	if err := os.Remove(old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", filepath.Base(old), err)
	}
	if err := os.Rename(exe, old); err != nil {
		return fmt.Errorf("rename the running binary: %w", err)
	}
	if err := os.Rename(staged, exe); err != nil {
		if rerr := os.Rename(old, exe); rerr != nil {
			return fmt.Errorf("move the new binary in: %v; restoring the old one ALSO failed: %v", err, rerr)
		}
		return fmt.Errorf("move the new binary in: %w", err)
	}
	return nil
}

// rollback puts old back at exe; the failed binary is kept as .failed.
func rollback(exe, old, failed string) error {
	if _, err := os.Stat(old); err != nil {
		return fmt.Errorf("no previous binary to restore: %w", err)
	}
	if err := os.Remove(failed); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(exe, failed); err != nil {
		return err
	}
	if err := os.Rename(old, exe); err != nil {
		_ = os.Rename(failed, exe)
		return err
	}
	return nil
}

// FetchError is a failed Fetch; Code is ErrDownload, ErrChecksum or
// ErrNotWritable.
type FetchError struct{ Code, Msg string }

func (e *FetchError) Error() string { return e.Msg }

// Fetch downloads release version's Asset from baseURL into dest and checks
// it against the release's own .sha256 asset. On any error dest is removed.
// It never trusts a hash from anywhere else.
func Fetch(ctx context.Context, hc *http.Client, baseURL, version, dest string) error {
	if !ValidVersion(version) {
		return &FetchError{Code: protocol.ErrBadRequest, Msg: fmt.Sprintf("version %q is not vX.Y.Z", version)}
	}
	base := strings.TrimRight(baseURL, "/") + "/" + version + "/" + Asset
	sumText, err := get(ctx, hc, base+".sha256", 1<<10, nil)
	if err != nil {
		return &FetchError{Code: ErrDownload, Msg: fmt.Sprintf("%s.sha256: %v", Asset, err)}
	}
	want := strings.ToLower(strings.Fields(string(sumText) + " ")[0])
	if len(want) != 64 {
		return &FetchError{Code: ErrDownload, Msg: Asset + ".sha256 is not a SHA-256"}
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return &FetchError{Code: ErrNotWritable, Msg: err.Error()}
	}
	h := sha256.New()
	_, err = get(ctx, hc, base, 200<<20, io.MultiWriter(f, h))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dest)
		return &FetchError{Code: ErrDownload, Msg: fmt.Sprintf("%s: %v", Asset, err)}
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		os.Remove(dest)
		return &FetchError{Code: ErrChecksum, Msg: fmt.Sprintf("sha256 %s, release says %s", got, want)}
	}
	return nil
}

func get(ctx context.Context, hc *http.Client, url string, limit int64, w io.Writer) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body := io.LimitReader(resp.Body, limit+1)
	if w == nil {
		b, err := io.ReadAll(body)
		if int64(len(b)) > limit {
			return nil, errors.New("too large")
		}
		return b, err
	}
	n, err := io.Copy(w, body)
	if err == nil && n > limit {
		err = errors.New("too large")
	}
	return nil, err
}

func (u *Updater) saveMarker(m Marker) error {
	b, _ := json.MarshalIndent(m, "", "  ")
	tmp := u.markerPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, u.markerPath())
}

func (u *Updater) loadMarker() (*Marker, error) {
	b, err := os.ReadFile(u.markerPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m Marker
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// Startup runs first thing in `lattice-host run`, before the agent: it
// counts this start against a pending update, rolls back when the new
// binary has crashed twice or missed its deadline, or arms the deadline.
func (u *Updater) Startup(now time.Time) {
	m, err := u.loadMarker()
	if err != nil {
		u.Logf("update marker: %v (ignored)", err)
		_ = os.Remove(u.markerPath())
		return
	}
	act, next, reason := OnStart(m, u.Version, now)
	u.resumeMu.Lock()
	u.resume, u.marker = act, next
	u.resumeMu.Unlock()
	switch act {
	case ActNone:
	case ActClear:
		_ = os.Remove(u.markerPath())
	case ActRollback:
		u.rollbackAndExit(next, reason)
	case ActWatch:
		if err := u.saveMarker(next); err != nil {
			u.Logf("update marker: %v", err)
		}
		u.Logf("update to %s: start %d, waiting for connected until %s", next.To, next.Starts, next.SwappedAt.Add(Deadline).Format(time.RFC3339))
		u.watch = time.AfterFunc(time.Until(next.SwappedAt.Add(Deadline)), func() {
			u.resumeMu.Lock()
			pending := u.resume == ActWatch
			u.resumeMu.Unlock()
			if pending {
				u.rollbackAndExit(next, fmt.Sprintf("%s did not connect within %s", next.To, Deadline))
			}
		})
	default:
		u.Logf("update marker: %s → %s %s, reporting on connect", next.From, next.To, next.State)
	}
}

func (u *Updater) rollbackAndExit(m Marker, reason string) {
	u.Logf("update to %s failed: %s; rolling back to %s", m.To, reason, m.From)
	if err := rollback(u.ExePath, u.oldPath(), u.failedPath()); err != nil {
		u.Logf("rollback failed: %v; staying on %s", err, m.To)
		return
	}
	m.State, m.Reason = StateRolledBack, reason
	if err := u.saveMarker(m); err != nil {
		u.Logf("update marker: %v", err)
	}
	u.Exit()
}

// OnConnected runs when the API says `connected` (after registration): it
// reports the outcome of a pending update and drops the marker.
func (u *Updater) OnConnected(s Sender) {
	u.resumeMu.Lock()
	act, m := u.resume, u.marker
	if act == ActWatch || act == ActReportRolledBack || act == ActReportInterrupted {
		u.resume = ActNone
	}
	u.resumeMu.Unlock()
	st := protocol.JobStatus{JobID: m.JobID, Kind: protocol.MsgHostUpdate, Detail: map[string]any{"version": u.Version, "from_version": m.From, "to_version": m.To}}
	switch act {
	case ActWatch:
		st.Status, st.Step = protocol.JobSucceeded, protocol.StepRestarting
		st.Detail["starts"] = m.Starts
	case ActReportRolledBack:
		st.Status, st.Error = protocol.JobFailed, ErrRolledBack
		st.Detail["message"] = m.Reason
	case ActReportInterrupted:
		st.Status, st.Error = protocol.JobFailed, ErrUpdateInterrupted
		st.Detail["message"] = "the swap did not complete; still on " + m.From
	default:
		return
	}
	err := s.Send(protocol.Envelope{Type: protocol.MsgHostJobStatus, CommandID: m.CommandID, RequestID: m.RequestID, TraceID: m.TraceID, Status: st.Status, Payload: st})
	if err != nil {
		u.Logf("report update: %v", err)
		u.resumeMu.Lock()
		u.resume = act // try again on the next connect
		u.resumeMu.Unlock()
		return
	}
	if act == ActWatch && u.watch != nil {
		u.watch.Stop()
	}
	_ = os.Remove(u.markerPath())
}
