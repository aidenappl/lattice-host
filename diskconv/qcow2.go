// Package diskconv turns Ubuntu's qcow2 cloud image into a fixed VHD that
// Hyper-V's Convert-VHD accepts, so the golden-image build needs no
// third-party qemu-img on the host (APL-928). It reads qcow2 v2/v3 without a
// backing file or encryption, with zlib (deflate) compressed clusters, which
// is what cloud-images.ubuntu.com publishes.
package diskconv

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

const (
	l2Compressed = uint64(1) << 62
	l2ZeroFlag   = uint64(1)
	offsetMask   = uint64(0x00fffffffffffe00) // bits 9-55
)

type qcow2 struct {
	r           io.ReaderAt
	clusterBits uint32
	size        uint64
	l1          []uint64
}

func openQcow2(r io.ReaderAt) (*qcow2, error) {
	h := make([]byte, 112)
	if _, err := r.ReadAt(h, 0); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	be := binary.BigEndian
	if !bytes.Equal(h[:4], []byte("QFI\xfb")) {
		return nil, errors.New("not a qcow2 image")
	}
	version := be.Uint32(h[4:])
	if version != 2 && version != 3 {
		return nil, fmt.Errorf("qcow2 version %d is not supported", version)
	}
	if be.Uint64(h[8:]) != 0 {
		return nil, errors.New("qcow2 images with a backing file are not supported")
	}
	if be.Uint32(h[32:]) != 0 {
		return nil, errors.New("encrypted qcow2 images are not supported")
	}
	if version == 3 {
		if inc := be.Uint64(h[72:]); inc&^uint64(1) != 0 { // bit 0 (dirty refcounts) does not matter to a reader
			return nil, fmt.Errorf("qcow2 incompatible features %#x are not supported", inc)
		}
		if hl := be.Uint32(h[100:]); hl > 104 && h[104] != 0 {
			return nil, errors.New("qcow2 compression type is not zlib")
		}
	}
	q := &qcow2{r: r, clusterBits: be.Uint32(h[20:]), size: be.Uint64(h[24:])}
	if q.clusterBits < 9 || q.clusterBits > 21 {
		return nil, fmt.Errorf("qcow2 cluster_bits %d out of range", q.clusterBits)
	}
	l1 := make([]byte, 8*int(be.Uint32(h[36:])))
	if _, err := r.ReadAt(l1, int64(be.Uint64(h[40:]))); err != nil {
		return nil, fmt.Errorf("qcow2 L1 table: %w", err)
	}
	for i := 0; i < len(l1); i += 8 {
		q.l1 = append(q.l1, be.Uint64(l1[i:]))
	}
	return q, nil
}

// writeRaw writes the guest disk to w at offset 0; unallocated and zero
// clusters are skipped (w must read back zeros there, e.g. a new file).
func (q *qcow2) writeRaw(w io.WriterAt) error {
	cs := uint64(1) << q.clusterBits
	perL2 := cs / 8
	l2 := make([]byte, cs)
	buf := make([]byte, cs)
	for i, e := range q.l1 {
		off := e & offsetMask
		if off == 0 {
			continue
		}
		if _, err := q.r.ReadAt(l2, int64(off)); err != nil {
			return fmt.Errorf("L2 table %d: %w", i, err)
		}
		for j := uint64(0); j < perL2; j++ {
			guest := (uint64(i)*perL2 + j) * cs
			if guest >= q.size {
				return nil
			}
			ent := binary.BigEndian.Uint64(l2[j*8:])
			n := min(cs, q.size-guest)
			switch {
			case ent&l2Compressed != 0:
				if err := q.readCompressed(ent, buf); err != nil {
					return fmt.Errorf("cluster at %d: %w", guest, err)
				}
			case ent&l2ZeroFlag != 0 || ent&offsetMask == 0:
				continue
			default:
				if _, err := q.r.ReadAt(buf[:n], int64(ent&offsetMask)); err != nil {
					return fmt.Errorf("cluster at %d: %w", guest, err)
				}
			}
			if isZero(buf[:n]) {
				continue
			}
			if _, err := w.WriteAt(buf[:n], int64(guest)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (q *qcow2) readCompressed(ent uint64, out []byte) error {
	x := 62 - (q.clusterBits - 8)
	off := ent & (uint64(1)<<x - 1)
	sectors := (ent>>x)&(uint64(1)<<(62-x)-1) + 1
	comp := make([]byte, sectors*512-(off&511))
	n, err := q.r.ReadAt(comp, int64(off))
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if _, err := io.ReadFull(flate.NewReader(bytes.NewReader(comp[:n])), out); err != nil {
		return fmt.Errorf("inflate: %w", err)
	}
	return nil
}

func isZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// Qcow2ToVHD converts in (qcow2) to out, a fixed VHD (raw disk + footer).
func Qcow2ToVHD(in, out string) error {
	f, err := os.Open(in)
	if err != nil {
		return err
	}
	defer f.Close()
	q, err := openQcow2(f)
	if err != nil {
		return err
	}
	size := (q.size + 511) &^ 511
	tmp := out + ".part"
	o, err := os.Create(tmp)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := o.Truncate(int64(size)); err != nil { // sparse where the OS allows
		o.Close()
		return err
	}
	if err := q.writeRaw(o); err != nil {
		o.Close()
		return err
	}
	if _, err := o.WriteAt(vhdFooter(size, randomID()), int64(size)); err != nil {
		o.Close()
		return err
	}
	if err := o.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, out)
}
