package rsrc

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

const testManifest = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0"/>
`

func TestObject(t *testing.T) {
	f, err := pe.NewFile(bytes.NewReader(Manifest([]byte(testManifest))))
	if err != nil {
		t.Fatal(err)
	}
	if f.Machine != pe.IMAGE_FILE_MACHINE_AMD64 || len(f.Sections) != 1 || len(f.COFFSymbols) != 1 {
		t.Fatalf("machine %#x, %d sections, %d symbols", f.Machine, len(f.Sections), len(f.COFFSymbols))
	}
	s := f.Sections[0]
	if s.Name != ".rsrc" || s.Characteristics != pe.IMAGE_SCN_CNT_INITIALIZED_DATA|pe.IMAGE_SCN_MEM_READ {
		t.Fatalf("section %q, %#x", s.Name, s.Characteristics)
	}
	if len(s.Relocs) != 1 || s.Relocs[0].Type != relAMD64Addr32NB || s.Relocs[0].SymbolTableIndex != 0 {
		t.Fatalf("relocations %+v", s.Relocs)
	}
	sym := f.COFFSymbols[0]
	if name, _ := sym.FullName(f.StringTable); name != ".rsrc" || sym.SectionNumber != 1 || sym.StorageClass != symClassStatic {
		t.Fatalf("symbol %+v", sym)
	}
	data, err := s.Data()
	if err != nil {
		t.Fatal(err)
	}
	// In the object, the data entry's address is relative to the section.
	got, err := resource(data, 0)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != testManifest {
		t.Errorf("manifest %q", got)
	}
}

// TestLinked links the object into a Windows program and reads the
// manifest back from the program, as Windows does.
func TestLinked(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a program")
	}
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	dir := t.TempDir()
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.org/m\n\ngo 1.22\n")
	write("main.go", "package main\n\nfunc main() {}\n")
	if err := os.WriteFile(filepath.Join(dir, "rsrc_windows_amd64.syso"), Manifest([]byte(testManifest)), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), goTool, "build", "-o", "m.exe", ".") //nolint:gosec // the go command
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	f, err := pe.Open(filepath.Join(dir, "m.exe"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	oh, ok := f.OptionalHeader.(*pe.OptionalHeader64)
	if !ok {
		t.Fatal("not a 64-bit program")
	}
	dd := oh.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_RESOURCE]
	var rs *pe.Section
	for _, s := range f.Sections {
		if s.VirtualAddress == dd.VirtualAddress {
			rs = s
		}
	}
	if rs == nil || dd.Size == 0 {
		t.Fatalf("no resource section at %#x", dd.VirtualAddress)
	}
	data, err := rs.Data()
	if err != nil {
		t.Fatal(err)
	}
	got, err := resource(data, rs.VirtualAddress)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != testManifest {
		t.Errorf("manifest %q", got)
	}
}

// resource follows the first entry of each directory to the data, as at
// base in the image.
func resource(sect []byte, base uint32) ([]byte, error) {
	le := binary.LittleEndian
	at := uint32(0)
	for _, want := range []uint32{rtManifest, manifestID, langEnUS} {
		if n := le.Uint16(sect[at+14:]); n != 1 {
			return nil, fmt.Errorf("directory at %d has %d entries", at, n)
		}
		if id := le.Uint32(sect[at+16:]); id != want {
			return nil, fmt.Errorf("entry %d, not %d", id, want)
		}
		at = le.Uint32(sect[at+20:]) &^ subdirectory
	}
	rva, size := le.Uint32(sect[at:]), le.Uint32(sect[at+4:])
	off := rva - base
	if int(off)+int(size) > len(sect) {
		return nil, fmt.Errorf("data at %#x, %d bytes, past the section", rva, size)
	}
	return sect[off : off+size], nil
}

// find looks a resource up by type and ID, as Windows does, as at base in the
// image.
func find(sect []byte, base uint32, typ, id uint16) ([]byte, error) {
	le := binary.LittleEndian
	at := uint32(0)
	for _, want := range []uint32{uint32(typ), uint32(id), langEnUS} {
		n := uint32(le.Uint16(sect[at+14:]))
		next := uint32(0)
		prev := int64(-1)
		for i := range n {
			e := at + 16 + 8*i
			got := le.Uint32(sect[e:])
			if int64(got) <= prev {
				return nil, fmt.Errorf("entries at %d are not in order", at)
			}
			prev = int64(got)
			if got == want {
				next = le.Uint32(sect[e+4:]) &^ subdirectory
			}
		}
		if next == 0 {
			return nil, fmt.Errorf("no entry %d at %d", want, at)
		}
		at = next
	}
	rva, size := le.Uint32(sect[at:]), le.Uint32(sect[at+4:])
	if rva%8 != 0 {
		return nil, fmt.Errorf("data at %#x", rva)
	}
	off := rva - base
	if int(off)+int(size) > len(sect) {
		return nil, fmt.Errorf("data at %#x, %d bytes, past the section", rva, size)
	}
	return sect[off : off+size], nil
}

// testICO is an .ico file with two images, which need not be pictures here.
func testICO() []byte {
	le := binary.LittleEndian
	images := [][]byte{[]byte("sixteen"), []byte("thirty-two!")}
	b := make([]byte, 6+16*len(images))
	le.PutUint16(b[2:], 1)
	le.PutUint16(b[4:], uint16(len(images)))
	for i, img := range images {
		e := b[6+16*i:]
		e[0], e[1] = byte(16*(i+1)), byte(16*(i+1))
		le.PutUint16(e[4:], 1)
		le.PutUint16(e[6:], 32)
		le.PutUint32(e[8:], uint32(len(img)))
		le.PutUint32(e[12:], uint32(len(b)))
		b = append(b, img...)
	}
	return b
}

func TestIcon(t *testing.T) {
	rs, next, err := Icon(101, 5, testICO())
	if err != nil {
		t.Fatal(err)
	}
	if next != 7 || len(rs) != 3 {
		t.Fatalf("next %d, %d resources", next, len(rs))
	}
	if rs[0].Type != TypeIcon || rs[0].ID != 5 || string(rs[0].Data) != "sixteen" ||
		rs[1].ID != 6 || string(rs[1].Data) != "thirty-two!" {
		t.Errorf("images %+v", rs[:2])
	}
	g := rs[2]
	le := binary.LittleEndian
	if g.Type != TypeGroupIcon || g.ID != 101 || len(g.Data) != 6+14*2 || le.Uint16(g.Data[4:]) != 2 {
		t.Fatalf("group %+v", g)
	}
	if g.Data[6] != 16 || le.Uint16(g.Data[6+12:]) != 5 || g.Data[20] != 32 || le.Uint16(g.Data[20+12:]) != 6 ||
		le.Uint32(g.Data[20+8:]) != uint32(len("thirty-two!")) {
		t.Errorf("group entries % x", g.Data)
	}
	for _, bad := range [][]byte{nil, []byte("not an icon"), testICO()[:20], append(testICO()[:6:6], make([]byte, 16)...)} {
		if _, _, err := Icon(1, 1, bad); err == nil {
			t.Errorf("Icon(% x) took it", bad)
		}
	}
	short := testICO()
	le.PutUint32(short[6+16+12:], uint32(len(short)))
	if _, _, err := Icon(1, 1, short); err == nil {
		t.Error("an image past the end")
	}
}

// Several resources, linked into a program, are found by type and ID.
func TestObjectLinked(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a program")
	}
	icon, _, err := Icon(101, 1, testICO())
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := Icon(7, 3, testICO())
	if err != nil {
		t.Fatal(err)
	}
	rs := append(append(icon, other...), Resource{Type: TypeManifest, ID: manifestID, Data: []byte(testManifest)})
	sect, base := linked(t, Object(rs))
	for _, r := range rs {
		got, err := find(sect, base, r.Type, r.ID)
		if err != nil {
			t.Fatalf("type %d, ID %d: %v", r.Type, r.ID, err)
		}
		if !bytes.Equal(got, r.Data) {
			t.Errorf("type %d, ID %d: %q", r.Type, r.ID, got)
		}
	}
}

// linked links an object into a Windows program, and returns the program's
// resource section and its address.
func linked(t *testing.T, obj []byte) ([]byte, uint32) {
	t.Helper()
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	dir := t.TempDir()
	write := func(name string, data []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", []byte("module example.org/m\n\ngo 1.22\n"))
	write("main.go", []byte("package main\n\nfunc main() {}\n"))
	write("rsrc_windows_amd64.syso", obj)
	cmd := exec.CommandContext(t.Context(), goTool, "build", "-o", "m.exe", ".") //nolint:gosec // the go command
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	f, err := pe.Open(filepath.Join(dir, "m.exe"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	oh, ok := f.OptionalHeader.(*pe.OptionalHeader64)
	if !ok {
		t.Fatal("not a 64-bit program")
	}
	dd := oh.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_RESOURCE]
	for _, s := range f.Sections {
		if s.VirtualAddress == dd.VirtualAddress && dd.Size != 0 {
			data, err := s.Data()
			if err != nil {
				t.Fatal(err)
			}
			return data, s.VirtualAddress
		}
	}
	t.Fatalf("no resource section at %#x", dd.VirtualAddress)
	return nil, 0
}
