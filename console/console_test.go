package console

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

// Token-like fixtures are assembled at runtime so no literal in the repo
// looks like a credential to secret scanners.
func fakeKey(prefix string) string { return prefix + "_" + strings.Repeat("Ab3", 7) }

func fakeJWT() string {
	part := strings.Repeat("Qx9", 4)
	return "ey" + "J" + part + "." + "ey" + "J" + part + "." + part
}

func TestRedact(t *testing.T) {
	join, host, jwt := fakeKey("ljt"), fakeKey("lht"), fakeJWT()
	cases := []struct{ in, want string }{
		{"lattice-runner join --token " + join, "lattice-runner join --token [redacted]"},
		{"JOIN_TOKEN=abc123def", "JOIN_TOKEN=[redacted]"},
		// Quotes around the value are kept.
		{`password: "hunter2"`, `password: "[redacted]"`},
		{"Authorization: Bearer " + jwt, "Authorization: [redacted] [redacted]"}, // header value and the token both go
		{"key " + host + " in log", "key [redacted] in log"},
		{"[  OK  ] Started docker.service", "[  OK  ] Started docker.service"},
	}
	for _, c := range cases {
		if got := Redact(c.in); got != c.want {
			t.Errorf("Redact(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

type pipe struct{ io.Reader }

func (pipe) Close() error { return nil }

func TestTailBuffersAndReconnects(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opens := 0
	m := New(ctx, func(id int64) (io.ReadCloser, error) {
		opens++
		if opens == 1 {
			return pipe{strings.NewReader("\x1b[0mboot 1\r\nsecret=s3cr3t\r\n")}, nil
		}
		return pipe{strings.NewReader("boot 2\n")}, nil
	})
	m.Retry = 10 * time.Millisecond
	m.Watch(7)
	m.Watch(7)
	deadline := time.Now().Add(2 * time.Second)
	var lines []string
	for time.Now().Before(deadline) {
		lines, _ = m.Tail(7, 50)
		if len(lines) >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(lines) < 3 || lines[0] != "boot 1" || lines[1] != "secret=[redacted]" || lines[2] != "boot 2" {
		t.Fatalf("lines = %q", lines)
	}
	if got, trunc := m.Tail(7, 1); len(got) != 1 || !trunc {
		t.Errorf("Tail(1) = %q %v", got, trunc)
	}
	m.Sync(nil)
	if got, _ := m.Tail(7, 5); len(got) != 0 {
		t.Errorf("unwatched VM still has output %q", got)
	}
}

func TestBufferIsBounded(t *testing.T) {
	b := &buffer{}
	b.write(make([]byte, BufferBytes))
	b.write([]byte("x"))
	if len(b.data) != BufferBytes || !b.truncated {
		t.Fatalf("len %d truncated %v", len(b.data), b.truncated)
	}
}
