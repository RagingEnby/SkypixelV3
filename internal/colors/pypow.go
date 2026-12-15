package colors

import "math"

// Python's float ** float calls the C library's pow, which glibc rounds
// correctly in all but extremely rare cases. Go's math.Pow is often a few
// units in the last place off, and the Lab formulas subtract nearly equal
// numbers, so those small errors show up in the results. These functions
// compute the two powers the color code uses with extra precision and round
// once, which gives the same bits as Python.

// oneThird is the float64 that Python's 1 / 3 gives. It is 1/(3*2^54) less
// than one third.
const (
	oneThird     float64 = 1.0 / 3
	oneThirdDiff float64 = 1.0 / (3 * (1 << 54))
)

// powOneThird returns x ** (1 / 3) rounded as Python rounds it, for x > 0.
//
// x ** y equals cbrt(x) * x ** (-d) with d = 1/3 - y. The cube root comes
// from math.Cbrt plus one Newton step in double-double arithmetic, and the
// second factor is 1 - d*ln(x) to far more precision than a float64 holds.
func powOneThird(x float64) float64 {
	if x <= 0 || math.IsInf(x, 0) || math.IsNaN(x) {
		return math.Pow(x, oneThird)
	}
	root := math.Cbrt(x)
	// cube = root^3 as hi + lo, exactly up to the rounding of lo.
	square := root * root
	squareLo := math.FMA(root, root, -square)
	cube := square * root
	cubeLo := math.FMA(square, root, -cube) + squareLo*root
	// Newton: cbrt(x) ~ root + (x - root^3) / (3 root^2).
	residual := (x - cube) - cubeLo
	rootLo := residual / (3 * square)
	correction := -oneThirdDiff * math.Log(x)
	return root + (rootLo + root*correction)
}

// powInt returns x ** n for a small positive integer n, rounded once.
func powInt(x float64, n int) float64 {
	hi, lo := 1.0, 0.0
	for range n {
		product := hi * x
		lo = math.FMA(hi, x, -product) + lo*x
		hi = product
	}
	return hi + lo
}
