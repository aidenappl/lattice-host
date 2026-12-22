package seed

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

// readDir walks one volume descriptor's root directory and returns
// name -> contents, reading names as Joliet (UCS-2) or plain ISO 9660.
func readDir(t *testing.T, img []byte, vd int, joliet bool) map[string]string {
	t.Helper()
	d := img[vd*sector:]
	rootLBA := binary.LittleEndian.Uint32(d[156+2:])
	dir := img[int(rootLBA)*sector : int(rootLBA+1)*sector]
	out := map[string]string{}
	for off := 0; off < len(dir) && dir[off] != 0; off += int(dir[off]) {
		r := dir[off:]
		nl := int(r[32])
		name := r[33 : 33+nl]
		if nl == 1 && name[0] <= 1 {
			continue
		}
		s := string(name)
		if joliet {
			u := make([]uint16, nl/2)
			for i := range u {
				u[i] = binary.BigEndian.Uint16(name[2*i:])
			}
			s = string(utf16.Decode(u))
		}
		lba := binary.LittleEndian.Uint32(r[2:])
		size := binary.LittleEndian.Uint32(r[10:])
		out[s] = string(img[int(lba)*sector : int(lba)*sector+int(size)])
	}
	return out
}

func TestWriteISO(t *testing.T) {
	var b bytes.Buffer
	f := Files{UserData: []byte("#cloud-config\nhostname: lattice-vm-12\n"), MetaData: []byte("instance-id: lattice-vm-12\n"),
		NetworkConfig: []byte("version: 2\n")}
	if err := WriteISO(&b, f, time.Date(2026, 12, 22, 1, 2, 3, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	img := b.Bytes()
	if len(img)%sector != 0 || string(img[16*sector+1:16*sector+6]) != "CD001" || img[18*sector] != 255 {
		t.Fatal("bad descriptors")
	}
	if got := strings.TrimSpace(string(img[16*sector+40 : 16*sector+72])); got != "CIDATA" {
		t.Errorf("primary label %q", got)
	}
	if string(img[17*sector+88:17*sector+91]) != "%/E" {
		t.Error("no Joliet escape sequence")
	}
	j := readDir(t, img, 17, true)
	if j["user-data"] != string(f.UserData) || j["meta-data"] != string(f.MetaData) || j["network-config"] != string(f.NetworkConfig) {
		t.Errorf("joliet = %v", j)
	}
	p := readDir(t, img, 16, false)
	if p["USERDATA.;1"] != string(f.UserData) || len(p) != 3 {
		t.Errorf("primary = %v", p)
	}
}

func TestWriteISORequiresUserAndMetaData(t *testing.T) {
	if err := WriteISO(&bytes.Buffer{}, Files{UserData: []byte("x")}, time.Now()); err == nil {
		t.Fatal("want error without meta-data")
	}
}
