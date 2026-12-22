package imagestore

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestImportListVerifyPrune(t *testing.T) {
	dir, src := t.TempDir(), t.TempDir()
	built := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	var paths []string
	for i, v := range []string{"2026.10.01", "2026.11.01", "2026.12.01"} {
		f := filepath.Join(src, "ubuntu-2404.vhdx")
		body := []byte("disk " + v)
		_ = os.WriteFile(f, body, 0o644)
		img, err := Import(dir, f, ImportOptions{Name: "ubuntu-2404", OS: "Ubuntu 24.04 LTS", Version: v, BuiltAt: built})
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(body)
		if img.SHA256 != hex.EncodeToString(sum[:]) || img.SizeBytes != int64(len(body)) || img.Version != v || !img.BuiltAt.Equal(built) {
			t.Fatalf("import %d = %+v", i, img)
		}
		if err := Verify(img); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, img.Path)
		// Distinct mtimes for prune ordering.
		_ = os.Chtimes(img.Path, built.Add(time.Duration(i)*time.Hour), built.Add(time.Duration(i)*time.Hour))
	}
	imgs := List(dir)
	if len(imgs) != 1 || imgs[0].Path != paths[2] {
		t.Fatalf("list = %+v", imgs)
	}
	if _, err := os.Stat(paths[0]); !os.IsNotExist(err) {
		t.Error("oldest image not pruned")
	}
	if _, err := os.Stat(paths[1]); err != nil {
		t.Error("previous image pruned; Keep is 2")
	}
	_ = os.WriteFile(paths[2], []byte("tampered"), 0o644)
	if Verify(imgs[0]) == nil {
		t.Error("Verify missed a changed file")
	}
}

func TestImportRejects(t *testing.T) {
	dir, src := t.TempDir(), t.TempDir()
	vhd := filepath.Join(src, "x.vhd")
	_ = os.WriteFile(vhd, []byte("x"), 0o644)
	vhdx := filepath.Join(src, "x.vhdx")
	_ = os.WriteFile(vhdx, []byte("x"), 0o644)
	for _, o := range []struct {
		src string
		o   ImportOptions
	}{
		{vhd, ImportOptions{Name: "ok"}},
		{vhdx, ImportOptions{Name: "../evil"}},
		{vhdx, ImportOptions{Name: "Upper"}},
		{vhdx, ImportOptions{Name: "ok", Version: `..\x`}},
	} {
		if _, err := Import(dir, o.src, o.o); err == nil {
			t.Errorf("Import(%s, %+v) accepted", o.src, o.o)
		}
	}
	img, err := Import(dir, vhdx, ImportOptions{Name: "ok"})
	if err != nil || img.Version == "" {
		t.Errorf("default version: %+v %v", img, err)
	}
}
