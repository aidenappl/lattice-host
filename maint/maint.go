// Package maint is the SYSTEM maintenance helper (APL-931). The agent runs
// as the non-admin virtual account NT SERVICE\LatticeHost, but installing
// Windows updates, rearming the licence, scheduling a reboot and even
// searching Windows Update need an administrator. Instead of making the
// agent an admin, `service install` registers a scheduled task
// (LatticeHostMaint: principal SYSTEM, no trigger) that the service account
// may run but not change. The task runs `lattice-host maint-helper`, which
// reads ONE request file, executes ONE fixed action, writes a result file
// and exits.
//
// The request names an action from a fixed table (winops.HelperActions);
// the helper never runs a path, command or script taken from the request:
// each action validates its parameters strictly and runs the agent's own
// embedded PowerShell.
package maint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
)

// TaskName is the scheduled task the agent starts.
const TaskName = "LatticeHostMaint"

// Files in Dir(agentDir).
const (
	RequestFile = "request.json"
	ResultFile  = "result.json"
	// MaxRequestBytes bounds what the helper reads.
	MaxRequestBytes = 64 << 10
	// MaxAge is how old a request may be when the helper reads it.
	MaxAge = 2 * time.Minute
	// version of the request/result format.
	version = 1
)

// Capability values, reported as host_capacity.maint_helper.
const (
	// NotNeeded: the agent is elevated (LocalSystem on a domain controller)
	// and runs maintenance in-process.
	NotNeeded = protocol.MaintHelperNotNeeded
	// Present: not elevated, and the LatticeHostMaint task is registered and
	// runnable by the service account.
	Present = protocol.MaintHelperPresent
	// Missing: not elevated and no runnable task; windows.* commands are
	// refused with maint_helper_missing.
	Missing = protocol.MaintHelperMissing
)

// Dir is the request/result directory under the agent dir
// (C:\ProgramData\Lattice\maint).
func Dir(agentDir string) string { return filepath.Join(agentDir, "maint") }

// Request is what the agent writes for the helper.
type Request struct {
	V         int             `json:"v"`
	JobID     string          `json:"job_id"`
	Nonce     string          `json:"nonce"`
	Action    string          `json:"action"`
	Params    json.RawMessage `json:"params,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
}

// Result is what the helper writes back. Output is the action's JSON
// document (what the PowerShell script printed) when OK.
type Result struct {
	V          int             `json:"v"`
	JobID      string          `json:"job_id"`
	Nonce      string          `json:"nonce"`
	Action     string          `json:"action"`
	OK         bool            `json:"ok"`
	Code       string          `json:"code,omitempty"`
	Error      string          `json:"error,omitempty"`
	Output     json.RawMessage `json:"output,omitempty"`
	StartedAt  time.Time       `json:"started_at"`
	FinishedAt time.Time       `json:"finished_at"`
}

// Result codes.
const (
	CodeRefused = "refused"     // the request failed validation
	CodeFailed  = "step_failed" // the action ran and failed
)

// Action is one entry of the helper's fixed table.
type Action struct {
	// Validate checks the raw params strictly (unknown fields refused) and
	// returns the normalised value Run receives.
	Validate func(raw json.RawMessage) (any, error)
	// Run executes the action with the agent's own scripts.
	Run func(ctx context.Context, exec ps.Executor, params any) (json.RawMessage, error)
	// Timeout bounds Run in the helper; the agent waits a little longer.
	Timeout time.Duration
}

var (
	reNonce = regexp.MustCompile(`^[0-9a-f]{32}$`)
	reJobID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
)

// RefusedError is a request the helper would not run.
type RefusedError struct{ Reason string }

func (e *RefusedError) Error() string { return "refused: " + e.Reason }

func refuse(format string, a ...any) error {
	return &RefusedError{Reason: fmt.Sprintf(format, a...)}
}

// Check validates a request against the action table at time now and
// returns the action and its normalised params.
func Check(req Request, actions map[string]Action, now time.Time) (Action, any, error) {
	if req.V != version {
		return Action{}, nil, refuse("unsupported request version %d", req.V)
	}
	if !reNonce.MatchString(req.Nonce) {
		return Action{}, nil, refuse("bad nonce")
	}
	if !reJobID.MatchString(req.JobID) {
		return Action{}, nil, refuse("bad job_id")
	}
	act, ok := actions[req.Action]
	if !ok {
		return Action{}, nil, refuse("action %q is not allowed", req.Action)
	}
	if req.CreatedAt.IsZero() {
		return Action{}, nil, refuse("created_at is missing")
	}
	if age := now.Sub(req.CreatedAt); age > MaxAge {
		return Action{}, nil, refuse("stale request (%s old, max %s)", age.Round(time.Second), MaxAge)
	} else if age < -30*time.Second {
		return Action{}, nil, refuse("created_at is in the future")
	}
	p, err := act.Validate(req.Params)
	if err != nil {
		return Action{}, nil, refuse("%s: %v", req.Action, err)
	}
	return act, p, nil
}

// Strict decodes params into out, refusing unknown fields and trailing
// data. Empty params decode as {}.
func Strict(raw json.RawMessage, out any) error {
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage(`{}`)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}

// Serve is `lattice-host maint-helper`: read the request, delete it, run
// the action, write the result atomically, and return the result (for the
// helper's log). The error is set only when no result could be written (no
// request, an unsafe directory). guard (VerifyHelper) runs after the request
// is consumed and before anything else: when it fails every request is
// refused.
func Serve(ctx context.Context, dir string, actions map[string]Action, exec func(time.Duration) ps.Executor, now func() time.Time, guard func() error) (Result, error) {
	if err := safeDir(dir); err != nil {
		return Result{}, err
	}
	path := filepath.Join(dir, RequestFile)
	b, err := readRequest(path)
	// Consume the request first: it can never be replayed, whatever
	// happens next.
	_ = os.Remove(path)
	if err != nil {
		return Result{}, err
	}
	started := now().UTC()
	var req Request
	res := Result{V: version, StartedAt: started}
	if err := Strict(b, &req); err != nil {
		// No decoder detail: the file could be a hard link to something the
		// service account may not read.
		res.Code, res.Error = CodeRefused, "refused: malformed request"
		return writeResult(dir, res, now)
	}
	// Echo identifiers only when well-formed.
	if reNonce.MatchString(req.Nonce) {
		res.Nonce = req.Nonce
	}
	if reJobID.MatchString(req.JobID) {
		res.JobID = req.JobID
	}
	if _, ok := actions[req.Action]; ok {
		res.Action = req.Action
	}
	if guard != nil {
		if err := guard(); err != nil {
			res.Code, res.Error = CodeRefused, "refused: the helper install is not protected: "+err.Error()
			return writeResult(dir, res, now)
		}
	}
	act, params, err := Check(req, actions, started)
	if err != nil {
		res.Code, res.Error = CodeRefused, err.Error()
		return writeResult(dir, res, now)
	}
	runCtx, cancel := context.WithTimeout(ctx, act.Timeout)
	defer cancel()
	out, err := act.Run(runCtx, exec(act.Timeout), params)
	if err != nil {
		res.Code, res.Error = CodeFailed, err.Error()
		var re *RefusedError
		if errors.As(err, &re) {
			res.Code = CodeRefused
		}
		return writeResult(dir, res, now)
	}
	res.OK, res.Output = true, out
	return writeResult(dir, res, now)
}

func readRequest(path string) ([]byte, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("no request: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("request is not a regular file (%s)", fi.Mode())
	}
	if fi.Size() > MaxRequestBytes {
		return nil, fmt.Errorf("request too large (%d bytes)", fi.Size())
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, MaxRequestBytes+1))
}

// safeDir refuses a missing directory, a symlink or a junction (a reparse
// point is reported as ModeSymlink or ModeIrregular).
func safeDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return fmt.Errorf("%s is not a plain directory (%s)", dir, fi.Mode())
	}
	return nil
}

// writeAtomic writes a new file with a random name (O_EXCL: an existing
// file or link at that name is an error, never followed) and renames it
// over name, which replaces a link rather than writing through it.
func writeAtomic(dir, name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeAtomicBytes(dir, name, b)
}

func writeAtomicBytes(dir, name string, b []byte) error {
	f, err := os.CreateTemp(dir, name+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func writeResult(dir string, res Result, now func() time.Time) (Result, error) {
	res.FinishedAt = now().UTC()
	return res, writeAtomic(dir, ResultFile, res)
}
