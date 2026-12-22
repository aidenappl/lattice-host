// Package console captures each managed VM's serial console (COM1, which
// vm_create points at the named pipe \\.\pipe\lattice-vm-<id>) into a
// rolling buffer, so vm_console can return the tail of a VM that failed to
// join. Secrets are redacted on the way out.
package console

import (
	"bytes"
	"context"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// BufferBytes is how much console output is kept per VM.
const BufferBytes = 256 << 10

// PipePath is the named pipe a VM's COM1 is wired to.
func PipePath(id int64) string { return `\\.\pipe\lattice-vm-` + strconv.FormatInt(id, 10) }

// Opener connects to a VM's console. Hyper-V creates the pipe server while
// the VM runs; between boots the open fails and the reader retries.
type Opener func(id int64) (io.ReadCloser, error)

// Manager owns one reader goroutine per watched VM.
type Manager struct {
	Open  Opener
	Retry time.Duration

	ctx context.Context
	mu  sync.Mutex
	vms map[int64]*buffer
}

type buffer struct {
	mu        sync.Mutex
	data      []byte
	truncated bool
	cancel    context.CancelFunc
}

// New builds a manager; readers stop when ctx ends.
func New(ctx context.Context, open Opener) *Manager {
	if open == nil {
		open = openPipe
	}
	return &Manager{Open: open, Retry: 5 * time.Second, ctx: ctx, vms: map[int64]*buffer{}}
}

// Watch starts capturing a VM's console (no-op when already watching).
func (m *Manager) Watch(id int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.vms[id]; ok {
		return
	}
	ctx, cancel := context.WithCancel(m.ctx)
	b := &buffer{cancel: cancel}
	m.vms[id] = b
	go m.read(ctx, id, b)
}

// Unwatch stops capturing and drops the buffer.
func (m *Manager) Unwatch(id int64) {
	m.mu.Lock()
	b, ok := m.vms[id]
	delete(m.vms, id)
	m.mu.Unlock()
	if ok {
		b.cancel()
	}
}

// Sync watches exactly these VMs.
func (m *Manager) Sync(ids []int64) {
	want := map[int64]bool{}
	for _, id := range ids {
		want[id] = true
		m.Watch(id)
	}
	m.mu.Lock()
	var drop []int64
	for id := range m.vms {
		if !want[id] {
			drop = append(drop, id)
		}
	}
	m.mu.Unlock()
	for _, id := range drop {
		m.Unwatch(id)
	}
}

func (m *Manager) read(ctx context.Context, id int64, b *buffer) {
	chunk := make([]byte, 4096)
	for ctx.Err() == nil {
		rc, err := m.Open(id)
		if err == nil {
			go func() { <-ctx.Done(); rc.Close() }()
			for {
				n, err := rc.Read(chunk)
				if n > 0 {
					b.write(chunk[:n])
				}
				if err != nil {
					break
				}
			}
			rc.Close()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(m.Retry):
		}
	}
}

func (b *buffer) write(p []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if over := len(b.data) - BufferBytes; over > 0 {
		b.data = append(b.data[:0:0], b.data[over:]...)
		b.truncated = true
	}
}

// Tail returns the last n lines, redacted, and whether older output was
// dropped from the buffer.
func (m *Manager) Tail(id int64, n int) ([]string, bool) {
	m.mu.Lock()
	b, ok := m.vms[id]
	m.mu.Unlock()
	if !ok {
		return []string{}, false
	}
	b.mu.Lock()
	text := string(bytes.ReplaceAll(b.data, []byte("\r"), nil))
	truncated := b.truncated
	b.mu.Unlock()
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if text == "" {
		lines = nil
	}
	if len(lines) > n {
		lines, truncated = lines[len(lines)-n:], true
	}
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		out = append(out, Redact(stripANSI(l)))
	}
	return out, truncated
}

var (
	reANSI = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	// key=value / key: value / --key value secrets.
	reKV = regexp.MustCompile(`(?i)((?:join[_-]?)?token|password|passwd|secret|api[_-]?key|authorization)(["']?\s*[:=]\s*["']?|\s+)([^\s"',;]+)`)
	// Prefixed credentials (lht_, ljt_, frt_, krg_, sns_, ghp_ …) and JWTs.
	rePrefixed = regexp.MustCompile(`\b[a-z]{2,5}_[A-Za-z0-9]{16,}\b`)
	reJWT      = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\b`)
	reBearer   = regexp.MustCompile(`(?i)(bearer\s+)\S+`)
)

// Redact hides anything that looks like a credential.
func Redact(s string) string {
	s = reJWT.ReplaceAllString(s, "[redacted]")
	s = reBearer.ReplaceAllString(s, "${1}[redacted]")
	s = reKV.ReplaceAllString(s, "${1}${2}[redacted]")
	s = rePrefixed.ReplaceAllString(s, "[redacted]")
	return s
}

func stripANSI(s string) string { return reANSI.ReplaceAllString(s, "") }
