package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"testing"

	"paperless-gpt/ocr"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// degenerateOnPageProvider transcribes every page except one, for which it
// reports degenerate output the way the LLM provider does.
type degenerateOnPageProvider struct {
	degeneratePage int
	// noText makes the degenerate page one the model found no text on.
	noText bool
	// everyPage makes every page degenerate, not only degeneratePage.
	everyPage bool
	pages     []int
}

func (p *degenerateOnPageProvider) ProcessImage(_ context.Context, _ []byte, pageNumber int) (*ocr.OCRResult, error) {
	p.pages = append(p.pages, pageNumber)
	if p.everyPage {
		pageNumber = p.degeneratePage
	}
	if pageNumber == p.degeneratePage && p.noText {
		return nil, &ocr.DegenerateOutputError{
			Reason: ocr.DegenerateReasonCommentary,
			Detail: "134 commentary characters against 0 transcribed",
			Result: &ocr.OCRResult{},
			NoText: true,
		}
	}
	if pageNumber == p.degeneratePage {
		return nil, &ocr.DegenerateOutputError{
			Reason: ocr.DegenerateReasonRepetition,
			Detail: "a 12-byte unit repeats 400 times",
			Result: &ocr.OCRResult{Text: fmt.Sprintf("page %d rejected model output", pageNumber)},
		}
	}
	return &ocr.OCRResult{Text: fmt.Sprintf("page %d scanned document text", pageNumber)}, nil
}

func TestParseDegeneratePageAction(t *testing.T) {
	assert.Equal(t, degeneratePageActionFail, parseDegeneratePageAction(""))
	assert.Equal(t, degeneratePageActionFail, parseDegeneratePageAction("fail"))
	assert.Equal(t, degeneratePageActionFail, parseDegeneratePageAction("nonsense"))
	assert.Equal(t, degeneratePageActionSkip, parseDegeneratePageAction(" Skip "))
	assert.Equal(t, degeneratePageActionAccept, parseDegeneratePageAction("ACCEPT"))
}

func TestProcessDocumentOCR_DegeneratePagePolicy(t *testing.T) {
	pdfContent, err := os.ReadFile("tests/pdf/five-pager.pdf")
	require.NoError(t, err)

	prevSkip, prevAction := ocrSkipFailedPages, ocrDegeneratePageAction
	t.Cleanup(func() { ocrSkipFailedPages, ocrDegeneratePageAction = prevSkip, prevAction })
	// One page at a time, so the order of the provider calls is the page order.
	t.Setenv("OCR_PAGE_CONCURRENCY", "1")

	noTextPage, everyPage := false, false
	run := func(t *testing.T, mode string) (*ProcessedDocument, *degenerateOnPageProvider, error) {
		env := newTestEnv(t)
		t.Cleanup(env.teardown)
		require.NoError(t, env.db.AutoMigrate(&OCRPageResult{}))
		const documentID = 2042
		env.setMockResponse(fmt.Sprintf("/api/documents/%d/download/", documentID), func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(pdfContent)
		})
		env.client.CacheFolder = t.TempDir()

		provider := &degenerateOnPageProvider{degeneratePage: 3, noText: noTextPage, everyPage: everyPage}
		app := &App{Client: env.client, Database: env.db, ocrProvider: provider, ocrProcessMode: mode}
		processed, err := app.ProcessDocumentOCR(context.Background(), documentID, OCROptions{
			LimitPages:     0,
			ProcessMode:    mode,
			PromptOverride: "OCR",
		}, "")
		return processed, provider, err
	}

	for _, mode := range []string{"image", "pdf"} {
		t.Run(mode+": fail stops the run at the degenerate page", func(t *testing.T) {
			ocrSkipFailedPages = false
			ocrDegeneratePageAction = parseDegeneratePageAction("")

			processed, provider, err := run(t, mode)
			require.Error(t, err)
			assert.Nil(t, processed)
			assert.NotNil(t, ocr.AsDegenerateOutput(err), "callers must be able to recognize the failure: %v", err)
			assert.Equal(t, []int{1, 2, 3}, provider.pages, "the run stops at the degenerate page")
		})

		t.Run(mode+": with skipped failed pages the run goes on, but the document is not complete", func(t *testing.T) {
			// OCR_SKIP_FAILED_PAGES must not be able to produce a document
			// that looks complete: the garbage page stays a failed page.
			ocrSkipFailedPages = true
			ocrDegeneratePageAction = parseDegeneratePageAction("")

			processed, provider, err := run(t, mode)
			require.NoError(t, err)
			assert.Equal(t, []int{1, 2, 3, 4, 5}, provider.pages)
			assert.False(t, processed.Complete)
			assert.Equal(t, "4 of 5 pages transcribed; page 3 failed", processed.IncompleteReason)
			assert.Equal(t, 5, processed.TotalPages)
			assert.Equal(t, 4, processed.PagesStored)
			assert.NotContains(t, processed.Text, "rejected model output")
		})

		t.Run(mode+": skip goes on without the page, and the document is not complete", func(t *testing.T) {
			ocrSkipFailedPages = false
			ocrDegeneratePageAction = degeneratePageActionSkip

			processed, provider, err := run(t, mode)
			require.NoError(t, err)
			assert.Equal(t, []int{1, 2, 3, 4, 5}, provider.pages)
			assert.Contains(t, processed.Text, "page 2 scanned document text")
			assert.Contains(t, processed.Text, "page 4 scanned document text")
			assert.NotContains(t, processed.Text, "rejected model output")
			assert.False(t, processed.Complete)
			assert.Equal(t, "4 of 5 pages transcribed; page 3 failed", processed.IncompleteReason)
		})

		t.Run(mode+": accept stores the output as before", func(t *testing.T) {
			ocrSkipFailedPages = false
			ocrDegeneratePageAction = degeneratePageActionAccept

			processed, _, err := run(t, mode)
			require.NoError(t, err)
			assert.Contains(t, processed.Text, "page 3 rejected model output")
			assert.True(t, processed.Complete)
		})

		// A page the model found no text on is a page without text, not a
		// page with garbage. It never fails the document, whatever the
		// settings: it is asked for once more and then stored as it is.
		for _, tc := range []struct {
			name      string
			skipPages bool
			action    string
		}{
			{name: "by default", action: degeneratePageActionFail},
			{name: "with skipped failed pages", skipPages: true, action: degeneratePageActionFail},
			{name: "with action skip", action: degeneratePageActionSkip},
			{name: "with action accept", action: degeneratePageActionAccept},
		} {
			t.Run(mode+": a page without text is stored as a low-text page "+tc.name, func(t *testing.T) {
				noTextPage = true
				t.Cleanup(func() { noTextPage = false })
				ocrSkipFailedPages = tc.skipPages
				ocrDegeneratePageAction = tc.action

				processed, provider, err := run(t, mode)
				require.NoError(t, err)
				assert.Equal(t, []int{1, 2, 3, 3, 4, 5}, provider.pages, "the page without text is asked for twice")
				assert.Contains(t, processed.Text, "page 2 scanned document text")
				assert.Contains(t, processed.Text, "page 4 scanned document text")
				assert.NotContains(t, processed.Text, "page 3")
				assert.True(t, processed.Complete, "a page without text does not make the document incomplete")
				assert.Equal(t, 5, processed.PagesStored)
			})
		}

		t.Run(mode+": a document of garbage pages fails as degenerate", func(t *testing.T) {
			everyPage = true
			t.Cleanup(func() { everyPage = false })
			ocrSkipFailedPages = true
			ocrDegeneratePageAction = degeneratePageActionSkip

			processed, provider, err := run(t, mode)
			require.Error(t, err)
			assert.Nil(t, processed)
			assert.Equal(t, []int{1, 2, 3, 4, 5}, provider.pages)
			require.NotNil(t, ocr.AsDegenerateOutput(err))
			reason, giveUp := ocrGiveUpReason(err, 1)
			assert.True(t, giveUp)
			assert.Equal(t, "OCR produced degenerate output", reason)
		})
	}
}

func TestAllPagesFailedError(t *testing.T) {
	garbage := &ocr.DegenerateOutputError{Reason: ocr.DegenerateReasonRepetition}

	// Every page failed with degenerate output: the error stays degenerate.
	assert.NotNil(t, ocr.AsDegenerateOutput(allPagesFailedError(7, map[int]error{0: garbage, 1: fmt.Errorf("page 2: %w", garbage)})))
	// A page that failed for another reason may succeed on a retry.
	assert.Nil(t, ocr.AsDegenerateOutput(allPagesFailedError(7, map[int]error{0: garbage, 1: fmt.Errorf("timeout")})))
}

func TestParseVisionLLMStopSequences(t *testing.T) {
	for _, raw := range []string{"", "   ", ",", " , ,"} {
		assert.Empty(t, parseVisionLLMStopSequences(raw), "%q must not set the parameter", raw)
	}
	assert.Equal(t, []string{"<|im_end|>"}, parseVisionLLMStopSequences("<|im_end|>"))
	assert.Equal(t, []string{"<|im_end|>", "END"}, parseVisionLLMStopSequences(" <|im_end|> , END ,, END"))
	assert.Equal(t, []string{"a", "b", "c", "d"}, parseVisionLLMStopSequences("a,b,c,d,e"), "the API takes at most four")
}

func TestParseVisionLLMFrequencyPenalty(t *testing.T) {
	for _, raw := range []string{"", "   ", "0", "0.0", "abc", "NaN", "2.5", "-3", "Inf"} {
		assert.Nil(t, parseVisionLLMFrequencyPenalty(raw), "%q must not set the parameter", raw)
	}
	for raw, want := range map[string]float64{"0.3": 0.3, " 1 ": 1, "-0.5": -0.5, "2": 2} {
		got := parseVisionLLMFrequencyPenalty(raw)
		require.NotNil(t, got, raw)
		assert.InDelta(t, want, *got, 1e-9)
	}
}
