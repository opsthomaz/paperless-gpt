package ocr

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A4 at about 150 DPI: large enough for the per-million threshold to mean
// something, small enough to keep the test fast.
const (
	blankTestWidth  = 1240
	blankTestHeight = 1754
)

func uniformPage(c color.Color) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, blankTestWidth, blankTestHeight))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: c}, image.Point{}, draw.Src)
	return img
}

// scannedPaper is a blank sheet as a scanner sees it: off-white with sensor
// noise of a few luminance levels.
func scannedPaper(seed int64) *image.RGBA {
	rng := rand.New(rand.NewSource(seed))
	img := image.NewRGBA(image.Rect(0, 0, blankTestWidth, blankTestHeight))
	for i := 0; i < len(img.Pix); i += 4 {
		v := uint8(236 + rng.Intn(7) - 3)
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = v, v, v-2, 255
	}
	return img
}

// drawMark paints a filled rectangle, standing in for ink.
func drawMark(img *image.RGBA, x, y, w, h int, c color.Color) {
	draw.Draw(img, image.Rect(x, y, x+w, y+h), &image.Uniform{C: c}, image.Point{}, draw.Src)
}

func TestIsBlankImage(t *testing.T) {
	ink := color.RGBA{R: 30, G: 30, B: 30, A: 255}
	pencil := color.RGBA{R: 190, G: 190, B: 190, A: 255}

	t.Run("a white page is blank", func(t *testing.T) {
		blank, stats := IsBlankImage(uniformPage(color.White))
		assert.True(t, blank, "%+v", stats)
		assert.Equal(t, 255, stats.Background)
		assert.Zero(t, stats.InkFraction)
	})

	t.Run("blank scanned paper with sensor noise is blank", func(t *testing.T) {
		blank, stats := IsBlankImage(scannedPaper(1))
		assert.True(t, blank, "%+v", stats)
	})

	t.Run("blank scanned paper stays blank after JPEG compression", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, jpeg.Encode(&buf, scannedPaper(2), &jpeg.Options{Quality: 92}))
		decoded, err := jpeg.Decode(&buf)
		require.NoError(t, err)
		blank, stats := IsBlankImage(decoded)
		assert.True(t, blank, "%+v", stats)
	})

	t.Run("a black page is blank too", func(t *testing.T) {
		blank, stats := IsBlankImage(uniformPage(color.Black))
		assert.True(t, blank, "%+v", stats)
	})

	t.Run("a page with one line of text is not blank", func(t *testing.T) {
		img := scannedPaper(3)
		for i := 0; i < 40; i++ { // 40 characters of roughly 12 x 18 px
			drawMark(img, 150+i*20, 300, 9, 18, ink)
		}
		blank, stats := IsBlankImage(img)
		assert.False(t, blank, "%+v", stats)
	})

	t.Run("a page with nothing but a page number is not blank", func(t *testing.T) {
		img := scannedPaper(4)
		// Two digits at 150 DPI: thin strokes, about 150 pixels of ink.
		drawMark(img, 610, 1680, 3, 18, ink)
		drawMark(img, 620, 1680, 3, 18, ink)
		drawMark(img, 620, 1680, 10, 3, ink)
		blank, stats := IsBlankImage(img)
		assert.False(t, blank, "%+v", stats)
	})

	t.Run("a faint pencil note is not blank", func(t *testing.T) {
		img := scannedPaper(5)
		for i := 0; i < 12; i++ {
			drawMark(img, 200+i*22, 500, 8, 16, pencil)
		}
		blank, stats := IsBlankImage(img)
		assert.False(t, blank, "%+v", stats)
	})

	t.Run("a page with a shadow gradient is left to the model", func(t *testing.T) {
		img := uniformPage(color.White)
		for y := 0; y < blankTestHeight; y++ {
			v := uint8(255 - y*60/blankTestHeight)
			drawMark(img, 0, y, blankTestWidth, 1, color.RGBA{R: v, G: v, B: v, A: 255})
		}
		blank, stats := IsBlankImage(img)
		assert.False(t, blank, "%+v", stats)
	})

	t.Run("an empty image is not called blank", func(t *testing.T) {
		blank, _ := IsBlankImage(image.NewRGBA(image.Rect(0, 0, 0, 0)))
		assert.False(t, blank)
	})

	t.Run("the buffer fast paths agree with the generic path", func(t *testing.T) {
		rgba := scannedPaper(6)
		drawMark(rgba, 100, 100, 30, 30, ink)
		gray := image.NewGray(rgba.Bounds())
		draw.Draw(gray, gray.Bounds(), rgba, image.Point{}, draw.Src)
		nrgba := image.NewNRGBA(rgba.Bounds())
		draw.Draw(nrgba, nrgba.Bounds(), rgba, image.Point{}, draw.Src)

		_, want := IsBlankImage(struct{ image.Image }{rgba}) // forces the generic path
		for name, img := range map[string]image.Image{"rgba": rgba, "nrgba": nrgba} {
			_, got := IsBlankImage(img)
			assert.InDelta(t, want.InkFraction, got.InkFraction, 1e-6, name)
			assert.InDelta(t, want.StdDev, got.StdDev, 0.5, name)
		}
		_, got := IsBlankImage(gray)
		assert.InDelta(t, want.InkFraction, got.InkFraction, 1e-4, "gray")
	})
}

// The thresholds are part of the contract: a looser value silently drops
// pages. Changing one must be a decision, not a side effect.
func TestBlankThresholds(t *testing.T) {
	assert.Equal(t, 24, BlankInkContrast)
	assert.Equal(t, 0.00002, BlankMaxInkFraction)
	assert.Equal(t, 5.0, BlankMaxLuminanceStdDev)

	// Exactly at the ink limit is still blank, one mark above it is not.
	img := uniformPage(color.White)
	pixels := float64(blankTestWidth * blankTestHeight)
	limit := int(math.Floor(BlankMaxInkFraction * pixels))
	require.Greater(t, limit, 10)
	drawMark(img, 10, 10, limit, 1, color.Black)
	blank, stats := IsBlankImage(img)
	assert.True(t, blank, "%+v", stats)
	drawMark(img, 10, 12, 2, 1, color.Black)
	blank, stats = IsBlankImage(img)
	assert.False(t, blank, "%+v", stats)
}
