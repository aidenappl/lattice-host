package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/aidenappl/lattice-host/maint"
	"github.com/aidenappl/lattice-host/selfupdate"
	"github.com/aidenappl/lattice-host/winops"
)

func TestHelperActionsAddOnlyHelperUpdate(t *testing.T) {
	acts := helperActions()
	if len(acts) != len(winops.HelperActions())+1 {
		t.Fatalf("actions = %d", len(acts))
	}
	v := acts[actionHelperUpdate].Validate
	for _, bad := range []string{``, `{}`, `{"version":"latest"}`, `{"version":"v1.2"}`, `{"version":"v1.2.3","url":"https://evil"}`,
		`{"version":"v1.2.3","sha256":"00"}`, `{"version":"../v1.2.3"}`} {
		if _, err := v(json.RawMessage(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if p, err := v(json.RawMessage(`{"version":"v1.2.3"}`)); err != nil || p != "v1.2.3" {
		t.Errorf("good = %v %v", p, err)
	}
}

func TestRunHelperUpdate(t *testing.T) {
	body := "NEW helper"
	h := sha256.Sum256([]byte(body))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0.9.1/" + selfupdate.Asset:
			_, _ = w.Write([]byte(body))
		case "/v0.9.1/" + selfupdate.Asset + ".sha256":
			_, _ = w.Write([]byte(hex.EncodeToString(h[:]) + "  " + selfupdate.Asset + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	exe := filepath.Join(dir, maint.HelperExeName)
	_ = os.WriteFile(exe, []byte("OLD helper"), 0o755)
	up := selfupdate.New(exe, dir, "v0.9.0")
	up.BaseURL, up.HTTP = srv.URL, srv.Client()
	up.RunVersion = func(_ context.Context, p string) (string, error) { return "v0.9.1", nil }

	// Not the helper copy (an elevated agent running the table in-process,
	// or a task pointed somewhere else): refused, nothing touched.
	var re *maint.RefusedError
	if _, err := runHelperUpdate(context.Background(), filepath.Join(dir, "lattice-host.exe"), exe, dir, "v0.9.0", "v0.9.1", up); !errors.As(err, &re) {
		t.Errorf("outside the helper = %v", err)
	}
	if _, err := runHelperUpdate(context.Background(), exe, "", dir, "v0.9.0", "v0.9.1", up); !errors.As(err, &re) {
		t.Errorf("no helper location = %v", err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "OLD helper" {
		t.Fatal("refused update touched the helper")
	}

	out, err := runHelperUpdate(context.Background(), exe, exe, dir, "v0.9.0", "v0.9.1", up)
	if err != nil || string(out) != `{"from":"v0.9.0","to":"v0.9.1","updated":true}` {
		t.Fatalf("update = %s %v", out, err)
	}
	if b, _ := os.ReadFile(exe); string(b) != body || maint.ReadHelperVersion(dir) != "v0.9.1" {
		t.Errorf("exe %q, version %q", b, maint.ReadHelperVersion(dir))
	}
}
