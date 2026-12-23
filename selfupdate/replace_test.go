package selfupdate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The SYSTEM helper updating its protected copy: only a genuine release,
// verified, never a downgrade.
func TestReplaceWithRelease(t *testing.T) {
	r := newRig(t, "NEW binary", sum("NEW binary"))
	exe := filepath.Join(t.TempDir(), "lattice-host-maint.exe")
	_ = os.WriteFile(exe, []byte("OLD"), 0o755)
	run := r.u.RunVersion
	ctx := context.Background()

	updated, err := ReplaceWithRelease(ctx, r.u.HTTP, r.u.BaseURL, exe, "v0.0.6", "v0.0.7", run)
	if err != nil || !updated || content(t, exe) != "NEW binary" || content(t, exe+".old") != "OLD" {
		t.Fatalf("update = %v %v, exe %q", updated, err, content(t, exe))
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(exe), "lattice-host-maint.new.exe")); !errors.Is(err, os.ErrNotExist) {
		t.Error("staged file left")
	}
	// Same version: nothing to do, nothing downloaded.
	if updated, err := ReplaceWithRelease(ctx, r.u.HTTP, "http://127.0.0.1:1", exe, "v0.0.7", "v0.0.7", run); err != nil || updated {
		t.Errorf("noop = %v %v", updated, err)
	}
	var fe *FetchError
	if _, err := ReplaceWithRelease(ctx, r.u.HTTP, r.u.BaseURL, exe, "v0.0.8", "v0.0.7", run); !errors.As(err, &fe) || fe.Code != ErrDowngrade {
		t.Errorf("downgrade = %v", err)
	}
	if _, err := ReplaceWithRelease(ctx, r.u.HTTP, r.u.BaseURL, exe, "v0.0.6", "../v0.0.7", run); !errors.As(err, &fe) {
		t.Errorf("bad version = %v", err)
	}
}

func TestReplaceWithReleaseRefusesUnverified(t *testing.T) {
	for name, tc := range map[string]struct {
		body, sum string
		code      string
		reports   string
	}{
		"checksum":       {"EVIL", sum("NEW binary"), ErrChecksum, "v0.0.7"},
		"version output": {"NEW binary", sum("NEW binary"), ErrVersionMismatch, "v0.0.6"},
	} {
		r := newRig(t, tc.body, tc.sum)
		exe := filepath.Join(t.TempDir(), "lattice-host-maint.exe")
		_ = os.WriteFile(exe, []byte("OLD"), 0o755)
		run := func(context.Context, string) (string, error) { return tc.reports, nil }
		var fe *FetchError
		if _, err := ReplaceWithRelease(context.Background(), r.u.HTTP, r.u.BaseURL, exe, "v0.0.6", "v0.0.7", run); !errors.As(err, &fe) || fe.Code != tc.code {
			t.Errorf("%s: err %v", name, err)
		}
		if content(t, exe) != "OLD" {
			t.Errorf("%s: the helper was replaced", name)
		}
		entries, _ := os.ReadDir(filepath.Dir(exe))
		if len(entries) != 1 {
			t.Errorf("%s: left %v", name, entries)
		}
	}
}
