package colors

import (
	"fmt"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/RagingEnby/SkypixelV3/internal/format"
)

// This file ports skypixel/domain/colorcompare.py, which uses the formulas
// from artificialair/seymoursniper. Python caches several of these functions
// with lru_cache; they are cheap enough here to compute each time.

// Lab is a color in CIE L*a*b* space.
type Lab [3]float64

// XYZ is a color in CIE XYZ space.
type XYZ [3]float64

// RGBToHex returns the color as six uppercase hex digits, as Python's
// f"{r:02X}{g:02X}{b:02X}" does.
func RGBToHex(r, g, b int) string {
	return fmt.Sprintf("%02X%02X%02X", r, g, b)
}

// HexError is returned by HexToLab for text that is not six hex digits. Its
// message is the text of the Python ValueError: the hex code without its
// prefixes, or int()'s message for a pair that is not hex.
type HexError struct{ Text string }

func (e *HexError) Error() string { return e.Text }

// HexToLab converts a hex color such as "FF0000", "#FF0000", or "0xFF0000".
// Like Python, it removes a "0x" prefix and then a "#" prefix, needs six
// characters, and reads each pair with int(pair, 16).
func HexToLab(hexCode string) (Lab, error) {
	rgb, err := hexToRGB(hexCode)
	if err != nil {
		return Lab{}, err
	}
	return RGBToLab(rgb[0], rgb[1], rgb[2]), nil
}

func hexToRGB(hexCode string) ([3]int, error) {
	hexCode = strings.TrimPrefix(hexCode, "0x")
	hexCode = strings.TrimPrefix(hexCode, "#")
	if utf8.RuneCountInString(hexCode) != 6 {
		return [3]int{}, &HexError{Text: hexCode}
	}
	runes := []rune(hexCode)
	var rgb [3]int
	for i := range rgb {
		pair := string(runes[i*2 : i*2+2])
		value, ok := parsePyHex(pair)
		if !ok {
			return [3]int{}, &HexError{Text: "invalid literal for int() with base 16: " + format.PyReprString(pair)}
		}
		rgb[i] = value
	}
	return rgb, nil
}

// parsePyHex parses text as Python's int(text, 16) does for the two-character
// pairs HexToLab passes: surrounding whitespace and a sign are allowed.
// Python also reads decimal digits from other scripts; this does not, since
// the hex codes the bot builds are ASCII.
func parsePyHex(text string) (int, bool) {
	text = strings.TrimFunc(text, unicode.IsSpace)
	sign := 1
	if text != "" && (text[0] == '+' || text[0] == '-') {
		if text[0] == '-' {
			sign = -1
		}
		text = text[1:]
	}
	if text == "" {
		return 0, false
	}
	value := 0
	for _, r := range text {
		digit, ok := hexDigit(r)
		if !ok {
			return 0, false
		}
		value = value*16 + digit
	}
	return sign * value, true
}

func hexDigit(r rune) (int, bool) {
	switch {
	case r >= '0' && r <= '9':
		return int(r - '0'), true
	case r >= 'a' && r <= 'f':
		return int(r-'a') + 10, true
	case r >= 'A' && r <= 'F':
		return int(r-'A') + 10, true
	}
	return 0, false
}

// IntToLab converts a color stored as 0xRRGGBB. Bits above the low 24 are
// ignored.
func IntToLab(color int) Lab {
	return RGBToLab((color>>16)&0xFF, (color>>8)&0xFF, color&0xFF)
}

// RGBToLab converts an RGB color with channels from 0 to 255.
func RGBToLab(r, g, b int) Lab {
	return XYZToCIELab(RGBToXYZ(r, g, b))
}

// linearize undoes the sRGB gamma curve and scales the channel to 0..100.
func linearize(channel int) float64 {
	if channel >= 0 && channel < len(linearTable) {
		return linearTable[channel]
	}
	return linearizeSlow(channel)
}

func linearizeSlow(channel int) float64 {
	value := float64(channel) / 255
	if value > 0.04045 {
		value = math.Pow((value+0.055)/1.055, 2.4)
	} else {
		value /= 12.92
	}
	return value * 100
}

// The float64 conversions around products below stop the compiler from
// fusing a multiply and an add into one FMA instruction, which some
// platforms do and which would round differently from Python.

// RGBToXYZ converts an RGB color to CIE XYZ.
func RGBToXYZ(r, g, b int) XYZ {
	red, green, blue := linearize(r), linearize(g), linearize(b)
	return XYZ{
		float64(red*0.4124) + float64(green*0.3576) + float64(blue*0.1805),
		float64(red*0.2126) + float64(green*0.7152) + float64(blue*0.0722),
		float64(red*0.0193) + float64(green*0.1192) + float64(blue*0.9505),
	}
}

func labCurve(value float64) float64 {
	if value > 0.008856 {
		return powOneThird(value)
	}
	return float64(7.787*value) + (16.0 / 116)
}

// XYZToCIELab converts a CIE XYZ color to L*a*b* with the D65 white point.
func XYZToCIELab(xyz XYZ) Lab {
	xNat := labCurve(xyz[0] / 95.047)
	yNat := labCurve(xyz[1] / 100)
	zNat := labCurve(xyz[2] / 108.883)
	return Lab{float64(116*yNat) - 16, 500 * (xNat - yNat), 200 * (yNat - zNat)}
}

// Python's math.degrees and math.radians multiply by these constants.
const (
	radToDeg float64 = 180.0 / math.Pi
	degToRad float64 = math.Pi / 180.0
)

// CompareDeltaE2000 returns the CIEDE2000 distance between two colors.
func CompareDeltaE2000(lab1, lab2 Lab) float64 {
	l1, a1, b1 := lab1[0], lab1[1], lab1[2]
	c1 := math.Sqrt(a1*a1 + b1*b1)
	l2, a2, b2 := lab2[0], lab2[1], lab2[2]
	c2 := math.Sqrt(a2*a2 + b2*b2)
	cBar := (c1 + c2) / 2

	g := 0.5 * (1 - math.Sqrt(powInt(cBar, 7)/(powInt(cBar, 7)+6103525625)))

	xa1 := (1 + g) * a1
	xa2 := (1 + g) * a2
	xc1 := math.Sqrt(xa1*xa1 + b1*b1)
	xc2 := math.Sqrt(xa2*xa2 + b2*b2)
	h1 := wrapDegrees(math.Atan2(b1, xa1) * radToDeg)
	h2 := wrapDegrees(math.Atan2(b2, xa2) * radToDeg)

	deltaLDash := l2 - l1
	deltaCDash := xc2 - xc1
	deltaH := 0.0
	if xc1*xc2 != 0 {
		switch {
		case math.Abs(h2-h1) <= 180:
			deltaH = h2 - h1
		case h2-h1 > 180:
			deltaH = (h2 - h1) - 360
		case h2-h1 < -180:
			deltaH = (h2 - h1) + 360
		}
	}

	deltaHDash := 2 * math.Sqrt(xc1*xc2) * math.Sin(deltaH*degToRad/2.0)

	lBar := (l1 + l2) / 2
	cBar = (xc1 + xc2) / 2
	hBar := h1 + h2
	if xc1*xc2 != 0 {
		switch {
		case math.Abs(h1-h2) <= 180:
			hBar = (h1 + h2) / 2
		case h1+h2 < 360:
			hBar = (h1 + h2 + 360) / 2
		default:
			hBar = (h1 + h2 - 360) / 2
		}
	}

	t := 1 -
		0.17*math.Cos((hBar-30)*degToRad) +
		0.24*math.Cos((2*hBar)*degToRad) +
		0.32*math.Cos((3*hBar+6)*degToRad) -
		0.20*math.Cos((4*hBar-63)*degToRad)

	ratio := (hBar - 275) / 25
	deltaTheta := 30 * math.Exp(-(ratio * ratio))
	xrc := 2 * math.Sqrt(powInt(cBar, 7)/(powInt(cBar, 7)+6103525625))
	lOffset := (lBar - 50) * (lBar - 50)
	xsl := 1 + 0.015*lOffset/math.Sqrt(20+lOffset)
	xsc := 1 + 0.045*cBar
	xsh := 1 + 0.015*cBar*t
	xrt := -xrc * math.Sin(2*(deltaTheta*degToRad))

	const xkl, xkc, xkh = 1, 1, 1
	finalL := deltaLDash / (xkl * xsl)
	finalC := deltaCDash / (xkc * xsc)
	finalH := deltaHDash / (xkh * xsh)

	return math.Sqrt(finalL*finalL + finalC*finalC + finalH*finalH + xrt*finalC*finalH)
}

// CompareDeltaCIE returns the CIE76 distance, the Euclidean distance in Lab
// space.
func CompareDeltaCIE(lab1, lab2 Lab) float64 {
	dl := lab1[0] - lab2[0]
	da := lab1[1] - lab2[1]
	db := lab1[2] - lab2[2]
	return math.Sqrt(float64(dl*dl) + float64(da*da) + float64(db*db))
}

// wrapDegrees adds 360 to a negative angle, as Python's
// h += (h < 0) * 360 does. That line adds 0 to other angles, which turns
// -0.0 into 0.0.
func wrapDegrees(angle float64) float64 {
	if angle < 0 {
		return angle + 360
	}
	return angle + 0
}
