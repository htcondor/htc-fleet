package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/htcondor/htc-fleet/windows/rsrc"
	"github.com/htcondor/htc-fleet/windows/tray"
)

// The icons in icons are tray's pictures, and rsrc_windows_amd64.syso holds
// them with htc-fleet-tray.manifest, under the IDs that tray loads: after a
// change to either, run go generate. The pictures are compared by their
// pixels, with room for the floating point of another processor.
func TestResources(t *testing.T) {
	var args []string
	for _, f := range tray.IconFiles() {
		path := filepath.Join("icons", f.Name)
		data, err := os.ReadFile(path) //nolint:gosec // a source file
		if err != nil {
			t.Fatal(err)
		}
		if err := samePictures(data, f.Data); err != nil {
			t.Errorf("%s is not tray's picture (%v): go generate ./windows/cmd/htc-fleet-tray", path, err)
		}
		args = append(args, strconv.FormatUint(uint64(f.ID), 10)+"="+path)
	}
	manifest, err := os.ReadFile("htc-fleet-tray.manifest")
	if err != nil {
		t.Fatal(err)
	}
	want, err := rsrc.Build(manifest, args, os.ReadFile)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := os.ReadFile("rsrc_windows_amd64.syso")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(obj, want) {
		t.Error("rsrc_windows_amd64.syso does not hold the manifest and the icons: go generate ./windows/cmd/htc-fleet-tray")
	}
}

// samePictures says how two .ico files of PNGs differ, if they do by more
// than a little in any pixel.
func samePictures(a, b []byte) error {
	pa, err := pictures(a)
	if err != nil {
		return err
	}
	pb, err := pictures(b)
	if err != nil {
		return err
	}
	if len(pa) != len(pb) {
		return fmt.Errorf("%d pictures, not %d", len(pa), len(pb))
	}
	for i := range pa {
		if pa[i].Bounds() != pb[i].Bounds() {
			return fmt.Errorf("picture %d is %v, not %v", i, pa[i].Bounds(), pb[i].Bounds())
		}
		r := pa[i].Bounds()
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				ca, cb := color.NRGBAModel.Convert(pa[i].At(x, y)).(color.NRGBA), color.NRGBAModel.Convert(pb[i].At(x, y)).(color.NRGBA)
				for _, d := range []int{int(ca.R) - int(cb.R), int(ca.G) - int(cb.G), int(ca.B) - int(cb.B), int(ca.A) - int(cb.A)} {
					if d > 16 || d < -16 {
						return fmt.Errorf("picture %d differs at %d,%d: %v, not %v", i, x, y, ca, cb)
					}
				}
			}
		}
	}
	return nil
}

// pictures are the PNGs of an .ico file.
func pictures(ico []byte) ([]image.Image, error) {
	rs, _, err := rsrc.Icon(1, 1, ico)
	if err != nil {
		return nil, err
	}
	var out []image.Image
	for _, r := range rs {
		if r.Type != rsrc.TypeIcon {
			continue
		}
		img, err := png.Decode(bytes.NewReader(r.Data))
		if err != nil {
			return nil, err
		}
		out = append(out, img)
	}
	return out, nil
}
