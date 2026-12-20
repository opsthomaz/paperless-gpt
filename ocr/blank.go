package ocr

import (
	"image"
	"image/color"
	"math"
)

// Thresholds of the blank-page measurement (see IsBlankImage). They are
// strict on purpose: a page that is called blank is stored without being
// shown to the model, so a false "blank" loses text, while a false "not
// blank" only costs one model call.
const (
	// BlankInkContrast is how far (0-255 luminance) a pixel must be from the
	// page background, the median luminance, to count as a mark. Sensor noise
	// and paper texture of a scan stay well below it; pencil does not.
	BlankInkContrast = 24
	// BlankMaxInkFraction is the largest share of marked pixels a blank page
	// may have: 20 per million. On a 2560 x 1810 px page that is about 90
	// pixels, less than one printed character at that resolution, so a page
	// that holds nothing but a page number is not blank.
	BlankMaxInkFraction = 0.00002
	// BlankMaxLuminanceStdDev is the largest luminance spread of a blank page.
	// A page with a shadow, a gradient or show-through from the other side is
	// not uniform and is left to the model.
	BlankMaxLuminanceStdDev = 5.0
)

// BlankStats is what IsBlankImage measured.
type BlankStats struct {
	// Background is the median luminance (0 black, 255 white).
	Background int
	// InkFraction is the share of pixels that differ from the background by
	// more than BlankInkContrast.
	InkFraction float64
	// StdDev is the standard deviation of the luminance.
	StdDev float64
	// Pixels is the number of pixels measured.
	Pixels int
}

// IsBlankImage reports whether a rendered page shows nothing: near-uniform
// luminance and almost no pixel that stands out from the background. Every
// pixel is measured, so a single small mark is not averaged away.
func IsBlankImage(img image.Image) (bool, BlankStats) {
	var histogram [256]int
	luminanceHistogram(img, &histogram)

	total := 0
	for _, n := range histogram {
		total += n
	}
	if total == 0 {
		return false, BlankStats{}
	}

	median, seen := 0, 0
	for value, n := range histogram {
		seen += n
		if seen*2 >= total {
			median = value
			break
		}
	}

	var sum, sumSquares float64
	marked := 0
	for value, n := range histogram {
		if n == 0 {
			continue
		}
		v := float64(value)
		sum += v * float64(n)
		sumSquares += v * v * float64(n)
		if value < median-BlankInkContrast || value > median+BlankInkContrast {
			marked += n
		}
	}
	mean := sum / float64(total)
	stats := BlankStats{
		Background:  median,
		InkFraction: float64(marked) / float64(total),
		StdDev:      math.Sqrt(math.Max(0, sumSquares/float64(total)-mean*mean)),
		Pixels:      total,
	}
	return stats.InkFraction <= BlankMaxInkFraction && stats.StdDev <= BlankMaxLuminanceStdDev, stats
}

// luminanceHistogram counts the pixels of img per luminance value. The common
// image types are read from their buffers directly; a page has millions of
// pixels and the generic At() path is far slower.
func luminanceHistogram(img image.Image, histogram *[256]int) {
	bounds := img.Bounds()
	switch src := img.(type) {
	case *image.RGBA:
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			row := src.Pix[src.PixOffset(bounds.Min.X, y):src.PixOffset(bounds.Max.X, y)]
			for i := 0; i+3 < len(row); i += 4 {
				histogram[luminance(row[i], row[i+1], row[i+2])]++
			}
		}
	case *image.NRGBA:
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			row := src.Pix[src.PixOffset(bounds.Min.X, y):src.PixOffset(bounds.Max.X, y)]
			for i := 0; i+3 < len(row); i += 4 {
				histogram[luminance(row[i], row[i+1], row[i+2])]++
			}
		}
	case *image.Gray:
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			row := src.Pix[src.PixOffset(bounds.Min.X, y):src.PixOffset(bounds.Max.X, y)]
			for _, v := range row {
				histogram[v]++
			}
		}
	case *image.YCbCr:
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			row := src.Y[src.YOffset(bounds.Min.X, y):src.YOffset(bounds.Max.X, y)]
			for _, v := range row {
				histogram[v]++
			}
		}
	default:
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			for x := bounds.Min.X; x < bounds.Max.X; x++ {
				histogram[color.GrayModel.Convert(img.At(x, y)).(color.Gray).Y]++
			}
		}
	}
}

// luminance is the integer ITU-R BT.601 luma of an 8-bit RGB pixel.
func luminance(r, g, b uint8) uint8 {
	return uint8((299*uint32(r) + 587*uint32(g) + 114*uint32(b) + 500) / 1000) // #nosec G115 -- at most (1000*255+500)/1000 = 255
}
