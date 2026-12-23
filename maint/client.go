package maint

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/aidenappl/lattice-host/ps"
)

// Runner runs one privileged action from the table: in-process when the
// agent is elevated (Local), through the SYSTEM task otherwise (Client).
// Both validate the params with the same Action.Validate.
type Runner interface {
	Do(ctx context.Context, action string, params any, out any) error
}

// HelperError is an action the helper refused or that failed there.
type HelperError struct {
	Code    string // CodeRefused or CodeFailed
	Message string
}

func (e *HelperError) Error() string { return "maintenance helper: " + e.Message }

// ErrBusy: another request is with the helper and the caller would not wait.
var ErrBusy = errors.New("maintenance helper is busy with another request")

type ctxKey int

const (
	keyJobID ctxKey = iota
	keyWait
)

// WithJobID tags the request a Do call writes (the host_job_status job id,
// or a collector name).
func WithJobID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, keyJobID, id)
}

// WithWait lets Do wait up to d for a request already with the helper.
// Without it Do fails at once with ErrBusy (collectors must not queue
// behind a 3 h update install).
func WithWait(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, keyWait, d)
}

func jobIDOf(ctx context.Context) string {
	if s, _ := ctx.Value(keyJobID).(string); reJobID.MatchString(s) {
		return s
	}
	return "agent"
}

func encodeParams(params any) (json.RawMessage, error) {
	if params == nil {
		return nil, nil
	}
	return json.Marshal(params)
}

// Local runs actions in this (elevated) process.
type Local struct {
	Actions map[string]Action
	Exec    func(timeout time.Duration) ps.Executor
}

func (l Local) Do(ctx context.Context, action string, params any, out any) error {
	act, ok := l.Actions[action]
	if !ok {
		return &HelperError{Code: CodeRefused, Message: fmt.Sprintf("refused: action %q is not allowed", action)}
	}
	raw, err := encodeParams(params)
	if err != nil {
		return err
	}
	p, err := act.Validate(raw)
	if err != nil {
		return &HelperError{Code: CodeRefused, Message: "refused: " + action + ": " + err.Error()}
	}
	res, err := act.Run(ctx, l.Exec(act.Timeout), p)
	if err != nil {
		return err
	}
	if out == nil || len(res) == 0 {
		return nil
	}
	return json.Unmarshal(res, out)
}

// Client hands an action to the SYSTEM task: write the request, start the
// task, poll for the result. One request at a time.
type Client struct {
	Dir     string
	Actions map[string]Action
	// Start runs the scheduled task (schtasks /Run).
	Start func(ctx context.Context) error
	// Poll is the result poll interval (default 2 s).
	Poll time.Duration
	// Pickup is how long a request may sit unread before the task is
	// considered not running (default MaxAge, after which the helper would
	// refuse it as stale anyway).
	Pickup time.Duration
	// Grace is added to the action's timeout for the agent's own wait
	// (default 2 min).
	Grace time.Duration
	Now   func() time.Time

	once sync.Once
	sem  chan struct{}
}

func (c *Client) init() {
	c.once.Do(func() {
		c.sem = make(chan struct{}, 1)
		if c.Poll == 0 {
			c.Poll = 2 * time.Second
		}
		if c.Pickup == 0 {
			c.Pickup = MaxAge
		}
		if c.Grace == 0 {
			c.Grace = 2 * time.Minute
		}
		if c.Now == nil {
			c.Now = time.Now
		}
	})
}

func (c *Client) acquire(ctx context.Context) error {
	select {
	case c.sem <- struct{}{}:
		return nil
	default:
	}
	wait, _ := ctx.Value(keyWait).(time.Duration)
	if wait <= 0 {
		return ErrBusy
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case c.sem <- struct{}{}:
		return nil
	case <-t.C:
		return ErrBusy
	case <-ctx.Done():
		return ctx.Err()
	}
}

func newNonce() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (c *Client) Do(ctx context.Context, action string, params any, out any) error {
	c.init()
	act, ok := c.Actions[action]
	if !ok {
		return &HelperError{Code: CodeRefused, Message: fmt.Sprintf("refused: action %q is not allowed", action)}
	}
	raw, err := encodeParams(params)
	if err != nil {
		return err
	}
	// Refuse here what the helper would refuse, before starting anything.
	if _, err := act.Validate(raw); err != nil {
		return &HelperError{Code: CodeRefused, Message: "refused: " + action + ": " + err.Error()}
	}
	if err := c.acquire(ctx); err != nil {
		return err
	}
	defer func() { <-c.sem }()

	reqPath, resPath := filepath.Join(c.Dir, RequestFile), filepath.Join(c.Dir, ResultFile)
	if err := os.Remove(resPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear old result: %w", err)
	}
	req := Request{V: version, JobID: jobIDOf(ctx), Nonce: newNonce(), Action: action, Params: raw, CreatedAt: c.Now().UTC()}
	if err := writeAtomic(c.Dir, RequestFile, req); err != nil {
		return fmt.Errorf("write request: %w", err)
	}
	if err := c.Start(ctx); err != nil {
		_ = os.Remove(reqPath)
		return fmt.Errorf("start task %s: %w", TaskName, err)
	}
	started := c.Now()
	deadline := started.Add(act.Timeout + c.Grace)
	tick := time.NewTicker(c.Poll)
	defer tick.Stop()
	for {
		if res, ok := readResult(resPath, req.Nonce); ok {
			_ = os.Remove(resPath)
			if !res.OK {
				return &HelperError{Code: res.Code, Message: res.Error}
			}
			if out == nil || len(res.Output) == 0 {
				return nil
			}
			return json.Unmarshal(res.Output, out)
		}
		now := c.Now()
		if now.Sub(started) > c.Pickup {
			if _, err := os.Stat(reqPath); err == nil {
				_ = os.Remove(reqPath)
				return fmt.Errorf("task %s did not pick up the request within %s", TaskName, c.Pickup)
			}
		}
		if now.After(deadline) {
			return fmt.Errorf("%s: no result from task %s within %s", action, TaskName, act.Timeout+c.Grace)
		}
		select {
		case <-ctx.Done():
			_ = os.Remove(reqPath)
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// readResult returns the result when it exists, parses and answers this
// request's nonce. A result for another nonce is left for its owner (or
// cleared by the next request).
func readResult(path, nonce string) (Result, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Result{}, false
	}
	var res Result
	if json.Unmarshal(b, &res) != nil || res.Nonce != nonce {
		return Result{}, false
	}
	return res, true
}

// Router picks the runner per call from the current capability: the
// helper when it is present, in-process otherwise (elevated, or missing:
// then the action fails as it would without the helper, and winops refuses
// before that).
type Router struct {
	Mode   func() string
	Local  Runner
	Helper Runner
}

func (r Router) Do(ctx context.Context, action string, params any, out any) error {
	if r.Mode != nil && r.Mode() == Present {
		return r.Helper.Do(ctx, action, params, out)
	}
	return r.Local.Do(ctx, action, params, out)
}

// Detector computes the capability: not_needed when elevated, else present
// or missing by whether the task can be queried. The task check is cached.
type Detector struct {
	Elevated   func() bool
	TaskExists func() bool
	TTL        time.Duration
	Now        func() time.Time

	mu      sync.Mutex
	at      time.Time
	present bool
	elev    *bool
}

func (d *Detector) Mode() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.elev == nil {
		e := d.Elevated()
		d.elev = &e
	}
	if *d.elev {
		return NotNeeded
	}
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	ttl := d.TTL
	if ttl == 0 {
		// host_capacity asks every 60 s; schtasks /Query need not run that often.
		ttl = 5 * time.Minute
	}
	if d.at.IsZero() || now().Sub(d.at) >= ttl {
		d.present, d.at = d.TaskExists(), now()
	}
	if d.present {
		return Present
	}
	return Missing
}

// Mode with the real checks for this process.
func NewDetector() *Detector { return &Detector{Elevated: Elevated, TaskExists: TaskExists} }

// NewClient is the helper client for an agent dir.
func NewClient(agentDir string, actions map[string]Action) *Client {
	return &Client{Dir: Dir(agentDir), Actions: actions, Start: StartTask}
}
