package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/aidenappl/lattice-host/collectors"
	"github.com/aidenappl/lattice-host/env"
	"github.com/aidenappl/lattice-host/protocol"
	"github.com/aidenappl/lattice-host/ps"
)

type sink struct{ sent []protocol.Envelope }

func (s *sink) Send(e protocol.Envelope) error { s.sent = append(s.sent, e); return nil }

func newAgent(writable ...string) *Agent {
	cfg := env.Defaults()
	cfg.WritableModules = writable
	return New(cfg, collectors.New(&ps.Fake{}, nil, ""))
}

// Every write command is refused with module_not_writable, whatever
// host.yaml says: no module has a write implementation in this release.
func TestWriteCommandsAreRefused(t *testing.T) {
	for _, writable := range [][]string{nil, {"hyperv", "windows.updates", "windows.licence", "windows.reboot"}} {
		a := newAgent(writable...)
		for cmd := range protocol.CommandModule {
			s := &sink{}
			a.handle(s, protocol.Incoming{Type: cmd, CommandID: "cmd-1", Payload: json.RawMessage(`{"job_id":"job-9"}`)})
			if len(s.sent) != 1 {
				t.Fatalf("%s: sent %d", cmd, len(s.sent))
			}
			e := s.sent[0]
			st := e.Payload.(protocol.JobStatus)
			if e.Type != protocol.MsgHostJobStatus || e.CommandID != "cmd-1" || st.Status != protocol.JobFailed ||
				st.Error != protocol.ErrModuleNotWritable || st.JobID != "job-9" || st.Kind != cmd {
				t.Errorf("%s (writable %v): %+v %+v", cmd, writable, e, st)
			}
		}
	}
}

func TestUnknownCommandAndRefresh(t *testing.T) {
	a := newAgent()
	s := &sink{}
	a.handle(s, protocol.Incoming{Type: "exec", CommandID: "x"})
	if st := s.sent[0].Payload.(protocol.JobStatus); st.Error != protocol.ErrUnknownCommand {
		t.Errorf("unknown command: %+v", st)
	}
	s.sent = nil
	a.handle(s, protocol.Incoming{Type: protocol.MsgHostRefresh, Payload: json.RawMessage(`{"what":"updates"}`)})
	a.handle(s, protocol.Incoming{Type: protocol.MsgConnected})
	if len(s.sent) != 0 {
		t.Errorf("refresh/connected replied: %+v", s.sent)
	}
	select {
	case <-a.refresh["updates"]:
	default:
		t.Error("host_refresh did not queue an updates check")
	}
	if a.Refresh("shell") {
		t.Error("accepted an unknown refresh kind")
	}
}

// A new connection gets the registration first, then the latest payloads.
func TestAttachRegistersThenReplays(t *testing.T) {
	a := newAgent()
	a.send(protocol.MsgHostCapacity, protocol.Capacity{LogicalProcessors: 8})
	a.send(protocol.MsgHostMetrics, protocol.Metrics{})
	s := &sink{}
	a.attach(s)
	if len(s.sent) != 2 || s.sent[0].Type != protocol.MsgHostRegistration || s.sent[1].Type != protocol.MsgHostCapacity {
		t.Fatalf("sent = %+v", s.sent)
	}
	reg := s.sent[0].Payload.(protocol.Registration)
	if reg.OSFamily != "windows" || reg.WritableModules == nil {
		t.Errorf("registration = %+v", reg)
	}
	a.collectMetrics(context.Background())
	if s.sent[len(s.sent)-1].Type != protocol.MsgHostMetrics {
		t.Error("metrics not sent on a live connection")
	}
}

// A writer runs only when its module is writable; its reports carry the
// command's ids.
func TestWritersRunOnlyWhenWritable(t *testing.T) {
	for _, writable := range []bool{false, true} {
		var mods []string
		if writable {
			mods = []string{"hyperv"}
		}
		a := newAgent(mods...)
		ran := make(chan struct{}, 1)
		a.Writers = map[string]Writer{protocol.MsgVMStart: func(_ context.Context, kind string, _ json.RawMessage, report func(protocol.JobStatus)) {
			report(protocol.JobStatus{Kind: kind, Status: protocol.JobSucceeded})
			ran <- struct{}{}
		}}
		s := &sink{}
		a.handle(s, protocol.Incoming{Type: protocol.MsgVMStart, CommandID: "c9", Payload: json.RawMessage(`{"job_id":"j1"}`)})
		if !writable {
			if len(s.sent) != 1 || s.sent[0].Payload.(protocol.JobStatus).Error != protocol.ErrModuleNotWritable {
				t.Fatalf("not writable: %+v", s.sent)
			}
			continue
		}
		<-ran
		st := s.sent[0].Payload.(protocol.JobStatus)
		if s.sent[0].CommandID != "c9" || st.JobID != "j1" || st.Status != protocol.JobSucceeded {
			t.Fatalf("writable: %+v %+v", s.sent[0], st)
		}
	}
}
