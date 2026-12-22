// Package client talks to lattice-api: the one-time join over HTTPS, then an
// outbound WebSocket (GET /ws/host) that reconnects with jittered backoff.
// The host only ever dials out; it listens on nothing.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aidenappl/lattice-host/protocol"
	"github.com/gorilla/websocket"
)

// Join enrols the host with a single-use join token and returns its
// long-lived host token.
func Join(ctx context.Context, apiURL string, req protocol.JoinRequest) (protocol.JoinResponse, error) {
	// Same rule as the socket: the join token must not cross the network in clear.
	if _, err := SocketURL(apiURL); err != nil {
		return protocol.JoinResponse{}, err
	}
	body, _ := json.Marshal(req)
	u := strings.TrimRight(apiURL, "/") + "/api/hosts/join"
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return protocol.JoinResponse{}, err
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(r)
	if err != nil {
		return protocol.JoinResponse{}, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return parseJoin(resp.StatusCode, b)
}

func parseJoin(status int, b []byte) (protocol.JoinResponse, error) {
	var env struct {
		Success      *bool                  `json:"success"`
		ErrorMessage string                 `json:"error_message"`
		Error        string                 `json:"error"`
		Data         *protocol.JoinResponse `json:"data"`
	}
	_ = json.Unmarshal(b, &env)
	if status >= 300 || (env.Success != nil && !*env.Success) {
		msg := env.ErrorMessage
		if msg == "" {
			msg = env.Error
		}
		if msg == "" {
			msg = http.StatusText(status)
		}
		return protocol.JoinResponse{}, fmt.Errorf("join refused (%d): %s", status, msg)
	}
	var out protocol.JoinResponse
	if env.Data != nil {
		out = *env.Data
	} else if err := json.Unmarshal(b, &out); err != nil {
		return out, err
	}
	if out.HostToken == "" {
		return out, errors.New("join: response has no host_token")
	}
	return out, nil
}

// SocketURL turns the API base URL into the host socket URL.
func SocketURL(apiURL string) (string, error) {
	u, err := url.Parse(strings.TrimRight(apiURL, "/"))
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		// The host token rides on the upgrade request: plain HTTP only to
		// this machine (dev, tests).
		if !isLoopback(u.Hostname()) {
			return "", fmt.Errorf("api_url must be https for %s (plain http is only allowed for localhost)", u.Hostname())
		}
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("api_url must be http(s), got %q", apiURL)
	}
	u.Path += "/ws/host"
	return u.String(), nil
}

func isLoopback(host string) bool {
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// Timings match the worker socket: the API pings every 25 s and drops a
// peer silent for 60 s.
const (
	pongWait     = 60 * time.Second
	writeWait    = 10 * time.Second
	maxMessage   = 1 << 20
	backoffStart = time.Second
	backoffMax   = 60 * time.Second
)

// Conn is one live socket. Send is safe from any goroutine.
type Conn struct {
	ws *websocket.Conn
	mu sync.Mutex
}

// Send writes one envelope.
func (c *Conn) Send(e protocol.Envelope) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
	return c.ws.WriteJSON(e)
}

// Handler is what the agent supplies: OnConnect runs once per connection
// (registration, then a first round of payloads), OnMessage for each
// message from the API.
type Handler interface {
	OnConnect(ctx context.Context, c *Conn)
	OnMessage(ctx context.Context, c *Conn, m protocol.Incoming)
}

// Backoff is the reconnect delay after n consecutive failures: exponential
// from 1 s to 60 s, with full jitter on the upper half.
func Backoff(n int) time.Duration {
	d := backoffStart << min(n, 6)
	d = min(d, backoffMax)
	return d/2 + rand.N(d/2+1)
}

// Run keeps a socket open until ctx ends, reconnecting with backoff.
// onState reports connect/disconnect for logging.
func Run(ctx context.Context, apiURL, token string, h Handler, logf func(string, ...any)) error {
	wsURL, err := SocketURL(apiURL)
	if err != nil {
		return err
	}
	failures := 0
	for ctx.Err() == nil {
		started := time.Now()
		err := runOnce(ctx, wsURL, token, h)
		if ctx.Err() != nil {
			return nil
		}
		// A connection that lived a while resets the backoff.
		if time.Since(started) > 2*time.Minute {
			failures = 0
		}
		wait := Backoff(failures)
		failures++
		logf("socket closed: %v; reconnecting in %s", err, wait.Round(time.Millisecond))
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
	return nil
}

func runOnce(ctx context.Context, wsURL, token string, h Handler) error {
	hdr := http.Header{}
	hdr.Set("X-Host-Token", token)
	d := websocket.Dialer{HandshakeTimeout: 20 * time.Second, Proxy: http.ProxyFromEnvironment}
	ws, resp, err := d.DialContext(ctx, wsURL, hdr)
	if err != nil {
		if resp != nil {
			return fmt.Errorf("dial: %w (HTTP %d)", err, resp.StatusCode)
		}
		return fmt.Errorf("dial: %w", err)
	}
	defer ws.Close()
	ws.SetReadLimit(maxMessage)
	_ = ws.SetReadDeadline(time.Now().Add(pongWait))
	// The API pings; any frame (ping or message) proves it is alive.
	ws.SetPingHandler(func(data string) error {
		_ = ws.SetReadDeadline(time.Now().Add(pongWait))
		return ws.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(writeWait))
	})
	c := &Conn{ws: ws}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		<-cctx.Done()
		_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		_ = ws.Close()
	}()
	go h.OnConnect(cctx, c)
	for {
		_, b, err := ws.ReadMessage()
		if err != nil {
			return err
		}
		_ = ws.SetReadDeadline(time.Now().Add(pongWait))
		var m protocol.Incoming
		if err := json.Unmarshal(b, &m); err != nil {
			continue
		}
		h.OnMessage(cctx, c, m)
	}
}
