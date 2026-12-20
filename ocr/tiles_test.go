package ocr

import (
	"image"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTileRects(t *testing.T) {
	page := image.Rect(0, 0, 1700, 2200)

	t.Run("one tile is the whole page", func(t *testing.T) {
		assert.Equal(t, []image.Rectangle{page}, TileRects(page, 1))
		assert.Equal(t, []image.Rectangle{page}, TileRects(page, 0), "an unsupported count falls back to the whole page")
		assert.Equal(t, []image.Rectangle{page}, TileRects(page, 3))
	})

	t.Run("two tiles cover the page and overlap by about 8 percent", func(t *testing.T) {
		rects := TileRects(page, 2)
		require.Len(t, rects, 2)
		top, bottom := rects[0], rects[1]

		assert.Equal(t, page.Min, top.Min, "the upper tile starts at the top left")
		assert.Equal(t, page.Max, bottom.Max, "the lower tile ends at the bottom right")
		assert.Equal(t, page.Dx(), top.Dx())
		assert.Equal(t, page.Dx(), bottom.Dx())
		assert.Equal(t, top.Dy(), bottom.Dy(), "both tiles have the same size, so both use the same pixel budget")

		overlap := top.Max.Y - bottom.Min.Y
		assert.Greater(t, overlap, 0, "no gap between the tiles")
		assert.InDelta(t, TileOverlap, float64(overlap)/float64(page.Dy()), 0.002)
		assert.InDelta(t, TileHeightFraction(2), float64(top.Dy())/float64(page.Dy()), 0.001)

		// Every row of the page is in at least one tile.
		assert.LessOrEqual(t, bottom.Min.Y, top.Max.Y)
		assert.True(t, top.Union(bottom).Eq(page))
	})

	t.Run("an offset page keeps its origin", func(t *testing.T) {
		offset := image.Rect(10, 20, 110, 220)
		rects := TileRects(offset, 2)
		require.Len(t, rects, 2)
		assert.Equal(t, 20, rects[0].Min.Y)
		assert.Equal(t, 220, rects[1].Max.Y)
		assert.True(t, rects[0].Union(rects[1]).Eq(offset))
	})

	t.Run("odd heights leave no gap", func(t *testing.T) {
		for height := 3; height < 400; height += 7 {
			rects := TileRects(image.Rect(0, 0, 50, height), 2)
			if len(rects) == 1 {
				continue
			}
			assert.LessOrEqual(t, rects[1].Min.Y, rects[0].Max.Y, "height %d", height)
			assert.Equal(t, height, rects[0].Union(rects[1]).Dy(), "height %d", height)
		}
	})

	t.Run("a degenerate page is not split", func(t *testing.T) {
		tiny := image.Rect(0, 0, 10, 1)
		assert.Equal(t, []image.Rectangle{tiny}, TileRects(tiny, 2))
	})
}

func TestTilePromptNote(t *testing.T) {
	assert.Empty(t, TilePromptNote(0, 1))
	assert.Contains(t, TilePromptNote(0, 2), "UPPER part of one page")
	assert.Contains(t, TilePromptNote(1, 2), "LOWER part of one page")
}

func TestJoinTileTexts(t *testing.T) {
	lines := func(l ...string) string { return strings.Join(l, "\n") }

	tests := []struct {
		name        string
		top, bottom string
		want        string
	}{
		{
			name:   "duplicated seam lines are kept once",
			top:    lines("Dear Jane Doe,", "thank you for your payment", "of 120.00 to Acme Corp.", "Your next invoice is due"),
			bottom: lines("of 120.00 to Acme Corp.", "Your next invoice is due", "on 1 March.", "Sincerely, John Doe"),
			want:   lines("Dear Jane Doe,", "thank you for your payment", "of 120.00 to Acme Corp.", "Your next invoice is due", "on 1 March.", "Sincerely, John Doe"),
		},
		{
			name:   "spacing, case and markdown differences do not hide a duplicate",
			top:    lines("| Item | Qty |", "| Widget | 2 |", "| **Total due** | 12.00 |"),
			bottom: lines("|Total   due|12.00|", "Payment within 30 days"),
			want:   lines("| Item | Qty |", "| Widget | 2 |", "| **Total due** | 12.00 |", "Payment within 30 days"),
		},
		{
			name:   "blank lines around the seam are ignored",
			top:    lines("First paragraph ends here.", "", "Second paragraph starts here", ""),
			bottom: lines("", "Second paragraph starts here", "", "and continues below the cut."),
			want:   lines("First paragraph ends here.", "", "Second paragraph starts here", "", "and continues below the cut."),
		},
		{
			name:   "no common line keeps both texts in full",
			top:    lines("Upper half line one", "Upper half line two"),
			bottom: lines("Lower half line one", "Lower half line two"),
			want:   lines("Upper half line one", "Upper half line two", "Lower half line one", "Lower half line two"),
		},
		{
			name:   "a fragment at the end of the upper text is dropped when the lower text has the whole line",
			top:    lines("Account holder: Jane Doe", "Account number: 1234 5678", "Balance carried forw"),
			bottom: lines("Account number: 1234 5678", "Balance carried forward: 250.00", "Interest: 1.20"),
			want:   lines("Account holder: Jane Doe", "Account number: 1234 5678", "Balance carried forward: 250.00", "Interest: 1.20"),
		},
		{
			name:   "a fragment at the start of the lower text is dropped when the upper text has the whole line",
			top:    lines("Account holder: Jane Doe", "Opening balance: 100.00", "Account number: 1234 5678"),
			bottom: lines("balance: 100.00", "Account number: 1234 5678", "Interest: 1.20"),
			want:   lines("Account holder: Jane Doe", "Opening balance: 100.00", "Account number: 1234 5678", "Interest: 1.20"),
		},
		{
			name:   "a last upper line that is not part of the next lower line is kept",
			top:    lines("Account number: 1234 5678", "Handwritten note in the margin"),
			bottom: lines("Account number: 1234 5678", "Interest: 1.20"),
			// No clear alignment: the note is not a fragment of "Interest".
			want: lines("Account number: 1234 5678", "Handwritten note in the margin", "Account number: 1234 5678", "Interest: 1.20"),
		},
		{
			name:   "a first lower line that is not part of the upper text is kept",
			top:    lines("Opening balance: 100.00", "Account number: 1234 5678"),
			bottom: lines("Stamp: RECEIVED", "Account number: 1234 5678", "Interest: 1.20"),
			want:   lines("Opening balance: 100.00", "Account number: 1234 5678", "Stamp: RECEIVED", "Account number: 1234 5678", "Interest: 1.20"),
		},
		{
			name:   "rulers and empty table rows alone are no evidence",
			top:    lines("Section A", "---"),
			bottom: lines("---", "Section B"),
			want:   lines("Section A", "---", "---", "Section B"),
		},
		{
			name:   "a ruler inside a duplicated block is removed with it",
			top:    lines("Invoice 2026-001", "---", "Customer: Jane Doe"),
			bottom: lines("---", "Customer: Jane Doe", "Total: 12.00"),
			want:   lines("Invoice 2026-001", "---", "Customer: Jane Doe", "Total: 12.00"),
		},
		{
			name:   "a short identical line is not enough",
			top:    lines("Row one", "N/A"),
			bottom: lines("N/A", "Row two"),
			want:   lines("Row one", "N/A", "N/A", "Row two"),
		},
		{
			name:   "the lower text entirely inside the overlap adds nothing",
			top:    lines("Line one of the page", "Line two of the page"),
			bottom: lines("Line two of the page"),
			want:   lines("Line one of the page", "Line two of the page"),
		},
		{
			name:   "an empty upper half",
			top:    "",
			bottom: lines("Only the lower half has text"),
			want:   "Only the lower half has text",
		},
		{
			name:   "an empty lower half",
			top:    lines("Only the upper half has text", ""),
			bottom: "  \n",
			want:   "Only the upper half has text",
		},
		{
			name:   "the longest duplicated block wins over a shorter one",
			top:    lines("Header", "Item A 1.00", "Item B 2.00", "Item A 1.00", "Item B 2.00"),
			bottom: lines("Item A 1.00", "Item B 2.00", "Item A 1.00", "Item B 2.00", "Total 6.00"),
			want:   lines("Header", "Item A 1.00", "Item B 2.00", "Item A 1.00", "Item B 2.00", "Total 6.00"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, JoinTileTexts(tc.top, tc.bottom))
		})
	}
}

// Whatever the join decides, no line with content from either tile may
// disappear unless the other tile holds it (or the line it is a fragment of).
func TestJoinTileTextsNeverLosesALine(t *testing.T) {
	top := "Alpha line 1\nBravo line 2\nCharlie line 3\nDelta line 4\nEcho li"
	bottom := "ta line 4\nEcho line 5\nFoxtrot line 6\nGolf line 7"
	joined := JoinTileTexts(top, bottom)

	for _, want := range []string{"Alpha line 1", "Bravo line 2", "Charlie line 3", "Delta line 4", "Echo line 5", "Foxtrot line 6", "Golf line 7"} {
		assert.Contains(t, joined, want)
	}
}
