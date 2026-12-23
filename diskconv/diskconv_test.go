package diskconv

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// buildQcow2: 64 KiB clusters, guest = [plain cluster][compressed cluster][hole][partial last cluster].
func buildQcow2(t *testing.T, plain, comp []byte) []byte {
	const cb, cs = 16, 1 << 16
	size := uint64(3*cs + 4096)
	img := make([]byte, 6*cs)
	be := binary.BigEndian
	copy(img, "QFI\xfb")
	be.PutUint32(img[4:], 3)
	be.PutUint32(img[20:], cb)
	be.PutUint64(img[24:], size)
	be.PutUint32(img[36:], 1)    // l1_size
	be.PutUint64(img[40:], 1*cs) // l1 offset
	be.PutUint32(img[100:], 104)
	be.PutUint64(img[1*cs:], 2*cs|1<<63) // L1[0] -> L2
	copy(img[3*cs:], plain)
	be.PutUint64(img[2*cs:], 3*cs|1<<63)
	var z bytes.Buffer
	fw, _ := flate.NewWriter(&z, flate.BestCompression)
	_, _ = fw.Write(comp)
	_ = fw.Close()
	off := uint64(4*cs + 512 + 100) // unaligned, as qemu packs them
	copy(img[off:], z.Bytes())
	x := uint64(62 - (cb - 8))
	sectors := (off+uint64(z.Len())+511)/512 - off/512
	be.PutUint64(img[2*cs+8:], 1<<62|(sectors-1)<<x|off)
	// cluster 2: unallocated; cluster 3: the v3 zero flag
	be.PutUint64(img[2*cs+24:], 1)
	return img
}

func TestQcow2ToVHD(t *testing.T) {
	dir := t.TempDir()
	plain := bytes.Repeat([]byte("lattice!"), 1<<13)
	comp := bytes.Repeat([]byte{0xab, 0xcd, 0, 0}, 1<<14)
	in, out := filepath.Join(dir, "a.qcow2"), filepath.Join(dir, "a.vhd")
	if err := os.WriteFile(in, buildQcow2(t, plain, comp), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Qcow2ToVHD(in, out); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	size := 3<<16 + 4096
	if len(b) != size+512 {
		t.Fatalf("len = %d", len(b))
	}
	if !bytes.Equal(b[:1<<16], plain) || !bytes.Equal(b[1<<16:2<<16], comp) || !isZero(b[2<<16:size]) {
		t.Error("guest data mismatch")
	}
	f := b[size:]
	if string(f[:8]) != "conectix" || binary.BigEndian.Uint64(f[48:]) != uint64(size) || binary.BigEndian.Uint32(f[60:]) != 2 {
		t.Errorf("footer = % x", f[:64])
	}
	var sum uint32
	for i, c := range f {
		if i < 64 || i >= 68 {
			sum += uint32(c)
		}
	}
	if ^sum != binary.BigEndian.Uint32(f[64:]) {
		t.Error("bad footer checksum")
	}
}

func TestRejects(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x")
	_ = os.WriteFile(p, []byte("not an image at all, just some bytes padding padding padding padding padding padding padding padding padding padding"), 0o600)
	if err := Qcow2ToVHD(p, p+".vhd"); err == nil {
		t.Error("accepted a non-qcow2 file")
	}
	img := buildQcow2(t, nil, []byte{1})
	binary.BigEndian.PutUint64(img[8:], 4096) // backing file
	_ = os.WriteFile(p, img, 0o600)
	if err := Qcow2ToVHD(p, p+".vhd"); err == nil {
		t.Error("accepted a backing file")
	}
}

// With qemu-img installed, round-trip a real compressed qcow2 it wrote.
func TestQemuImgRoundTrip(t *testing.T) {
	qi, err := exec.LookPath("qemu-img")
	if err != nil {
		t.Skip("qemu-img not installed")
	}
	dir := t.TempDir()
	raw := make([]byte, 5<<20)
	for i := range raw {
		if (i/4096)%3 != 0 {
			raw[i] = byte(i * 7)
		}
	}
	rp, qp, vp := filepath.Join(dir, "r.img"), filepath.Join(dir, "q.qcow2"), filepath.Join(dir, "v.vhd")
	_ = os.WriteFile(rp, raw, 0o600)
	if b, err := exec.Command(qi, "convert", "-c", "-f", "raw", "-O", "qcow2", rp, qp).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, b)
	}
	if err := Qcow2ToVHD(qp, vp); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(vp)
	if !bytes.Equal(b[:len(raw)], raw) {
		t.Error("round trip mismatch")
	}
}
