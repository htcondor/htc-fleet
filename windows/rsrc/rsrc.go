// Package rsrc writes a COFF object with a Windows application manifest as
// its one resource. Named rsrc_windows_amd64.syso in a main package, go build
// links it into the program's .rsrc section, where Windows reads the manifest
// when the program starts.
package rsrc

import (
	"encoding/binary"
)

const (
	machineAMD64     = 0x8664
	relAMD64Addr32NB = 3 // IMAGE_REL_AMD64_ADDR32NB: an address relative to the image
	rtManifest       = 24
	manifestID       = 1 // CREATEPROCESS_MANIFEST_RESOURCE_ID
	langEnUS         = 0x0409

	fileHeaderSize    = 20
	sectionHeaderSize = 40
	relocSize         = 10
	symbolSize        = 18

	scnInitializedData = 0x00000040
	scnMemRead         = 0x40000000
	symClassStatic     = 3
	subdirectory       = 0x80000000
)

// Manifest returns a COFF object for amd64 whose .rsrc section holds
// manifest as resource 1 of type RT_MANIFEST.
func Manifest(manifest []byte) []byte {
	// The section: three directories (type, name, language), each with one
	// entry, then the data entry, then the manifest.
	const dataEntry = 3 * (16 + 8)
	const data = dataEntry + 16
	sect := make([]byte, data+len(manifest))
	dir := func(at int, id, to uint32) {
		binary.LittleEndian.PutUint16(sect[at+14:], 1) // NumberOfIdEntries
		binary.LittleEndian.PutUint32(sect[at+16:], id)
		binary.LittleEndian.PutUint32(sect[at+20:], to)
	}
	dir(0, rtManifest, subdirectory|24)
	dir(24, manifestID, subdirectory|48)
	dir(48, langEnUS, dataEntry)
	// OffsetToData is an address in the image: the linker adds the
	// section's, through the relocation below.
	binary.LittleEndian.PutUint32(sect[dataEntry:], data)
	binary.LittleEndian.PutUint32(sect[dataEntry+4:], uint32(len(manifest))) //nolint:gosec // a manifest is small
	copy(sect[data:], manifest)
	for len(sect)%8 != 0 {
		sect = append(sect, 0)
	}

	raw := fileHeaderSize + sectionHeaderSize
	relocs := raw + len(sect)
	symbols := relocs + relocSize
	out := make([]byte, symbols+symbolSize+4)
	le := binary.LittleEndian

	le.PutUint16(out[0:], machineAMD64)
	le.PutUint16(out[2:], 1)               // NumberOfSections
	le.PutUint32(out[8:], uint32(symbols)) //nolint:gosec // PointerToSymbolTable
	le.PutUint32(out[12:], 1)              // NumberOfSymbols
	sh := out[fileHeaderSize:]
	copy(sh[0:8], ".rsrc")
	le.PutUint32(sh[16:], uint32(len(sect))) //nolint:gosec // SizeOfRawData
	le.PutUint32(sh[20:], uint32(raw))       //nolint:gosec // PointerToRawData
	le.PutUint32(sh[24:], uint32(relocs))    //nolint:gosec // PointerToRelocations
	le.PutUint16(sh[32:], 1)                 // NumberOfRelocations
	le.PutUint32(sh[36:], scnInitializedData|scnMemRead)
	copy(out[raw:], sect)

	r := out[relocs:]
	le.PutUint32(r[0:], dataEntry) // where OffsetToData is
	le.PutUint32(r[4:], 0)         // the section's symbol
	le.PutUint16(r[8:], relAMD64Addr32NB)

	s := out[symbols:]
	copy(s[0:8], ".rsrc")
	le.PutUint16(s[12:], 1) // SectionNumber
	s[16] = symClassStatic
	le.PutUint32(out[symbols+symbolSize:], 4) // an empty string table
	return out
}
