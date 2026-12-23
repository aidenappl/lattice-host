// Package agent schedules the collectors and ships their payloads over the
// host socket. Collection runs whether or not the socket is up; the latest
// payload of each kind is replayed when a connection opens.
package agent

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aidenappl/lattice-host/client"
	"github.com/aidenappl/lattice-host/collectors"
	"github.com/aidenappl/lattice-host/env"
	"github.com/aidenappl/lattice-host/protocol"
)

// Sender is the live connection (client.Conn in production).
type Sender interface {
	Send(protocol.Envelope) error
}

// Agent runs the collection schedule.
type Agent struct {
	Config    env.Config
	Collector *collectors.Collector
	Hostname  string
	Logf      func(string, ...any)

	// psMu runs one PowerShell collector at a time, which caps the agent's
	// CPU when several schedules come due together.
	psMu sync.Mutex

	mu       sync.Mutex
	conn     Sender
	latest   map[string]any
	invHash  string
	invShape string

	refresh map[string]chan struct{}

	// Writers run write commands, keyed by message type. A command runs
	// only when its module is in writable_modules AND a writer is set.
	Writers map[string]Writer
	// ConsoleSync, when set, is told which Lattice VM ids exist after each
	// capacity collection (the console capture follows them).
	ConsoleSync func(ids []int64)

	runCtx context.Context

	// jobs counts write commands in flight (host_update refuses while
	// anything else runs).
	jobs atomic.Int32
	// OnConnected runs when the API sends `connected` on a socket, after
	// this connection's registration went out.
	OnConnected func(Sender)
	attached    Sender
}

// IDs are the envelope ids of the command a Writer runs.
type IDs struct{ CommandID, RequestID, TraceID string }

type idsKey struct{}

// EnvelopeIDs returns the ids of the command a Writer's ctx belongs to.
func EnvelopeIDs(ctx context.Context) IDs {
	v, _ := ctx.Value(idsKey{}).(IDs)
	return v
}

// JobsInFlight is the number of write commands running now.
func (a *Agent) JobsInFlight() int { return int(a.jobs.Load()) }

// Writer runs one write command, reporting host_job_status as it goes.
type Writer func(ctx context.Context, kind string, payload json.RawMessage, report func(protocol.JobStatus))

// New builds an agent.
func New(cfg env.Config, c *collectors.Collector) *Agent {
	host, _ := os.Hostname()
	if cfg.WritableModules == nil {
		cfg.WritableModules = []string{}
	}
	a := &Agent{Config: cfg, Collector: c, Hostname: host, Logf: log.Printf, latest: map[string]any{}, refresh: map[string]chan struct{}{}}
	for _, k := range []string{"inventory", "health", "updates", "capacity"} {
		a.refresh[k] = make(chan struct{}, 1)
	}
	return a
}

// Run starts every schedule and the socket, until ctx ends.
func (a *Agent) Run(ctx context.Context, token string) error {
	a.mu.Lock()
	a.runCtx = ctx
	a.mu.Unlock()
	// Inventory first: registration needs the OS version from it.
	a.collectInventory(ctx, true)
	a.collectCapacity(ctx)
	iv := a.Config.Intervals
	go a.loop(ctx, iv.Metrics.D(), nil, true, func() { a.collectMetrics(ctx) })
	go a.loop(ctx, iv.Capacity.D(), a.refresh["capacity"], false, func() { a.collectCapacity(ctx) })
	go a.loop(ctx, iv.Health.D(), a.refresh["health"], true, func() { a.collectHealth(ctx) })
	go a.loop(ctx, iv.Inventory.D(), a.refresh["inventory"], false, func() { a.collectInventory(ctx, true) })
	go a.loop(ctx, iv.Updates.D(), a.refresh["updates"], true, func() { a.collectUpdates(ctx) })
	return client.Run(ctx, a.Config.APIURL, token, a, a.Logf)
}

// loop runs f now (when now is set), then on every tick or refresh. A nil
// refresh channel never fires.
func (a *Agent) loop(ctx context.Context, every time.Duration, refresh chan struct{}, now bool, f func()) {
	t := time.NewTicker(every)
	defer t.Stop()
	if now {
		f()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-refresh:
		}
		f()
	}
}

func (a *Agent) send(kind string, payload any) {
	a.mu.Lock()
	if kind != protocol.MsgHostMetrics {
		a.latest[kind] = payload
	}
	c := a.conn
	a.mu.Unlock()
	if c == nil {
		return
	}
	if err := c.Send(protocol.Envelope{Type: kind, Payload: payload}); err != nil {
		a.Logf("send %s: %v", kind, err)
	}
}

func (a *Agent) withPS(f func()) {
	a.psMu.Lock()
	defer a.psMu.Unlock()
	f()
}

func (a *Agent) collectMetrics(ctx context.Context) {
	a.send(protocol.MsgHostMetrics, a.Collector.Metrics(ctx))
}

func (a *Agent) collectCapacity(ctx context.Context) {
	a.withPS(func() {
		c, err := a.Collector.Capacity(ctx)
		if err != nil {
			a.Logf("capacity: %v", err)
			return
		}
		a.send(protocol.MsgHostCapacity, c)
		if a.ConsoleSync != nil && a.Config.Writable(protocol.ModuleHyperV) {
			var ids []int64
			for _, vm := range c.VMs {
				if vm.LatticeVMID != nil {
					ids = append(ids, *vm.LatticeVMID)
				}
			}
			a.ConsoleSync(ids)
		}
		shape := collectors.CapacityShape(c)
		a.mu.Lock()
		changed := a.invShape != "" && a.invShape != shape
		a.invShape = shape
		a.mu.Unlock()
		if changed {
			a.Refresh("inventory")
		}
	})
}

func (a *Agent) collectHealth(ctx context.Context) {
	a.withPS(func() {
		h, err := a.Collector.Health(ctx)
		if err != nil {
			a.Logf("health: %v", err)
			return
		}
		a.send(protocol.MsgHostHealth, h)
	})
}

func (a *Agent) collectUpdates(ctx context.Context) {
	a.withPS(func() {
		u, err := a.Collector.Updates(ctx)
		if err != nil {
			a.Logf("updates: %v", err)
			u = protocol.Updates{CheckedAt: time.Now().UTC(), CheckOK: false, CheckError: err.Error(), Source: "windows_update",
				Pending: []protocol.PendingUpdate{}, History: []protocol.UpdateHistory{}, RebootReasons: []string{}}
		}
		a.send(protocol.MsgHostUpdates, u)
	})
}

// collectInventory sends the inventory when it changed, or always when
// force is set (start and the hourly tick).
func (a *Agent) collectInventory(ctx context.Context, force bool) {
	a.withPS(func() {
		inv, err := a.Collector.Inventory(ctx)
		if err != nil {
			a.Logf("inventory: %v", err)
			return
		}
		h := collectors.InventoryHash(inv)
		a.mu.Lock()
		changed := h != a.invHash
		a.invHash = h
		a.latest["registration"] = collectors.Registration(inv, a.Hostname, env.Version, a.Config.WritableModules)
		a.mu.Unlock()
		if force || changed {
			a.send(protocol.MsgHostInventory, inv)
		}
	})
}

// Refresh queues an immediate collection of one kind.
func (a *Agent) Refresh(what string) bool {
	ch, ok := a.refresh[what]
	if !ok {
		return false
	}
	select {
	case ch <- struct{}{}:
	default:
	}
	return true
}

// OnConnect registers, then replays the latest payload of each kind.
func (a *Agent) OnConnect(_ context.Context, c *client.Conn) {
	a.attach(c)
}

func (a *Agent) attach(c Sender) {
	a.mu.Lock()
	a.conn = c
	reg, ok := a.latest["registration"].(protocol.Registration)
	if !ok {
		reg = protocol.Registration{AgentVersion: env.Version, Hostname: a.Hostname, OSFamily: "windows", Hypervisor: "hyperv",
			Capabilities: protocol.Capabilities, WritableModules: a.Config.WritableModules}
	}
	replay := map[string]any{}
	for k, v := range a.latest {
		if k != "registration" {
			replay[k] = v
		}
	}
	a.mu.Unlock()
	if err := c.Send(protocol.Envelope{Type: protocol.MsgHostRegistration, Payload: reg}); err != nil {
		a.Logf("send registration: %v", err)
		return
	}
	for _, k := range []string{protocol.MsgHostInventory, protocol.MsgHostCapacity, protocol.MsgHostHealth, protocol.MsgHostUpdates} {
		if v, ok := replay[k]; ok {
			_ = c.Send(protocol.Envelope{Type: k, Payload: v})
		}
	}
	a.mu.Lock()
	a.attached = c
	a.mu.Unlock()
}

// afterRegistration runs OnConnected once c's registration has gone out
// (the API's hello can arrive before OnConnect finishes), for up to 30 s.
func (a *Agent) afterRegistration(c Sender) {
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		a.mu.Lock()
		ok := a.attached == c
		a.mu.Unlock()
		if ok {
			a.OnConnected(c)
			return
		}
	}
	a.Logf("connected: registration did not go out within 30s")
}

// OnMessage handles commands from the API. host_refresh is the only read
// command; anything that would change the host is refused unless its
// module is in writable_modules, and in this release no module has a
// write implementation yet.
func (a *Agent) OnMessage(_ context.Context, c *client.Conn, m protocol.Incoming) {
	a.handle(c, m)
}

func (a *Agent) handle(c Sender, m protocol.Incoming) {
	switch m.Type {
	case protocol.MsgConnected:
		if a.OnConnected != nil {
			go a.afterRegistration(c)
		}
		return
	case "":
		return
	case protocol.MsgHostRefresh:
		var r protocol.Refresh
		_ = json.Unmarshal(m.Payload, &r)
		if !a.Refresh(r.What) {
			a.Logf("host_refresh: unknown what %q", r.What)
		}
		return
	}
	if module, ok := protocol.CommandModule[m.Type]; ok && a.Config.Writable(module) {
		if w, ok := a.Writers[m.Type]; ok {
			report := func(st protocol.JobStatus) {
				if st.JobID == "" {
					st.JobID = jobID(m)
				}
				// A job outlives a reconnect: report on whichever socket is live.
				out := a.live(c)
				_ = out.Send(protocol.Envelope{Type: protocol.MsgHostJobStatus, CommandID: m.CommandID, RequestID: m.RequestID,
					TraceID: m.TraceID, Status: st.Status, Payload: st})
			}
			a.jobs.Add(1)
			go func() {
				defer a.jobs.Add(-1)
				ctx := context.WithValue(a.ctx(), idsKey{}, IDs{CommandID: m.CommandID, RequestID: m.RequestID, TraceID: m.TraceID})
				w(ctx, m.Type, m.Payload, report)
			}()
			return
		}
	}
	status := protocol.JobStatus{JobID: jobID(m), Kind: m.Type, Status: protocol.JobFailed, Detail: map[string]any{}}
	if module, ok := protocol.CommandModule[m.Type]; ok {
		status.Error = protocol.ErrModuleNotWritable
		status.Detail["module"] = module
		if a.Config.Writable(module) {
			// Allowed by host.yaml but not built in this agent yet.
			status.Detail["reason"] = "not implemented in agent " + env.Version
		}
	} else {
		status.Error = protocol.ErrUnknownCommand
	}
	_ = c.Send(protocol.Envelope{Type: protocol.MsgHostJobStatus, CommandID: m.CommandID, RequestID: m.RequestID,
		TraceID: m.TraceID, Status: protocol.JobFailed, Payload: status})
}

func (a *Agent) ctx() context.Context {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runCtx != nil {
		return a.runCtx
	}
	return context.Background()
}

func (a *Agent) live(fallback Sender) Sender {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.conn != nil {
		return a.conn
	}
	return fallback
}

func jobID(m protocol.Incoming) string {
	var p struct {
		JobID string `json:"job_id"`
	}
	_ = json.Unmarshal(m.Payload, &p)
	if p.JobID != "" {
		return p.JobID
	}
	return m.CommandID
}
