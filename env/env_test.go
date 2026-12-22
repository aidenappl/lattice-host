package env

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadDefaultsAndOverrides(t *testing.T) {
	dir := t.TempDir()
	c, err := Load(filepath.Join(dir, "missing.yaml"))
	if !errors.Is(err, fs.ErrNotExist) || c.Intervals.Metrics.D() != 15*time.Second || len(c.WritableModules) != 0 {
		t.Fatalf("defaults = %+v, %v", c, err)
	}
	p := filepath.Join(dir, "host.yaml")
	_ = os.WriteFile(p, []byte("api_url: https://lattice-api.appleby.cloud\nintervals:\n  capacity: 2m\n"), 0o600)
	c, err = Load(p)
	if err != nil || c.Intervals.Capacity.D() != 2*time.Minute || c.Intervals.Health.D() != 15*time.Minute || c.WritableModules == nil {
		t.Fatalf("override = %+v, %v", c, err)
	}
	if c.Writable("hyperv") {
		t.Error("a module is writable by default")
	}
}

func TestValidate(t *testing.T) {
	p := filepath.Join(t.TempDir(), "host.yaml")
	_ = os.WriteFile(p, []byte("writable_modules: [hyperv, shell]\nintervals:\n  metrics: 1s\n"), 0o600)
	if _, err := Load(p); err == nil {
		t.Fatal("unknown module and a 1s metrics interval were accepted")
	}
}

func TestSaveRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "host.yaml")
	c := Defaults()
	c.APIURL, c.ServerID, c.WritableModules = "https://x", 7, []string{"hyperv"}
	if err := Save(p, c); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil || got.ServerID != 7 || !got.Writable("hyperv") || got.Intervals.Updates.D() != 6*time.Hour {
		t.Fatalf("%+v %v", got, err)
	}
}
