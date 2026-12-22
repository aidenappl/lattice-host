// Package imagestore is the host's golden image registry (APL-928):
// <dir>\images\<name>\manifest.json plus the VHDX it names. vm_create clones
// from it and host_capacity reports it.
package imagestore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/aidenappl/lattice-host/protocol"
)

// Keep is how many image files are kept per name: the current one and the
// one before it (clones are full copies, so older files are never in use).
const Keep = 2

var reName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
var reVersion = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// ImportOptions describe one import.
type ImportOptions struct {
	Name    string
	OS      string
	Version string
	BuiltAt time.Time
	// Progress, when set, gets bytes copied so far.
	Progress func(done, total int64)
}

// Import copies src into the registry, hashing it on the way, and makes it
// the image's current version. An interrupted import leaves only a
// .partial file and the previous manifest untouched.
func Import(dir, src string, o ImportOptions) (protocol.Image, error) {
	if !reName.MatchString(o.Name) {
		return protocol.Image{}, fmt.Errorf("name %q: use lowercase letters, digits and dashes", o.Name)
	}
	if !strings.EqualFold(filepath.Ext(src), ".vhdx") {
		return protocol.Image{}, errors.New("only .vhdx images can be imported")
	}
	fi, err := os.Stat(src)
	if err != nil {
		return protocol.Image{}, err
	}
	if o.BuiltAt.IsZero() {
		o.BuiltAt = fi.ModTime()
	}
	if o.Version == "" {
		o.Version = o.BuiltAt.UTC().Format("2006.01.02")
	}
	if !reVersion.MatchString(o.Version) {
		return protocol.Image{}, fmt.Errorf("version %q is not a plain version string", o.Version)
	}
	imgDir := filepath.Join(dir, "images", o.Name)
	if err := os.MkdirAll(imgDir, 0o750); err != nil {
		return protocol.Image{}, err
	}
	dst := filepath.Join(imgDir, o.Name+"-"+o.Version+".vhdx")
	sum, n, err := copyHash(src, dst+".partial", fi.Size(), o.Progress)
	if err != nil {
		_ = os.Remove(dst + ".partial")
		return protocol.Image{}, err
	}
	if err := os.Rename(dst+".partial", dst); err != nil {
		return protocol.Image{}, err
	}
	built := o.BuiltAt.UTC()
	img := protocol.Image{Name: o.Name, OS: o.OS, Version: o.Version, Path: dst, SHA256: sum, SizeBytes: n, BuiltAt: &built}
	if err := writeManifest(imgDir, img); err != nil {
		return protocol.Image{}, err
	}
	prune(imgDir, dst)
	return img, nil
}

// List returns every registered image, sorted by name.
func List(dir string) []protocol.Image {
	out := []protocol.Image{}
	ms, _ := filepath.Glob(filepath.Join(dir, "images", "*", "manifest.json"))
	for _, m := range ms {
		if img, err := Read(filepath.Dir(m)); err == nil {
			out = append(out, img)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Read loads one image folder's manifest.
func Read(imgDir string) (protocol.Image, error) {
	var img protocol.Image
	b, err := os.ReadFile(filepath.Join(imgDir, "manifest.json"))
	if err != nil {
		return img, err
	}
	if err := json.Unmarshal(b, &img); err != nil {
		return img, err
	}
	if img.Name == "" || img.Path == "" {
		return img, errors.New("manifest without name or path")
	}
	return img, nil
}

// Verify re-hashes an image's file against its manifest.
func Verify(img protocol.Image) error {
	f, err := os.Open(img.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, make([]byte, 4<<20)); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != img.SHA256 {
		return fmt.Errorf("%s: sha256 %s, manifest says %s", img.Path, got, img.SHA256)
	}
	return nil
}

func writeManifest(imgDir string, img protocol.Image) error {
	b, _ := json.MarshalIndent(img, "", "  ")
	tmp := filepath.Join(imgDir, "manifest.json.tmp")
	if err := os.WriteFile(tmp, append(b, '\n'), 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(imgDir, "manifest.json"))
}

// prune drops all but the Keep newest .vhdx files, never the current one.
func prune(imgDir, current string) {
	files, _ := filepath.Glob(filepath.Join(imgDir, "*.vhdx"))
	type f struct {
		path string
		mod  time.Time
	}
	var all []f
	for _, p := range files {
		if p == current {
			continue
		}
		if fi, err := os.Stat(p); err == nil {
			all = append(all, f{p, fi.ModTime()})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].mod.After(all[j].mod) })
	for i, x := range all {
		if i >= Keep-1 {
			_ = os.Remove(x.path)
		}
	}
}

func copyHash(src, dst string, total int64, progress func(int64, int64)) (string, int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	buf := make([]byte, 4<<20)
	var n int64
	for {
		k, rerr := in.Read(buf)
		if k > 0 {
			h.Write(buf[:k])
			if _, err := out.Write(buf[:k]); err != nil {
				out.Close()
				return "", n, err
			}
			n += int64(k)
			if progress != nil {
				progress(n, total)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			out.Close()
			return "", n, rerr
		}
	}
	if err := out.Close(); err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
