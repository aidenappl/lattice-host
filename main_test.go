package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf16"
)

func ucs2(s string) []byte {
	var b []byte
	for _, r := range utf16.Encode([]rune(s)) {
		b = append(b, byte(r>>8), byte(r))
	}
	return b
}

func TestImageSeedISO(t *testing.T) {
	dir := t.TempDir()
	ud, md, nc, out := filepath.Join(dir, "ud"), filepath.Join(dir, "md"), filepath.Join(dir, "nc"), filepath.Join(dir, "seed.iso")
	_ = os.WriteFile(ud, []byte("#cloud-config\nusers: []\n"), 0o600)
	_ = os.WriteFile(md, []byte("instance-id: build-1\n"), 0o600)
	_ = os.WriteFile(nc, []byte("version: 2\n"), 0o600)
	if err := cmdImage([]string{"seed-iso", "--user-data", ud, "--meta-data", md, "--network-config", nc, "--out", out}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	pvd := b[16*2048:]
	if string(pvd[1:6]) != "CD001" || !bytes.HasPrefix(pvd[40:], []byte("CIDATA")) {
		t.Fatalf("not a CIDATA ISO: % x", pvd[:48])
	}
	for _, name := range []string{"user-data", "meta-data", "network-config"} {
		if !bytes.Contains(b, ucs2(name)) {
			t.Errorf("no Joliet %s", name)
		}
	}
	if !bytes.Contains(b, []byte("users: []")) {
		t.Error("user-data body missing")
	}
	if err := cmdImage([]string{"seed-iso", "--user-data", ud, "--out", out}); err == nil {
		t.Error("accepted no meta-data")
	}
}
