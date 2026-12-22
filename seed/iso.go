// Package seed builds the NoCloud seed ISO a new VM boots with: a volume
// labelled CIDATA holding user-data, meta-data and network-config. It is a
// minimal ISO 9660 writer with Joliet names written in Go, so the host needs
// no oscdimg or mkisofs. cloud-init finds the volume by its label and reads
// the Joliet names (ISO 9660 level 1 can't spell "user-data").
package seed

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"
	"unicode/utf16"
)

const sector = 2048

// Files are the seed's contents. NetworkConfig is optional.
type Files struct {
	UserData      []byte
	MetaData      []byte
	NetworkConfig []byte
}

type file struct {
	joliet  string // "user-data"
	primary string // "USERDATA.;1"
	data    []byte
	lba     uint32
}

// Label is the volume label cloud-init looks for.
const Label = "CIDATA"

// WriteISO writes the seed ISO to w.
func WriteISO(w io.Writer, f Files, now time.Time) error {
	if len(f.UserData) == 0 || len(f.MetaData) == 0 {
		return errors.New("seed: user-data and meta-data are required")
	}
	files := []*file{
		{joliet: "meta-data", primary: "METADATA.;1", data: f.MetaData},
		{joliet: "user-data", primary: "USERDATA.;1", data: f.UserData},
	}
	if len(f.NetworkConfig) > 0 {
		files = append(files, &file{joliet: "network-config", primary: "NETWORKC.;1", data: f.NetworkConfig})
	}
	// Directory entries must be sorted by name; both orders agree here.
	sort.Slice(files, func(i, j int) bool { return files[i].joliet < files[j].joliet })

	const (
		lbaPVD, lbaSVD, lbaTerm    = 16, 17, 18
		lbaPathL, lbaPathM         = 19, 20
		lbaJPathL, lbaJPathM       = 21, 22
		lbaRoot, lbaJRoot, lbaData = 23, 24, 25
	)
	next := uint32(lbaData)
	for _, fl := range files {
		fl.lba = next
		next += uint32((len(fl.data) + sector - 1) / sector)
		if len(fl.data) == 0 {
			next++
		}
	}
	total := next
	now = now.UTC()

	img := make([]byte, int(total)*sector)
	put := func(lba int, b []byte) { copy(img[lba*sector:], b) }

	put(lbaRoot, dirSector(files, lbaRoot, false, now))
	put(lbaJRoot, dirSector(files, lbaJRoot, true, now))
	put(lbaPathL, pathTable(lbaRoot, binary.LittleEndian))
	put(lbaPathM, pathTable(lbaRoot, binary.BigEndian))
	put(lbaJPathL, pathTable(lbaJRoot, binary.LittleEndian))
	put(lbaJPathM, pathTable(lbaJRoot, binary.BigEndian))
	put(lbaPVD, volumeDescriptor(false, total, lbaPathL, lbaPathM, lbaRoot, now))
	put(lbaSVD, volumeDescriptor(true, total, lbaJPathL, lbaJPathM, lbaJRoot, now))
	term := make([]byte, sector)
	term[0] = 255
	copy(term[1:], "CD001")
	term[6] = 1
	put(lbaTerm, term)
	for _, fl := range files {
		put(int(fl.lba), fl.data)
	}
	_, err := w.Write(img)
	return err
}

func both16(b []byte, v uint16) {
	binary.LittleEndian.PutUint16(b, v)
	binary.BigEndian.PutUint16(b[2:], v)
}

func both32(b []byte, v uint32) {
	binary.LittleEndian.PutUint32(b, v)
	binary.BigEndian.PutUint32(b[4:], v)
}

func ucs2(s string) []byte {
	var b bytes.Buffer
	for _, r := range utf16.Encode([]rune(s)) {
		_ = binary.Write(&b, binary.BigEndian, r)
	}
	return b.Bytes()
}

func recDate(t time.Time) []byte {
	return []byte{byte(t.Year() - 1900), byte(t.Month()), byte(t.Day()), byte(t.Hour()), byte(t.Minute()), byte(t.Second()), 0}
}

// dirRecord is one ISO 9660 directory record.
func dirRecord(name []byte, lba, size uint32, dir bool, t time.Time) []byte {
	n := 33 + len(name)
	if n%2 == 1 {
		n++
	}
	r := make([]byte, n)
	r[0] = byte(n)
	both32(r[2:], lba)
	both32(r[10:], size)
	copy(r[18:], recDate(t))
	if dir {
		r[25] = 2
	}
	both16(r[28:], 1)
	r[32] = byte(len(name))
	copy(r[33:], name)
	return r
}

func dirSector(files []*file, self int, joliet bool, t time.Time) []byte {
	var b bytes.Buffer
	b.Write(dirRecord([]byte{0}, uint32(self), sector, true, t))
	b.Write(dirRecord([]byte{1}, uint32(self), sector, true, t))
	for _, fl := range files {
		name := []byte(fl.primary)
		if joliet {
			name = ucs2(fl.joliet)
		}
		b.Write(dirRecord(name, fl.lba, uint32(len(fl.data)), false, t))
	}
	return b.Bytes()
}

func pathTable(root int, order binary.ByteOrder) []byte {
	p := make([]byte, 10)
	p[0] = 1
	order.PutUint32(p[2:], uint32(root))
	order.PutUint16(p[6:], 1)
	return p
}

func pad(b []byte, s []byte, fill byte) {
	for i := range b {
		b[i] = fill
	}
	copy(b, s)
}

func vdDate(t time.Time) []byte {
	return []byte(fmt.Sprintf("%04d%02d%02d%02d%02d%02d00\x00", t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second()))
}

func volumeDescriptor(joliet bool, total uint32, pathL, pathM, root int, t time.Time) []byte {
	d := make([]byte, sector)
	d[0] = 1
	if joliet {
		d[0] = 2
	}
	copy(d[1:], "CD001")
	d[6] = 1
	if joliet {
		pad(d[8:40], ucs2("LATTICE"), 0)
		label := ucs2("cidata")
		pad(d[40:72], label, 0)
		for i := len(label); i+1 < 32; i += 2 {
			d[40+i], d[40+i+1] = 0, ' '
		}
		copy(d[88:], "%/E") // UCS-2 level 3
	} else {
		pad(d[8:40], []byte("LATTICE"), ' ')
		pad(d[40:72], []byte(Label), ' ')
	}
	both32(d[80:], total)
	both16(d[120:], 1)
	both16(d[124:], 1)
	both16(d[128:], sector)
	both32(d[132:], 10)
	binary.LittleEndian.PutUint32(d[140:], uint32(pathL))
	binary.BigEndian.PutUint32(d[148:], uint32(pathM))
	copy(d[156:], dirRecord([]byte{0}, uint32(root), sector, true, t))
	fill := byte(' ')
	for _, r := range [][2]int{{190, 318}, {318, 446}, {446, 574}, {574, 702}, {702, 739}, {739, 776}, {776, 813}} {
		if joliet {
			for i := r[0]; i+1 < r[1]; i += 2 {
				d[i], d[i+1] = 0, ' '
			}
		} else {
			pad(d[r[0]:r[1]], nil, fill)
		}
	}
	copy(d[813:], vdDate(t))
	copy(d[830:], vdDate(t))
	copy(d[847:], "0000000000000000\x00")
	copy(d[864:], vdDate(t))
	d[881] = 1
	return d
}
