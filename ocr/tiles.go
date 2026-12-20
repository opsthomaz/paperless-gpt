package ocr

import (
	"fmt"
	"image"
	"strings"
	"unicode"
)

// TileOverlap is the share of the page height that two neighbouring tiles
// have in common. A text line that the cut runs through is whole in at least
// one of them.
const TileOverlap = 0.08

// maxSeamLines bounds how many lines at the seam are compared when two tile
// transcriptions are joined. The overlap holds a handful of lines; small
// print or table rows a few more.
const maxSeamLines = 25

// minSeamEvidence is the number of letters and digits the duplicated lines
// must add up to before they are removed. Rulers and empty table rows repeat
// all over a page and prove nothing about the seam.
const minSeamEvidence = 6

// NormalizeTiles maps an OCR_PAGE_TILES value to a supported tile count: 1
// (the whole page) or 2 (upper and lower half).
func NormalizeTiles(tiles int) int {
	if tiles == 2 {
		return 2
	}
	return 1
}

// TileHeightFraction is the share of the page height one tile covers.
func TileHeightFraction(tiles int) float64 {
	if NormalizeTiles(tiles) == 1 {
		return 1
	}
	return 0.5 + TileOverlap/2
}

// TileRects splits a page into tiles from top to bottom. With two tiles each
// one reaches TileOverlap/2 of the page height past the middle, so together
// they cover the whole page and share a band of TileOverlap around it.
func TileRects(bounds image.Rectangle, tiles int) []image.Rectangle {
	if NormalizeTiles(tiles) == 1 || bounds.Dy() < 2 {
		return []image.Rectangle{bounds}
	}
	half := int(float64(bounds.Dy())*TileHeightFraction(2) + 0.5)
	if half >= bounds.Dy() {
		return []image.Rectangle{bounds}
	}
	top := image.Rect(bounds.Min.X, bounds.Min.Y, bounds.Max.X, bounds.Min.Y+half)
	bottom := image.Rect(bounds.Min.X, bounds.Max.Y-half, bounds.Max.X, bounds.Max.Y)
	return []image.Rectangle{top, bottom}
}

// TilePromptNote is appended to the OCR prompt for one tile of a page, so the
// model knows that the image is part of a page and where the rest is.
func TilePromptNote(index, tiles int) string {
	if NormalizeTiles(tiles) == 1 {
		return ""
	}
	part, other := "UPPER", "lower"
	edge := "bottom"
	if index > 0 {
		part, other = "LOWER", "upper"
		edge = "top"
	}
	return fmt.Sprintf("\n\nNote: this image is the %s part of one page; the %s part is transcribed separately. "+
		"Transcribe only what is visible in this image, completely, including text at the %s edge. "+
		"Do not add what you expect on the rest of the page, and do not mention that the page is split.", part, other, edge)
}

// JoinTileTexts joins the transcriptions of the upper and lower tile of one
// page. The tiles overlap, so the lines in the overlap are in both texts:
// when the last lines of the upper text equal the first lines of the lower
// text they are kept once.
//
// The cut may run through a line, which then is a fragment at the very end of
// the upper text or at the very start of the lower one. Such a fragment is
// dropped only when the neighbouring text holds the line it is a part of.
// Whenever the texts do not line up clearly, both are kept in full: a
// duplicated line can be seen and removed, a lost one cannot.
func JoinTileTexts(top, bottom string) string {
	top = strings.TrimRight(top, " \t\r\n")
	bottom = strings.Trim(bottom, "\r\n")
	if strings.TrimSpace(top) == "" {
		return strings.TrimSpace(bottom)
	}
	if strings.TrimSpace(bottom) == "" {
		return top
	}

	topLines := strings.Split(top, "\n")
	bottomLines := strings.Split(bottom, "\n")
	// Blank lines carry no evidence and differ between two transcriptions of
	// the same lines, so the comparison runs over the lines with content.
	topIdx := contentLineIndexes(topLines)
	bottomIdx := contentLineIndexes(bottomLines)

	type alignment struct{ dropTop, dropBottom, lines int }
	best := alignment{lines: 0}
	for _, candidate := range []struct{ dropTop, dropBottom int }{{0, 0}, {1, 0}, {0, 1}, {1, 1}} {
		t := topIdx[:len(topIdx)-min(candidate.dropTop, len(topIdx))]
		b := bottomIdx[min(candidate.dropBottom, len(bottomIdx)):]
		k := seamOverlap(topLines, t, bottomLines, b)
		if k == 0 || k <= best.lines {
			continue
		}
		// The line after the duplicated block in the lower text, and the one
		// before it in the upper text: what a fragment has to be a part of.
		if candidate.dropTop == 1 {
			if k >= len(b) || !isFragmentOf(topLines[topIdx[len(topIdx)-1]], bottomLines[b[k]]) {
				continue
			}
		}
		if candidate.dropBottom == 1 {
			if k >= len(t) || !isFragmentOf(bottomLines[bottomIdx[0]], topLines[t[len(t)-k-1]]) {
				continue
			}
		}
		best = alignment{dropTop: candidate.dropTop, dropBottom: candidate.dropBottom, lines: k}
	}
	if best.lines == 0 {
		return top + "\n" + bottom
	}

	keptTop := topLines
	if best.dropTop == 1 {
		keptTop = topLines[:topIdx[len(topIdx)-1]]
	}
	// Continue the lower text after the last duplicated line.
	lastDuplicate := bottomIdx[best.dropBottom+best.lines-1]
	rest := bottomLines[lastDuplicate+1:]
	joined := strings.TrimRight(strings.Join(keptTop, "\n"), " \t\r\n")
	if tail := strings.TrimRight(strings.Join(rest, "\n"), " \t\r\n"); strings.TrimSpace(tail) != "" {
		joined += "\n" + tail
	}
	return joined
}

// seamOverlap returns the largest k for which the last k content lines of the
// upper text equal the first k content lines of the lower text, or 0 when
// there is none with enough evidence. t and b index the content lines.
func seamOverlap(topLines []string, t []int, bottomLines []string, b []int) int {
	limit := min(min(len(t), len(b)), maxSeamLines)
	for k := limit; k >= 1; k-- {
		evidence := 0
		match := true
		for i := 0; i < k; i++ {
			upper := topLines[t[len(t)-k+i]]
			lower := bottomLines[b[i]]
			if seamLineKey(upper) != seamLineKey(lower) {
				match = false
				break
			}
			evidence += countLettersAndDigits(upper)
		}
		if match && evidence >= minSeamEvidence {
			return k
		}
	}
	return 0
}

func contentLineIndexes(lines []string) []int {
	indexes := make([]int, 0, len(lines))
	for i, line := range lines {
		if strings.TrimSpace(line) != "" {
			indexes = append(indexes, i)
		}
	}
	return indexes
}

// seamLineKey reduces a line to what two transcriptions of the same printed
// line agree on: its letters and digits, without case. Spacing, table pipes
// and emphasis marks differ from one answer to the next. A line without any
// letter or digit is compared as it is written.
func seamLineKey(line string) string {
	var b strings.Builder
	for _, r := range line {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	if b.Len() == 0 {
		return "\x00" + strings.Join(strings.Fields(line), " ")
	}
	return b.String()
}

// isFragmentOf reports whether fragment is a cut-off piece of whole: the same
// line, or its beginning or end, by at least three letters or digits.
func isFragmentOf(fragment, whole string) bool {
	f, w := seamLineKey(fragment), seamLineKey(whole)
	if strings.HasPrefix(f, "\x00") || strings.HasPrefix(w, "\x00") {
		return f == w
	}
	if len([]rune(f)) < 3 {
		return false
	}
	return strings.HasPrefix(w, f) || strings.HasSuffix(w, f)
}
