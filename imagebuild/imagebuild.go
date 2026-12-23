// Package imagebuild is image_build (module images.build, APL-928): it runs
// the golden-image build (images/ubuntu-2404/build.ps1, embedded in the
// binary) on this host and streams its progress as host_job_status, so the
// monthly rebuild is a Lattice command instead of an agent-ssh session.
package imagebuild

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aidenappl/lattice-host/console"
	"github.com/aidenappl/lattice-host/images"
	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
)

// Images this agent can build, and how often progress is reported.
const (
	Image         = "ubuntu-2404"
	ProgressEvery = 15 * time.Second
	// VMTimeoutMinutes is build.ps1's -TimeoutMinutes (the build VM); the
	// whole script gets Timeout.
	VMTimeoutMinutes = 40
	Timeout          = 60 * time.Minute
	consoleLines     = 40
)

var reRunnerRef = regexp.MustCompile(`^(latest|v\d+\.\d+\.\d+)$`)

// Builder runs image_build.
type Builder struct {
	Run ps.FileRunner
	PS  ps.Executor // asks Hyper-V for VirtualHardDiskPath (default build dir)
	// Exe is lattice-host.exe (build.ps1 calls its image subcommands).
	Exe string
	// BuildDir is host.yaml build_dir; AgentDir the fallback's parent.
	BuildDir string
	AgentDir string
	// Lock is the maintenance lock shared with winops.
	Lock *sync.Mutex
	// Refresh asks for a capacity collection (the new image shows up).
	Refresh func()
	Now     func() time.Time
	Every   time.Duration
}

// Handle is the agent Writer for image_build.
func (b *Builder) Handle(ctx context.Context, kind string, payload json.RawMessage, report func(protocol.JobStatus)) {
	var req protocol.ImageBuild
	err := json.Unmarshal(payload, &req)
	send := func(status, code string, detail map[string]any) {
		s := protocol.JobStatus{JobID: req.JobID, Kind: kind, Step: protocol.StepBuild, Status: status, Error: code, Detail: map[string]any{"image": req.Image}}
		for k, v := range detail {
			s.Detail[k] = v
		}
		report(s)
	}
	if req.RunnerRef == "" {
		req.RunnerRef = "latest"
	}
	switch {
	case err != nil:
		send(protocol.JobFailed, protocol.ErrBadRequest, map[string]any{"message": err.Error()})
		return
	case req.Image != Image:
		send(protocol.JobFailed, protocol.ErrBadRequest, map[string]any{"message": fmt.Sprintf("unknown image %q (this agent builds %s)", req.Image, Image)})
		return
	case !reRunnerRef.MatchString(req.RunnerRef):
		send(protocol.JobFailed, protocol.ErrBadRequest, map[string]any{"message": "runner_ref must be latest or vX.Y.Z"})
		return
	}
	if !b.Lock.TryLock() {
		send(protocol.JobFailed, protocol.ErrBusy, map[string]any{"message": "another image build or maintenance command is running"})
		return
	}
	defer b.Lock.Unlock()

	now := b.Now
	if now == nil {
		now = time.Now
	}
	every := b.Every
	if every == 0 {
		every = ProgressEvery
	}
	started := now()
	dir := b.buildDir(ctx)
	src, err := Extract(dir)
	if err != nil {
		send(protocol.JobFailed, protocol.ErrImageBuildFailed, map[string]any{"message": "extract build files: " + err.Error(), "build_dir": dir})
		return
	}
	defer os.RemoveAll(src)
	send(protocol.JobRunning, "", map[string]any{"build_dir": dir, "runner_ref": req.RunnerRef, "line": "starting"})

	var out []string // every line, for the failure report
	th := &Throttle{Every: every}
	version := ""
	args := []string{"-WorkDir", dir, "-RunnerRef", req.RunnerRef, "-LatticeHost", b.Exe, "-TimeoutMinutes", strconv.Itoa(VMTimeoutMinutes)}
	err = b.Run.RunFile(ctx, filepath.Join(src, "build.ps1"), args, func(line string) {
		out = append(out, line)
		if len(out) > 400 {
			out = out[len(out)-200:]
		}
		p, ok := ParseProgress(line)
		if !ok {
			return
		}
		if v := doneVersion(p.Line); v != "" {
			version = v
		}
		if th.Allow(now()) {
			d := map[string]any{"line": console.Redact(p.Line)}
			if p.Minutes > 0 {
				d["minutes"], d["state"] = p.Minutes, p.State
			}
			send(protocol.JobRunning, "", d)
		}
	})
	took := int(now().Sub(started).Minutes())
	if err != nil {
		send(protocol.JobFailed, protocol.ErrImageBuildFailed, map[string]any{"message": console.Redact(err.Error()),
			"console": FailureConsole(out), "build_dir": dir, "minutes": took})
		return
	}
	send(protocol.JobSucceeded, "", map[string]any{"version": version, "build_dir": dir, "runner_ref": req.RunnerRef, "minutes": took})
	if b.Refresh != nil {
		b.Refresh()
	}
}

// buildDir: host.yaml build_dir, else beside the host's VirtualHardDiskPath
// (the disk Hyper-V already uses, e.g. D:), else <agent dir>\build.
func (b *Builder) buildDir(ctx context.Context) string {
	if b.BuildDir != "" {
		return b.BuildDir
	}
	if b.PS != nil {
		var paths struct {
			VHDPath string `json:"vhd_path"`
		}
		if err := b.PS.JSON(ctx, "vm_host_paths", scriptHostPaths, &paths); err == nil {
			if parent := winParent(paths.VHDPath); parent != "" {
				return parent + `\lattice-build`
			}
		}
	}
	return filepath.Join(b.AgentDir, "build")
}

const scriptHostPaths = `
$h = Get-VMHost
[pscustomobject]@{ vhd_path = $h.VirtualHardDiskPath } | ConvertTo-Json -Compress
`

// winParent is the parent of a Windows path ("D:\Hyper-V\Virtual Hard
// Disks" → "D:\Hyper-V"; "D:\VMs" → "D:"); "" when there is none.
func winParent(p string) string {
	p = strings.TrimRight(strings.ReplaceAll(p, "/", `\`), `\`)
	i := strings.LastIndex(p, `\`)
	if i <= 0 {
		return ""
	}
	return p[:i]
}

// Extract writes the embedded build files into a fresh src-* directory
// under dir, keeping their layout (build.ps1 reads $PSScriptRoot\scripts
// and $PSScriptRoot\build).
func Extract(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	src, err := os.MkdirTemp(dir, "src-")
	if err != nil {
		return "", err
	}
	err = fs.WalkDir(images.Build, images.BuildRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := images.Build.ReadFile(p)
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(p, images.BuildRoot+"/")
		dst := filepath.Join(src, filepath.FromSlash(path.Clean(rel)))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return err
		}
		return os.WriteFile(dst, b, 0o640)
	})
	if err != nil {
		_ = os.RemoveAll(src)
		return "", err
	}
	return src, nil
}

// Progress is one line build.ps1 printed through Say ("[HH:mm:ss] msg");
// the per-minute lines also carry minutes and the VM state.
type Progress struct {
	Minutes int
	State   string
	Line    string
}

var (
	reSay    = regexp.MustCompile(`^\[\d\d:\d\d:\d\d\] (.*)$`)
	reMinute = regexp.MustCompile(`^\s*(\d+) min\s+(\S+)\s+(.*)$`)
	reDone   = regexp.MustCompile(`^done: \S+ (\S+) registered`)
)

// ParseProgress reads a Say line; ok is false for anything else (native
// command output, the failure dump).
func ParseProgress(line string) (Progress, bool) {
	m := reSay.FindStringSubmatch(strings.TrimSpace(line))
	if m == nil {
		return Progress{}, false
	}
	if mm := reMinute.FindStringSubmatch(m[1]); mm != nil {
		n, _ := strconv.Atoi(mm[1])
		return Progress{Minutes: n, State: mm[2], Line: strings.TrimSpace(mm[3])}, true
	}
	return Progress{Line: m[1]}, true
}

func doneVersion(line string) string {
	if m := reDone.FindStringSubmatch(line); m != nil {
		return m[1]
	}
	return ""
}

// Throttle lets one progress report through per Every.
type Throttle struct {
	Every time.Duration
	last  time.Time
}

// Allow reports whether a report at now may go out (and counts it).
func (t *Throttle) Allow(now time.Time) bool {
	if !t.last.IsZero() && now.Sub(t.last) < t.Every {
		return false
	}
	t.last = now
	return true
}

// FailureConsole is what a failed build reports: the build-VM console lines
// build.ps1 dumps after "last 40 console lines:", or else the last 40 lines
// of its output, redacted.
func FailureConsole(out []string) []string {
	start := len(out) - consoleLines
	for i := len(out) - 1; i >= 0; i-- {
		if strings.Contains(out[i], "last 40 console lines:") {
			start = i + 1
			break
		}
	}
	start = max(start, 0)
	var lines []string
	for _, l := range out[start:] {
		if p, ok := ParseProgress(l); ok && strings.HasPrefix(p.Line, "console log kept at") {
			continue
		}
		lines = append(lines, console.Redact(l))
	}
	if len(lines) > consoleLines {
		lines = lines[len(lines)-consoleLines:]
	}
	return lines
}
