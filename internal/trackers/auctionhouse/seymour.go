package auctionhouse

import (
	"bytes"
	"embed"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/RagingEnby/SkypixelV3/internal/colors"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

//go:embed art/*.png art/*.ttf
var art embed.FS

var loadFonts = sync.OnceValues(func() ([2]*opentype.Font, error) {
	var fonts [2]*opentype.Font
	for i, name := range []string{"DejaVuSans", "DejaVuSans-Bold"} {
		data, err := art.ReadFile("art/" + name + ".ttf")
		if err != nil {
			return fonts, err
		}
		fonts[i], err = opentype.Parse(data)
		if err != nil {
			return fonts, err
		}
	}
	return fonts, nil
})

const scale = 3

type graphic struct {
	*image.RGBA
	fonts         [2]*opentype.Font
	base, overlay image.Image
	err           error
}

func texture(name string) (image.Image, error) {
	data, err := art.ReadFile("art/leather_" + name + ".png")
	if err != nil {
		return nil, err
	}
	return png.Decode(bytes.NewReader(data))
}

// Use the API's leather luminance weights, then composite the undyed trim.
func (g *graphic) armor(x, y, size int, rgb [3]int) {
	tile := image.NewRGBA(g.base.Bounds())
	for p := range tile.Bounds().Dx() * tile.Bounds().Dy() {
		x, y := p%tile.Bounds().Dx(), p/tile.Bounds().Dx()
		c := color.NRGBAModel.Convert(g.base.At(x, y)).(color.NRGBA)
		l := (.299*float64(c.R) + .587*float64(c.G) + .114*float64(c.B)) / 255
		tile.Set(x, y, color.NRGBA{uint8(l * float64(rgb[0])), uint8(l * float64(rgb[1])), uint8(l * float64(rgb[2])), c.A})
	}
	draw.Draw(tile, tile.Bounds(), g.overlay, image.Point{}, draw.Over)
	start := image.Pt(x*scale-size*scale/2, y*scale-size*scale/2)
	xdraw.NearestNeighbor.Scale(g.RGBA, image.Rectangle{Min: start, Max: start.Add(image.Pt(size*scale, size*scale))}, tile, tile.Bounds(), draw.Over, nil)
}

var white = color.RGBA{243, 245, 250, 255}

func (g *graphic) text(x, y, size int, center bool, s string, ink color.RGBA) {
	if g.err != nil {
		return
	}
	weight := 1
	if ink == (color.RGBA{214, 218, 227, 255}) {
		weight = 0
	}
	face, err := opentype.NewFace(g.fonts[weight], &opentype.FaceOptions{Size: float64(size * scale), DPI: 72})
	if err != nil {
		g.err = err
		return
	}
	defer face.Close()
	width := font.MeasureString(face, s).Ceil()
	mask := image.NewAlpha(image.Rect(0, 0, width+20, size*scale*2))
	metrics := face.Metrics()
	d := font.Drawer{Dst: mask, Src: image.White, Face: face, Dot: fixed.P(10, size*scale+(metrics.Ascent-metrics.Descent).Round()/2)}
	d.DrawString(s)
	left := x*scale - 10
	if center {
		left -= width / 2
	}
	// Fit long catalogue names without cutting off their suffixes.
	if maxWidth := g.Bounds().Dx() - left - 12; mask.Bounds().Dx() > maxWidth {
		small := image.NewAlpha(image.Rect(0, 0, maxWidth, mask.Bounds().Dy()))
		xdraw.BiLinear.Scale(small, small.Bounds(), mask, mask.Bounds(), draw.Src, nil)
		mask = small
	}
	rect := mask.Bounds().Add(image.Pt(left, (y-size)*scale))
	stroke := image.NewUniform(color.RGBA{18, 21, 27, 255})
	for dx := -5; dx <= 5; dx++ {
		for dy := -5; dy <= 5; dy++ {
			if dx*dx+dy*dy <= 25 {
				draw.DrawMask(g.RGBA, rect.Add(image.Pt(dx, dy)), stroke, image.Point{}, mask, image.Point{}, draw.Over)
			}
		}
	}
	draw.DrawMask(g.RGBA, rect, image.NewUniform(ink), image.Point{}, mask, image.Point{}, draw.Over)
}

// sameHexText lists the names that fit on one line and counts the rest. It
// always shows the first name.
func sameHexText(names []string) string {
	const maxLength = 36
	text := "+ " + strings.Join(names, ", ")
	for shown := len(names) - 1; shown > 0 && utf8.RuneCountInString(text) > maxLength; shown-- {
		text = fmt.Sprintf("+ %s, +%d more", strings.Join(names[:shown], ", "), len(names)-shown)
	}
	return text
}

func renderSeymour(slot, code string, matches []seymourRow) ([]byte, error) {
	rgb, err := hex.DecodeString(code)
	if err != nil || len(rgb) != 3 {
		return nil, fmt.Errorf("invalid Seymour hex %q", code)
	}
	h := max(94, 59*len(matches)+6)
	g := graphic{RGBA: image.NewRGBA(image.Rect(0, 0, 420*scale, h*scale))}
	if g.fonts, err = loadFonts(); err != nil {
		return nil, err
	}
	if g.base, err = texture(slot); err != nil {
		return nil, err
	}
	if g.overlay, err = texture(slot + "_overlay"); err != nil {
		return nil, err
	}
	rule := image.NewUniform(color.NRGBA{135, 139, 150, 94})
	draw.Draw(g.RGBA, image.Rect(118*scale, 8*scale, 119*scale, (h-8)*scale), rule, image.Point{}, draw.Src)
	g.armor(62, (h-20)/2, min(102, h-19), [3]int{int(rgb[0]), int(rgb[1]), int(rgb[2])})
	g.text(62, min(h-15, h/2+54), 14, true, "#"+code, white)
	if len(matches) == 0 {
		g.text(153, 47, 30, true, "X", white)
		g.text(183, 47, 16, false, "No close matches", white)
	}
	for i, m := range matches {
		y := h/2 + (2*i-len(matches)+1)*59/2
		if i > 0 {
			draw.Draw(g.RGBA, image.Rect(128*scale, (y-30)*scale, 409*scale, (y-29)*scale), rule, image.Point{}, draw.Src)
		}
		g.armor(153, y, 57, m.RGB)
		nameY, valueY := y-10, y+11
		if len(m.same) > 0 {
			nameY, valueY = y-18, y+1
			g.text(189, y+18, 11, false, sameHexText(m.same), color.RGBA{214, 218, 227, 255})
		}
		g.text(189, nameY, 14, false, m.Name, white)
		ink := white
		if i == 0 {
			ink = color.RGBA{123, 228, 189, 255}
		}
		g.text(189, valueY, 15, false, fmt.Sprintf("%.2f", m.Distance), ink)
		g.text(253, valueY, 14, false, "#"+colors.RGBToHex(m.RGB[0], m.RGB[1], m.RGB[2]), color.RGBA{214, 218, 227, 255})
	}
	if g.err != nil {
		return nil, g.err
	}
	var buf bytes.Buffer
	err = png.Encode(&buf, g)
	return buf.Bytes(), err
}
