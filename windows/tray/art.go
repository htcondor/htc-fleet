package tray

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"

	"github.com/htcondor/htc-fleet/internal/glance"
)

// The tray's pictures: the HTCondor mark, white on a dark taskbar and dark on
// a light one, and how the PC stands as a badge at its lower right, as the
// Mac's menu bar shows it. The program's own icon is the mark alone.

// States are the states that have a picture of their own, in the order of
// their icons' IDs.
var States = []string{glance.Lending, glance.Paused, glance.NotWorking, glance.NotConnected, glance.Waiting}

// Icon IDs: the program's, and those of the states, for a dark taskbar from
// iconDark and for a light one from iconLight, in the order of States.
const (
	IconApp   = 1
	iconDark  = 101
	iconLight = 111
)

// IconID is the icon of a state, for a light or dark taskbar. A state
// without one of its own is not connected.
func IconID(state string, light bool) uint16 {
	i := 3 // not connected
	for j, s := range States {
		if s == state {
			i = j
		}
	}
	base := iconDark
	if light {
		base = iconLight
	}
	return uint16(base + i) //nolint:gosec // a few
}

// IconFile is an icon as a file, and its ID.
type IconFile struct {
	Name string
	ID   uint16
	Data []byte
}

// IconFiles are the program's icons as .ico files, the program's first.
func IconFiles() []IconFile {
	out := []IconFile{{"app.ico", IconApp, ico(appSizes, func(n int) *image.NRGBA { return picture("", markApp, n) })}}
	for _, light := range []bool{false, true} {
		theme, mark := "dark", markOnDark
		if light {
			theme, mark = "light", markOnLight
		}
		for _, s := range States {
			out = append(out, IconFile{s + "-" + theme + ".ico", IconID(s, light),
				ico(traySizes, func(n int) *image.NRGBA { return picture(s, mark, n) })})
		}
	}
	return out
}

// The sizes of the pictures: those of the notification area at 100% to 200%,
// and for the program's icon those of Explorer too.
var (
	traySizes = []int{16, 20, 24, 32}
	appSizes  = []int{16, 20, 24, 32, 48, 256}
)

var (
	markOnDark  = color.NRGBA{0xff, 0xff, 0xff, 0xff}
	markOnLight = color.NRGBA{0x1c, 0x1c, 0x1c, 0xff}
	markApp     = color.NRGBA{0x1f, 0x5f, 0xad, 0xff}
	white       = color.NRGBA{0xff, 0xff, 0xff, 0xff}
)

// badge is a state's: a glyph in white on a disc of its color.
type badge struct {
	color color.NRGBA
	glyph func(x, y float64) bool // in the disc's units: its center 0,0, its radius 1, y down
}

func badgeOf(state string) badge {
	switch state {
	case glance.Lending:
		return badge{color.NRGBA{0x2e, 0xa0, 0x43, 0xff}, check}
	case glance.Paused:
		return badge{color.NRGBA{0x80, 0x80, 0x80, 0xff}, pause}
	case glance.NotWorking:
		return badge{color.NRGBA{0xd1, 0x34, 0x38, 0xff}, exclamation}
	case glance.Waiting:
		return badge{color.NRGBA{0xe0, 0x82, 0x00, 0xff}, clock}
	}
	return badge{color.NRGBA{0x80, 0x80, 0x80, 0xff}, cross}
}

// picture draws the mark, and the badge of a state unless it is empty, n
// pixels square.
func picture(state string, mark color.NRGBA, n int) *image.NRGBA {
	s := float64(n)
	img := image.NewNRGBA(image.Rect(0, 0, n, n))
	poly := markPolygon(s)
	if state == "" {
		// The mark alone, across the middle.
		shift := (s - s/aspect) / 2
		for i := range poly {
			poly[i][1] += shift
		}
		paint(img, mark, func(x, y float64) bool { return inPolygon(poly, x, y) })
		return img
	}
	b := badgeOf(state)
	r := s * 0.32
	cx, cy := s-r, s-r
	gap := r + s/16
	paint(img, mark, func(x, y float64) bool {
		return inPolygon(poly, x, y) && math.Hypot(x-cx, y-cy) > gap
	})
	paint(img, b.color, func(x, y float64) bool { return math.Hypot(x-cx, y-cy) <= r })
	paint(img, white, func(x, y float64) bool { return b.glyph((x-cx)/r, (y-cy)/r) })
	return img
}

// paint lays a color over img where in holds, with each pixel covered as
// far as samples within it are.
func paint(img *image.NRGBA, c color.NRGBA, in func(x, y float64) bool) {
	const k = 8
	b := img.Bounds()
	for py := b.Min.Y; py < b.Max.Y; py++ {
		for px := b.Min.X; px < b.Max.X; px++ {
			hits := 0
			for sy := range k {
				for sx := range k {
					if in(float64(px)+(float64(sx)+0.5)/k, float64(py)+(float64(sy)+0.5)/k) {
						hits++
					}
				}
			}
			if hits == 0 {
				continue
			}
			over(img, px, py, c, float64(hits)/(k*k))
		}
	}
}

// over lays c with coverage a over the pixel at x, y.
func over(img *image.NRGBA, x, y int, c color.NRGBA, a float64) {
	d := img.NRGBAAt(x, y)
	sa := a * float64(c.A) / 255
	da := float64(d.A) / 255
	oa := sa + da*(1-sa)
	mix := func(s, d uint8) uint8 {
		return uint8(math.Round((float64(s)*sa + float64(d)*da*(1-sa)) / oa)) //nolint:gosec // within 0 to 255
	}
	img.SetNRGBA(x, y, color.NRGBA{mix(c.R, d.R), mix(c.G, d.G), mix(c.B, d.B), uint8(math.Round(oa * 255))})
}

// The mark's width over its height.
const aspect = 1868.15 / 680.73

// The HTCondor mark, from docs/_static/logo.svg in HTCondor's source, with
// its points as fractions of its box and y upward, as the Mac app draws it.
var (
	markStart  = [2]float64{0.94323, 0.96730}
	markCurves = [][3][2]float64{
		{{0.82414, 0.87428}, {0.64555, 0.75954}, {0.50822, 0.44867}},
		{{0.36631, 0.78968}, {0.13827, 0.93752}, {0.08439, 0.96767}},
		{{0.03654, 0.99449}, {-0.04106, 1.02596}, {0.02635, 0.95897}},
		{{0.19069, 0.81511}, {0.45260, 0.20975}, {0.49789, 0.01889}},
		{{0.50384, -0.00617}, {0.50967, -0.00617}, {0.51673, 0.01811}},
		{{0.57118, 0.20582}, {0.71542, 0.55740}, {0.98136, 0.96073}},
		{{1.00980, 1.00120}, {1.01189, 1.02101}, {0.94322, 0.96731}},
	}
)

// markPolygon is the mark as a polygon, across the top of a square of side
// s, with y down.
func markPolygon(s float64) [][2]float64 {
	w := s
	h := w / aspect
	top := s / 16
	at := func(p [2]float64) [2]float64 { return [2]float64{p[0] * w, top + (1-p[1])*h} }
	pts := [][2]float64{at(markStart)}
	p0 := markStart
	for _, c := range markCurves {
		for i := 1; i <= 24; i++ {
			t := float64(i) / 24
			u := 1 - t
			var p [2]float64
			for k := range 2 {
				p[k] = u*u*u*p0[k] + 3*u*u*t*c[0][k] + 3*u*t*t*c[1][k] + t*t*t*c[2][k]
			}
			pts = append(pts, at(p))
		}
		p0 = c[2]
	}
	return pts
}

// inPolygon says whether x, y is inside poly, by the even-odd rule.
func inPolygon(poly [][2]float64, x, y float64) bool {
	in := false
	for i, j := 0, len(poly)-1; i < len(poly); j, i = i, i+1 {
		a, b := poly[i], poly[j]
		if (a[1] > y) != (b[1] > y) && x < (b[0]-a[0])*(y-a[1])/(b[1]-a[1])+a[0] {
			in = !in
		}
	}
	return in
}

// stroke says whether x, y is within w/2 of the segment from a to b.
func stroke(x, y float64, a, b [2]float64, w float64) bool {
	dx, dy := b[0]-a[0], b[1]-a[1]
	t := ((x-a[0])*dx + (y-a[1])*dy) / (dx*dx + dy*dy)
	t = max(0, min(1, t))
	return math.Hypot(x-a[0]-t*dx, y-a[1]-t*dy) <= w/2
}

// The glyphs.

func check(x, y float64) bool {
	return stroke(x, y, [2]float64{-0.45, 0.02}, [2]float64{-0.13, 0.34}, 0.3) ||
		stroke(x, y, [2]float64{-0.13, 0.34}, [2]float64{0.46, -0.3}, 0.3)
}

func pause(x, y float64) bool {
	return stroke(x, y, [2]float64{-0.24, -0.38}, [2]float64{-0.24, 0.38}, 0.26) ||
		stroke(x, y, [2]float64{0.24, -0.38}, [2]float64{0.24, 0.38}, 0.26)
}

func exclamation(x, y float64) bool {
	return stroke(x, y, [2]float64{0, -0.5}, [2]float64{0, 0.1}, 0.28) || math.Hypot(x, y-0.45) <= 0.16
}

func clock(x, y float64) bool {
	return stroke(x, y, [2]float64{0, 0.04}, [2]float64{0, -0.52}, 0.24) ||
		stroke(x, y, [2]float64{0, 0.04}, [2]float64{0.38, 0.22}, 0.24)
}

func cross(x, y float64) bool {
	return stroke(x, y, [2]float64{-0.36, -0.36}, [2]float64{0.36, 0.36}, 0.28) ||
		stroke(x, y, [2]float64{-0.36, 0.36}, [2]float64{0.36, -0.36}, 0.28)
}

// ico makes an .ico file of the pictures that draw makes at each size, each
// a PNG, which Windows reads at any size.
func ico(sizes []int, draw func(n int) *image.NRGBA) []byte {
	var images [][]byte
	for _, n := range sizes {
		var b bytes.Buffer
		enc := png.Encoder{CompressionLevel: png.BestCompression}
		if err := enc.Encode(&b, draw(n)); err != nil {
			panic(fmt.Sprintf("encoding a picture: %v", err)) // to memory: cannot fail
		}
		images = append(images, b.Bytes())
	}
	le := binary.LittleEndian
	out := make([]byte, 6+16*len(images))
	le.PutUint16(out[2:], 1)                   // an icon
	le.PutUint16(out[4:], uint16(len(images))) //nolint:gosec // a few
	for i, img := range images {
		e := out[6+16*i:]
		e[0], e[1] = byte(sizes[i]), byte(sizes[i]) //nolint:gosec // 256 is 0
		le.PutUint16(e[4:], 1)                      // planes
		le.PutUint16(e[6:], 32)                     // bits per pixel
		le.PutUint32(e[8:], uint32(len(img)))       //nolint:gosec // small
		le.PutUint32(e[12:], uint32(len(out)))      //nolint:gosec // small
		out = append(out, img...)
	}
	return out
}
