package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aidenappl/lattice-host/protocol"
	"github.com/gorilla/websocket"
)

func TestParseJoin(t *testing.T) {
	ok, err := parseJoin(200, []byte(`{"success":true,"message":"ok","data":{"server_id":3,"host_token":"lht_x"}}`))
	if err != nil || ok.ServerID != 3 || ok.HostToken != "lht_x" {
		t.Fatalf("enveloped: %+v %v", ok, err)
	}
	if bare, err := parseJoin(200, []byte(`{"server_id":4,"host_token":"lht_y"}`)); err != nil || bare.ServerID != 4 {
		t.Fatalf("bare: %+v %v", bare, err)
	}
	_, err = parseJoin(401, []byte(`{"success":false,"error":"unauthorized","error_message":"join token expired","error_code":401}`))
	if err == nil || !strings.Contains(err.Error(), "join token expired") {
		t.Fatalf("refusal: %v", err)
	}
	if _, err := parseJoin(200, []byte(`{"success":true,"data":{}}`)); err == nil {
		t.Fatal("accepted a join with no host_token")
	}
}

func TestSocketURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://lattice-api.appleby.cloud/": "wss://lattice-api.appleby.cloud/ws/host",
		"http://localhost:8000":              "ws://localhost:8000/ws/host",
	} {
		if got, err := SocketURL(in); err != nil || got != want {
			t.Errorf("SocketURL(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"ftp://x", "http://lattice-api.appleby.cloud", "http://10.0.0.5:8000", "ws://localhost"} {
		if _, err := SocketURL(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, ok := range []string{"http://127.0.0.1:8000", "http://[::1]:8000", "http://LOCALHOST"} {
		if _, err := SocketURL(ok); err != nil {
			t.Errorf("refused loopback %q: %v", ok, err)
		}
	}
	if _, err := Join(context.Background(), "http://lattice-api.appleby.cloud", protocol.JoinRequest{}); err == nil {
		t.Error("Join sent a join token over plain http")
	}
}

func TestBackoffBounds(t *testing.T) {
	for n := 0; n < 20; n++ {
		d := Backoff(n)
		hi := min(time.Second<<min(n, 6), 60*time.Second)
		if d < hi/2 || d > hi {
			t.Errorf("Backoff(%d) = %s, want within [%s, %s]", n, d, hi/2, hi)
		}
	}
}

type recorder struct {
	mu   sync.Mutex
	got  []protocol.Incoming
	conn chan *Conn
}

func (r *recorder) OnConnect(_ context.Context, c *Conn) {
	_ = c.Send(protocol.Envelope{Type: protocol.MsgHostRegistration, Payload: map[string]string{"hostname": "h"}})
	r.conn <- c
}

func (r *recorder) OnMessage(_ context.Context, _ *Conn, m protocol.Incoming) {
	r.mu.Lock()
	r.got = append(r.got, m)
	r.mu.Unlock()
}

// The socket sends X-Host-Token, delivers API messages, and reconnects
// after the server drops it.
func TestRunConnectsAndReconnects(t *testing.T) {
	up := websocket.Upgrader{}
	var mu sync.Mutex
	var tokens []string
	var first []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws/host" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		tokens = append(tokens, r.Header.Get("X-Host-Token"))
		n := len(tokens)
		mu.Unlock()
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		_, b, err := ws.ReadMessage()
		if err != nil {
			return
		}
		var e protocol.Envelope
		_ = json.Unmarshal(b, &e)
		mu.Lock()
		first = append(first, e.Type)
		mu.Unlock()
		_ = ws.WriteJSON(map[string]any{"type": "host_refresh", "command_id": "c1", "payload": map[string]string{"what": "health"}})
		if n == 1 {
			return // drop the first connection
		}
		time.Sleep(time.Second)
	}))
	defer srv.Close()

	rec := &recorder{conn: make(chan *Conn, 4)}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() { _ = Run(ctx, srv.URL, "lht_secret", rec, func(string, ...any) {}) }()
	for i := 0; i < 2; i++ {
		select {
		case <-rec.conn:
		case <-ctx.Done():
			t.Fatal("did not reconnect")
		}
	}
	time.Sleep(200 * time.Millisecond)
	cancel()
	mu.Lock()
	defer mu.Unlock()
	if len(tokens) < 2 || tokens[0] != "lht_secret" {
		t.Errorf("tokens = %v", tokens)
	}
	if len(first) < 1 || first[0] != protocol.MsgHostRegistration {
		t.Errorf("first messages = %v", first)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.got) == 0 || rec.got[0].Type != protocol.MsgHostRefresh || rec.got[0].CommandID != "c1" {
		t.Errorf("received = %+v", rec.got)
	}
}
