package tray

import (
	"bytes"
	"encoding/binary"
	"image/png"
	"testing"

	"github.com/htcondor/htc-fleet/internal/glance"
)

// Each icon is an .ico file of PNGs of its sizes, clear at the corners, with
// its badge's color at the badge's center.
func TestIconFiles(t *testing.T) {
	le := binary.LittleEndian
	for _, f := range IconFiles() {
		sizes := traySizes
		if f.ID == IconApp {
			sizes = appSizes
		}
		if le.Uint16(f.Data[2:]) != 1 || int(le.Uint16(f.Data[4:])) != len(sizes) {
			t.Fatalf("%s: not an icon of %d pictures", f.Name, len(sizes))
		}
		for i, n := range sizes {
			e := f.Data[6+16*i:]
			size, off := le.Uint32(e[8:]), le.Uint32(e[12:])
			img, err := png.Decode(bytes.NewReader(f.Data[off : off+size]))
			if err != nil {
				t.Fatalf("%s, picture %d: %v", f.Name, i, err)
			}
			if b := img.Bounds(); b.Dx() != n || b.Dy() != n || int(e[0]) != n%256 {
				t.Errorf("%s, picture %d: %v, entry %d", f.Name, i, b, e[0])
			}
			if _, _, _, a := img.At(0, n-1).RGBA(); a != 0 {
				t.Errorf("%s, %d: the lower left corner is not clear", f.Name, n)
			}
		}
	}
	// Inside the disc, above its glyph.
	for _, s := range States {
		img := picture(s, markOnDark, 32)
		if c, want := img.NRGBAAt(21, 13), badgeOf(s).color; c != want {
			t.Errorf("%s: %v at the badge, want %v", s, c, want)
		}
	}
	if badgeOf("sleeping").color != badgeOf(glance.NotConnected).color {
		t.Error("a state without a badge of its own")
	}
}
