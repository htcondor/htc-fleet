// Package rsrc writes a COFF object that holds Windows resources: an
// application manifest, and icons. Named rsrc_windows_amd64.syso in a main
// package, go build links it into the program's .rsrc section, where Windows
// reads the manifest when the program starts, and the program and Explorer
// find its icons.
package rsrc

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Types of resources.
const (
	TypeIcon      = 3  // RT_ICON
	TypeGroupIcon = 14 // RT_GROUP_ICON
	TypeManifest  = 24 // RT_MANIFEST
)

const (
	machineAMD64     = 0x8664
	relAMD64Addr32NB = 3 // IMAGE_REL_AMD64_ADDR32NB: an address relative to the image
	rtManifest       = TypeManifest
	manifestID       = 1 // CREATEPROCESS_MANIFEST_RESOURCE_ID
	langEnUS         = 0x0409

	fileHeaderSize    = 20
	sectionHeaderSize = 40
	relocSize         = 10
	symbolSize        = 18
	dirSize           = 16
	dirEntrySize      = 8
	dataEntrySize     = 16

	scnInitializedData = 0x00000040
	scnMemRead         = 0x40000000
	symClassStatic     = 3
	subdirectory       = 0x80000000
)

// Resource is one resource, in US English.
type Resource struct {
	Type, ID uint16
	Data     []byte
}

// Manifest returns a COFF object for amd64 whose .rsrc section holds
// manifest as resource 1 of type RT_MANIFEST.
func Manifest(manifest []byte) []byte {
	return Object([]Resource{{Type: TypeManifest, ID: manifestID, Data: manifest}})
}

// Object returns a COFF object for amd64 whose .rsrc section holds the
// resources. Two of the same type and ID are a mistake of the caller's.
func Object(resources []Resource) []byte {
	rs := slices.Clone(resources)
	slices.SortFunc(rs, func(a, b Resource) int { return cmp.Or(cmp.Compare(a.Type, b.Type), cmp.Compare(a.ID, b.ID)) })
	var types []uint16
	for _, r := range rs {
		if len(types) == 0 || types[len(types)-1] != r.Type {
			types = append(types, r.Type)
		}
	}
	// The section: the directory of types, then one of IDs for each type,
	// then one of languages for each resource, then the data entries, then
	// the data, each at a multiple of 8.
	at := dirSize + dirEntrySize*len(types)
	idDirs := make([]int, len(types))
	for i, t := range types {
		idDirs[i] = at
		at += dirSize + dirEntrySize*count(rs, t)
	}
	langDirs := at
	at += len(rs) * (dirSize + dirEntrySize)
	entries := at
	at += len(rs) * dataEntrySize
	data := make([]int, len(rs))
	for i, r := range rs {
		at = align8(at)
		data[i] = at
		at += len(r.Data)
	}
	sect := make([]byte, align8(at))
	le := binary.LittleEndian
	entry := func(at int, id uint16, to int) {
		le.PutUint32(sect[at:], uint32(id))
		le.PutUint32(sect[at+4:], uint32(to)) //nolint:gosec // within the section, with the flag
	}
	le.PutUint16(sect[14:], uint16(len(types))) //nolint:gosec // NumberOfIdEntries: few
	first := 0
	for i, t := range types {
		entry(dirSize+dirEntrySize*i, t, subdirectory|idDirs[i])
		n := count(rs, t)
		le.PutUint16(sect[idDirs[i]+14:], uint16(n)) //nolint:gosec // NumberOfIdEntries: few
		for k := range n {
			j := first + k
			entry(idDirs[i]+dirSize+dirEntrySize*k, rs[j].ID, subdirectory|(langDirs+j*(dirSize+dirEntrySize)))
		}
		first += n
	}
	for j, r := range rs {
		lang := langDirs + j*(dirSize+dirEntrySize)
		e := entries + j*dataEntrySize
		le.PutUint16(sect[lang+14:], 1)
		entry(lang+dirSize, langEnUS, e)
		// OffsetToData is an address in the image: the linker adds the
		// section's, through a relocation.
		le.PutUint32(sect[e:], uint32(data[j]))       //nolint:gosec // within the section
		le.PutUint32(sect[e+4:], uint32(len(r.Data))) //nolint:gosec // resources are small
		copy(sect[data[j]:], r.Data)
	}

	raw := fileHeaderSize + sectionHeaderSize
	relocs := raw + len(sect)
	symbols := relocs + relocSize*len(rs)
	out := make([]byte, symbols+symbolSize+4)

	le.PutUint16(out[0:], machineAMD64)
	le.PutUint16(out[2:], 1)               // NumberOfSections
	le.PutUint32(out[8:], uint32(symbols)) //nolint:gosec // PointerToSymbolTable
	le.PutUint32(out[12:], 1)              // NumberOfSymbols
	sh := out[fileHeaderSize:]
	copy(sh[0:8], ".rsrc")
	le.PutUint32(sh[16:], uint32(len(sect))) //nolint:gosec // SizeOfRawData
	le.PutUint32(sh[20:], uint32(raw))       //nolint:gosec // PointerToRawData
	le.PutUint32(sh[24:], uint32(relocs))    //nolint:gosec // PointerToRelocations
	le.PutUint16(sh[32:], uint16(len(rs)))   //nolint:gosec // NumberOfRelocations
	le.PutUint32(sh[36:], scnInitializedData|scnMemRead)
	copy(out[raw:], sect)

	for j := range rs {
		r := out[relocs+relocSize*j:]
		le.PutUint32(r[0:], uint32(entries+j*dataEntrySize)) //nolint:gosec // where OffsetToData is
		le.PutUint32(r[4:], 0)                               // the section's symbol
		le.PutUint16(r[8:], relAMD64Addr32NB)
	}

	s := out[symbols:]
	copy(s[0:8], ".rsrc")
	le.PutUint16(s[12:], 1) // SectionNumber
	s[16] = symClassStatic
	le.PutUint32(out[symbols+symbolSize:], 4) // an empty string table
	return out
}

// count is how many of rs are of type t.
func count(rs []Resource, t uint16) int {
	n := 0
	for _, r := range rs {
		if r.Type == t {
			n++
		}
	}
	return n
}

func align8(n int) int { return (n + 7) &^ 7 }

// Icon makes the resources of an icon from an .ico file: one RT_ICON for
// each of its images, numbered from firstImage, and an RT_GROUP_ICON with
// the ID group that lists them. It returns the ID after the last image's.
func Icon(group, firstImage uint16, ico []byte) ([]Resource, uint16, error) {
	le := binary.LittleEndian
	if len(ico) < 6 || le.Uint16(ico[0:]) != 0 || le.Uint16(ico[2:]) != 1 {
		return nil, 0, errors.New("not an .ico file")
	}
	n := int(le.Uint16(ico[4:]))
	if n == 0 || len(ico) < 6+16*n {
		return nil, 0, fmt.Errorf("an .ico file of %d bytes with %d images", len(ico), n)
	}
	// GRPICONDIR, then a GRPICONDIRENTRY for each image: its ICONDIRENTRY
	// with the image's ID in place of its offset.
	dir := make([]byte, 6+14*n)
	copy(dir, ico[:6])
	var out []Resource
	id := firstImage
	for i := range n {
		e := ico[6+16*i : 6+16*(i+1)]
		size, off := le.Uint32(e[8:]), le.Uint32(e[12:])
		if uint64(off)+uint64(size) > uint64(len(ico)) {
			return nil, 0, fmt.Errorf("image %d is past the end of the file", i)
		}
		g := dir[6+14*i:]
		copy(g, e[:12])
		le.PutUint16(g[12:], id)
		out = append(out, Resource{Type: TypeIcon, ID: id, Data: ico[off : off+size]})
		id++
	}
	return append(out, Resource{Type: TypeGroupIcon, ID: group, Data: dir}), id, nil
}

// Build is the object that the rsrc tool writes: the manifest, and each icon
// given as ID=FILE.ico, which read reads, as an RT_GROUP_ICON with that ID
// whose images are RT_ICONs numbered from 1 in the order given.
func Build(manifest []byte, icons []string, read func(string) ([]byte, error)) ([]byte, error) {
	if len(icons) == 0 {
		return Manifest(manifest), nil
	}
	rs := []Resource{{Type: TypeManifest, ID: manifestID, Data: manifest}}
	next := uint16(1)
	for _, ic := range icons {
		idText, file, ok := strings.Cut(ic, "=")
		id, err := strconv.ParseUint(idText, 10, 16)
		if !ok || err != nil || id == 0 {
			return nil, fmt.Errorf("icon %s: want ID=FILE.ico", ic)
		}
		ico, err := read(file)
		if err != nil {
			return nil, err
		}
		var more []Resource
		if more, next, err = Icon(uint16(id), next, ico); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		rs = append(rs, more...)
	}
	return Object(rs), nil
}
