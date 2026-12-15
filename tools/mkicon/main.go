// Command mkicon renders the SirThor logo (a stylised Mjölnir on a rounded blue square) and
// writes assets/sirthor.ico, assets/sirthor-<size>.png and app/ui/logo.svg.
//
// Run it from the repository root:
//
//	cd tools/mkicon && go run . -root ../..
//
// The shapes live in a 256x256 grid whose coordinates are multiples of 16, so the 16x16 icon
// falls on whole pixels and stays sharp.
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
)

var (
	accent = color.NRGBA{0x1c, 0x6f, 0xb8, 0xff}
	white  = color.NRGBA{0xff, 0xff, 0xff, 0xff}
)

type pt struct{ x, y float64 }

// chamfered returns a rectangle with its corners cut at 45 degrees.
func chamfered(x0, y0, x1, y1, c float64) []pt {
	if c == 0 {
		return []pt{{x0, y0}, {x1, y0}, {x1, y1}, {x0, y1}}
	}
	return []pt{{x0 + c, y0}, {x1 - c, y0}, {x1, y0 + c}, {x1, y1 - c}, {x1 - c, y1}, {x0 + c, y1}, {x0, y1 - c}, {x0, y0 + c}}
}

const (
	bgRadius = 48
	size     = 256
)

// The hammer, all solid white: a massive head, a short handle and a pommel.
var hammer = [][]pt{
	chamfered(32, 32, 224, 128, 16),  // head
	chamfered(112, 120, 144, 200, 0), // handle (overlaps head and pommel to avoid seams)
	chamfered(96, 192, 160, 224, 8),  // pommel
}

func inPolygon(p pt, poly []pt) bool {
	in := false
	for i, j := 0, len(poly)-1; i < len(poly); j, i = i, i+1 {
		a, b := poly[i], poly[j]
		if (a.y > p.y) != (b.y > p.y) && p.x < (b.x-a.x)*(p.y-a.y)/(b.y-a.y)+a.x {
			in = !in
		}
	}
	return in
}

func inBackground(p pt) bool {
	if p.x < 0 || p.y < 0 || p.x >= size || p.y >= size {
		return false
	}
	cx := math.Max(bgRadius, math.Min(size-bgRadius, p.x))
	cy := math.Max(bgRadius, math.Min(size-bgRadius, p.y))
	return math.Hypot(p.x-cx, p.y-cy) <= bgRadius
}

func sample(p pt) color.NRGBA {
	if !inBackground(p) {
		return color.NRGBA{}
	}
	for _, poly := range hammer {
		if inPolygon(p, poly) {
			return white
		}
	}
	return accent
}

// render draws the logo at n x n pixels, averaging ss x ss samples per pixel in premultiplied space.
func render(n int) *image.NRGBA {
	ss := 16
	img := image.NewNRGBA(image.Rect(0, 0, n, n))
	scale := float64(size) / float64(n)
	for y := range n {
		for x := range n {
			var r, g, b, a float64
			for sy := range ss {
				for sx := range ss {
					c := sample(pt{(float64(x) + (float64(sx)+0.5)/float64(ss)) * scale, (float64(y) + (float64(sy)+0.5)/float64(ss)) * scale})
					fa := float64(c.A) / 255
					r += float64(c.R) * fa
					g += float64(c.G) * fa
					b += float64(c.B) * fa
					a += fa
				}
			}
			if a == 0 {
				continue
			}
			img.SetNRGBA(x, y, color.NRGBA{uint8(math.Round(r / a)), uint8(math.Round(g / a)), uint8(math.Round(b / a)), uint8(math.Round(a / float64(ss*ss) * 255))})
		}
	}
	return img
}

// dib encodes an icon entry as a 32-bit BMP (BITMAPINFOHEADER, XOR image, empty AND mask),
// the most compatible format for the small sizes.
func dib(img *image.NRGBA) []byte {
	n := img.Bounds().Dx()
	var buf bytes.Buffer
	maskRow := (n + 31) / 32 * 4
	hdr := struct {
		Size                   uint32
		Width, Height          int32
		Planes, BitCount       uint16
		Compression, SizeImage uint32
		XPels, YPels           int32
		ClrUsed, ClrImportant  uint32
	}{40, int32(n), int32(2 * n), 1, 32, 0, uint32(n*n*4 + maskRow*n), 0, 0, 0, 0}
	binary.Write(&buf, binary.LittleEndian, hdr)
	for y := n - 1; y >= 0; y-- {
		for x := range n {
			c := img.NRGBAAt(x, y)
			buf.Write([]byte{c.B, c.G, c.R, c.A})
		}
	}
	buf.Write(make([]byte, maskRow*n))
	return buf.Bytes()
}

func pngBytes(img image.Image) []byte {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		log.Fatal(err)
	}
	return buf.Bytes()
}

func writeICO(path string, sizes []int, imgs map[int]*image.NRGBA) error {
	var dir, data bytes.Buffer
	binary.Write(&dir, binary.LittleEndian, [3]uint16{0, 1, uint16(len(sizes))})
	offset := 6 + 16*len(sizes)
	for _, n := range sizes {
		var b []byte
		if n >= 256 {
			b = pngBytes(imgs[n])
		} else {
			b = dib(imgs[n])
		}
		dim := uint8(n)
		if n >= 256 {
			dim = 0
		}
		dir.Write([]byte{dim, dim, 0, 0})
		binary.Write(&dir, binary.LittleEndian, [2]uint16{1, 32})
		binary.Write(&dir, binary.LittleEndian, [2]uint32{uint32(len(b)), uint32(offset)})
		offset += len(b)
		data.Write(b)
	}
	return os.WriteFile(path, append(dir.Bytes(), data.Bytes()...), 0o644)
}

func hex(c color.NRGBA) string { return fmt.Sprintf("#%02x%02x%02x", c.R, c.G, c.B) }

// svg returns the same logo as SVG; index.html inlines a copy of it.
func svg() string {
	var paths []string
	for _, poly := range hammer {
		var s strings.Builder
		for i, p := range poly {
			if i == 0 {
				s.WriteString("M")
			} else {
				s.WriteString("L")
			}
			fmt.Fprintf(&s, "%g %g", p.x, p.y)
		}
		s.WriteString("Z")
		paths = append(paths, s.String())
	}
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d"><rect width="%d" height="%d" rx="%d" fill="%s"/><path fill="%s" d="%s"/></svg>`+"\n",
		size, size, size, size, bgRadius, hex(accent), hex(white), strings.Join(paths, ""))
}

func main() {
	root := flag.String("root", "../..", "repository root")
	flag.Parse()
	assets := filepath.Join(*root, "assets")
	if err := os.MkdirAll(assets, 0o755); err != nil {
		log.Fatal(err)
	}
	sizes := []int{16, 20, 24, 32, 40, 48, 64, 256}
	imgs := map[int]*image.NRGBA{}
	for _, n := range sizes {
		imgs[n] = render(n)
		if err := os.WriteFile(filepath.Join(assets, fmt.Sprintf("sirthor-%d.png", n)), pngBytes(imgs[n]), 0o644); err != nil {
			log.Fatal(err)
		}
	}
	if err := writeICO(filepath.Join(assets, "sirthor.ico"), sizes, imgs); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(*root, "app", "ui", "logo.svg"), []byte(svg()), 0o644); err != nil {
		log.Fatal(err)
	}
	fmt.Print(svg())
}
