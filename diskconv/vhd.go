package diskconv

import (
	"crypto/rand"
	"encoding/binary"
	"time"
)

func randomID() [16]byte {
	var id [16]byte
	_, _ = rand.Read(id[:])
	return id
}

// vhdFooter is the 512-byte footer of a fixed VHD of size bytes
// (Microsoft "Virtual Hard Disk Image Format Specification" 1.0).
func vhdFooter(size uint64, id [16]byte) []byte {
	f := make([]byte, 512)
	be := binary.BigEndian
	copy(f, "conectix")
	be.PutUint32(f[8:], 2)           // features: reserved bit
	be.PutUint32(f[12:], 0x00010000) // format version
	be.PutUint64(f[16:], ^uint64(0)) // data offset: none (fixed)
	be.PutUint32(f[24:], uint32(time.Now().Unix()-946684800))
	copy(f[28:], "lhst")
	be.PutUint32(f[32:], 0x00010000)
	copy(f[36:], "Wi2k")
	be.PutUint64(f[40:], size)
	be.PutUint64(f[48:], size)
	c, h, s := chs(size / 512)
	be.PutUint16(f[56:], c)
	f[58], f[59] = h, s
	be.PutUint32(f[60:], 2) // fixed
	copy(f[68:], id[:])
	var sum uint32
	for _, b := range f {
		sum += uint32(b)
	}
	be.PutUint32(f[64:], ^sum)
	return f
}

// chs is the specification's geometry algorithm.
func chs(sectors uint64) (uint16, uint8, uint8) {
	if sectors > 65535*16*255 {
		sectors = 65535 * 16 * 255
	}
	var spt, heads, cth uint64
	if sectors >= 65535*16*63 {
		spt, heads = 255, 16
		cth = sectors / spt
	} else {
		spt = 17
		cth = sectors / spt
		heads = (cth + 1023) / 1024
		if heads < 4 {
			heads = 4
		}
		if cth >= heads*1024 || heads > 16 {
			spt, heads = 31, 16
			cth = sectors / spt
		}
		if cth >= heads*1024 {
			spt, heads = 63, 16
			cth = sectors / spt
		}
	}
	return uint16(cth / heads), uint8(heads), uint8(spt)
}
