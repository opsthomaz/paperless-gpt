package main

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noisyTestImage returns an image that compresses poorly, so the JPEG quality
// has a clear effect on the encoded size.
func noisyTestImage(width, height int) image.Image {
	rng := rand.New(rand.NewSource(1))
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, color.RGBA{R: uint8(rng.Intn(256)), G: uint8(rng.Intn(256)), B: uint8(rng.Intn(256)), A: 255})
		}
	}
	return img
}

func encodedJPEGSize(t *testing.T, img image.Image, quality int) int {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}))
	return buf.Len()
}

func setImageEncodingLimits(t *testing.T, quality, maxFileBytes int) {
	t.Helper()
	oldQuality, oldMaxBytes := imageJPEGQuality, imageMaxFileBytes
	imageJPEGQuality, imageMaxFileBytes = quality, maxFileBytes
	t.Cleanup(func() { imageJPEGQuality, imageMaxFileBytes = oldQuality, oldMaxBytes })
}

func TestEncodePageJPEG_QualityUnsetKeepsDefault(t *testing.T) {
	img := noisyTestImage(200, 200)
	setImageEncodingLimits(t, 0, 0)

	buf, encoded, err := encodePageJPEG(img)
	require.NoError(t, err)
	assert.Equal(t, encodedJPEGSize(t, img, jpeg.DefaultQuality), buf.Len())
	assert.Equal(t, img.Bounds(), encoded.Bounds())
}

func TestEncodePageJPEG_UsesConfiguredQuality(t *testing.T) {
	img := noisyTestImage(200, 200)
	for _, quality := range []int{40, 85, 100} {
		setImageEncodingLimits(t, quality, 0)

		buf, encoded, err := encodePageJPEG(img)
		require.NoError(t, err)
		assert.Equal(t, encodedJPEGSize(t, img, quality), buf.Len(), "quality %d", quality)
		assert.Equal(t, img.Bounds(), encoded.Bounds())
	}
}

// Over IMAGE_MAX_FILE_BYTES the quality goes down in steps of 5 from the
// configured value and stops at the first step that fits; the image is not
// resized while a quality step is enough.
func TestEncodePageJPEG_ReducesFromConfiguredQuality(t *testing.T) {
	img := noisyTestImage(200, 200)
	sizeAt := func(quality int) int { return encodedJPEGSize(t, img, quality) }
	require.Greater(t, sizeAt(95), sizeAt(90))
	require.Greater(t, sizeAt(90), sizeAt(85))

	// 95 does not fit, 90 does: one step down.
	setImageEncodingLimits(t, 95, sizeAt(90))
	buf, encoded, err := encodePageJPEG(img)
	require.NoError(t, err)
	assert.Equal(t, sizeAt(90), buf.Len())
	assert.Equal(t, img.Bounds(), encoded.Bounds())

	// The first step is below the configured quality, never above it: with 70
	// configured the unconfigured path's first step (85) must not be tried.
	setImageEncodingLimits(t, 70, sizeAt(65))
	buf, encoded, err = encodePageJPEG(img)
	require.NoError(t, err)
	assert.Equal(t, sizeAt(65), buf.Len())
	assert.Equal(t, img.Bounds(), encoded.Bounds())
}

// When no quality step down to 60 fits, the image is resized and the result
// respects the byte limit's scale.
func TestEncodePageJPEG_ResizesWhenQualityIsNotEnough(t *testing.T) {
	img := noisyTestImage(200, 200)
	limit := encodedJPEGSize(t, img, 60) / 4
	setImageEncodingLimits(t, 85, limit)

	buf, encoded, err := encodePageJPEG(img)
	require.NoError(t, err)
	assert.Less(t, encoded.Bounds().Dx(), img.Bounds().Dx())
	assert.Less(t, buf.Len(), encodedJPEGSize(t, img, 60))
}

func TestParseImageJPEGQuality(t *testing.T) {
	quality, err := parseImageJPEGQuality("")
	require.NoError(t, err)
	assert.Equal(t, 0, quality, "unset keeps the built-in behaviour")

	for raw, want := range map[string]int{"1": 1, "85": 85, "100": 100} {
		quality, err := parseImageJPEGQuality(raw)
		require.NoError(t, err, raw)
		assert.Equal(t, want, quality)
	}

	for _, raw := range []string{"0", "101", "-5", "high", "85.5"} {
		_, err := parseImageJPEGQuality(raw)
		assert.Error(t, err, raw)
	}
}
