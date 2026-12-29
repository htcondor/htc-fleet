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
