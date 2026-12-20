package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"paperless-gpt/internal/llmerrors"
	"paperless-gpt/ocr"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// --- test doubles ---------------------------------------------------------

// fakePageSource is a document whose pages are described instead of rendered.
type fakePageSource struct {
	pages    int
	checksum string
	blank    map[int]bool // 0-based pages whose image is blank
	// onRender is called for every render, before the page is returned.
	onRender func(index int)
	closed   atomic.Bool
}

func (s *fakePageSource) NumPages() int    { return s.pages }
func (s *fakePageSource) Available() int   { return s.pages }
func (s *fakePageSource) Checksum() string { return s.checksum }
func (s *fakePageSource) Close()           { s.closed.Store(true) }

func (s *fakePageSource) RenderPage(_ context.Context, index, tiles int) (*renderedPage, error) {
	if s.onRender != nil {
		s.onRender(index)
	}
	page := &renderedPage{BlankKnown: true, Blank: s.blank[index]}
	for tile := 0; tile < max(tiles, 1); tile++ {
		page.Tiles = append(page.Tiles, []byte(fmt.Sprintf("image of page %d tile %d", index+1, tile+1)))
		page.TileBlank = append(page.TileBlank, s.blank[index])
	}
	return page, nil
}

// fakeSourceClient is a Paperless client that only opens page sources. Every
// other method of the embedded (nil) interface panics, which is the point:
// the OCR pipeline must not need them.
type fakeSourceClient struct {
	ClientInterface
	source func() *fakePageSource
	opened []*fakePageSource
}

func (c *fakeSourceClient) OpenOCRPageSource(context.Context, int) (ocrPageSource, error) {
	source := c.source()
	c.opened = append(c.opened, source)
	return source, nil
}

// scriptedPageProvider answers per page (1-based) and attempt (0-based).
type scriptedPageProvider struct {
	mu       sync.Mutex
	answer   func(page, attempt int) (*ocr.OCRResult, error)
	calls    map[int]int
	inFlight int
	maxSeen  int
	delay    time.Duration
}

func pageText(page int) string {
	return fmt.Sprintf("page %d scanned document text", page)
}

func (p *scriptedPageProvider) ProcessImage(ctx context.Context, _ []byte, page int) (*ocr.OCRResult, error) {
	p.mu.Lock()
	if p.calls == nil {
		p.calls = map[int]int{}
	}
	attempt := p.calls[page]
	p.calls[page]++
	p.inFlight++
	p.maxSeen = max(p.maxSeen, p.inFlight)
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.inFlight--
		p.mu.Unlock()
	}()

	if p.delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(p.delay):
		}
	}
	if p.answer != nil {
		return p.answer(page, attempt)
	}
	return &ocr.OCRResult{Text: pageText(page)}, nil
}

func (p *scriptedPageProvider) calledPages() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	var pages []int
	for page, n := range p.calls {
		for i := 0; i < n; i++ {
			pages = append(pages, page)
		}
	}
	sort.Ints(pages)
	return pages
}

// pagesTestSetup is an App with a fake page source, a database with the OCR
// tables, and helpers to start runs.
type pagesTestSetup struct {
	t        *testing.T
	app      *App
	db       *gorm.DB
	client   *fakeSourceClient
	provider *scriptedPageProvider
	docID    int
}

var pagesTestDocID atomic.Int64

// newPrivateTestDB is an in-memory database of its own for one test, with
// every table, shared by the connections of its pool.
func newPrivateTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	name := fmt.Sprintf("file:ocr-test-%d?mode=memory&cache=shared", pagesTestDocID.Add(1))
	db, err := gorm.Open(sqlite.Open(name), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&ModificationHistory{}, &OCRPageResult{}, &OCRRun{}, &PendingReview{}, &DocumentFailure{}, &OCRRequeue{}))
	return db
}

func newPagesTestSetup(t *testing.T, pages int) *pagesTestSetup {
	t.Helper()
	db := newPrivateTestDB(t)

	prevSkip, prevAction := ocrSkipFailedPages, ocrDegeneratePageAction
	ocrSkipFailedPages, ocrDegeneratePageAction = false, degeneratePageActionFail
	t.Cleanup(func() { ocrSkipFailedPages, ocrDegeneratePageAction = prevSkip, prevAction })

	// The in-memory database is shared by the whole test binary: every setup
	// works on a document of its own.
	docID := int(900000 + pagesTestDocID.Add(1))
	checksum := fmt.Sprintf("checksum-of-document-%d", docID)
	client := &fakeSourceClient{}
	client.source = func() *fakePageSource { return &fakePageSource{pages: pages, checksum: checksum} }
	provider := &scriptedPageProvider{}
	app := &App{Client: client, Database: db, ocrProvider: provider, ocrProcessMode: "image", ocrProviderLabel: "test (fake/model)"}
	return &pagesTestSetup{t: t, app: app, db: db, client: client, provider: provider, docID: docID}
}

// run starts an OCR run the way the callers do: a run record, then the
// pipeline.
func (s *pagesTestSetup) run(ctx context.Context, trigger string, options OCROptions) (string, *ProcessedDocument, error) {
	s.t.Helper()
	jobID := generateJobID()
	if options.PromptOverride == "" {
		options.PromptOverride = "Transcribe the page."
	}
	options.ProcessMode = "image"
	require.NoError(s.t, CreateOCRRun(s.db, &OCRRun{JobID: jobID, DocumentID: s.docID, Trigger: trigger, ProcessMode: "image", LimitPages: options.LimitPages}))
	jobStore.addJob(&Job{ID: jobID, DocumentID: s.docID, Status: "in_progress", CreatedAt: time.Now(), UpdatedAt: time.Now()})
	processed, err := s.app.ProcessDocumentOCR(ctx, s.docID, options, jobID)
	status := "completed"
	if err != nil {
		status = "failed"
	}
	pagesDone, totalPages := jobStore.progress(jobID)
	jobStore.updateJobStatus(jobID, status, "")
	require.NoError(s.t, FinishOCRRun(s.db, jobID, status, "", pagesDone, totalPages, "", ""))
	return jobID, processed, err
}

func (s *pagesTestSetup) runRecord(jobID string) *OCRRun {
	s.t.Helper()
	run, err := GetOCRRunByJobID(s.db, jobID)
	require.NoError(s.t, err)
	return run
}

func (s *pagesTestSetup) storedPages(jobID string) map[int]OCRPageResult {
	s.t.Helper()
	pages, err := storedOCRPages(s.db, s.docID, jobID)
	require.NoError(s.t, err)
	return pages
}

// --- page rules -----------------------------------------------------------

// A page whose call ends cut off or refused fails: nothing is stored as its
// text and the document is not complete.
func TestOCRPage_TruncatedOrRefusedPageFailsAndStoresNothing(t *testing.T) {
	t.Setenv("OCR_PAGE_CONCURRENCY", "1")
	for _, tc := range []struct {
		name     string
		sentinel error
		result   *ocr.OCRResult // returned together with a nil error (old signalling)
	}{
		{name: "typed truncated error", sentinel: llmerrors.ErrTruncated},
		{name: "typed refused error", sentinel: llmerrors.ErrRefused},
		{name: "result flagged as cut off at the token limit", sentinel: llmerrors.ErrTruncated, result: &ocr.OCRResult{Text: "half a page of te", OcrLimitHit: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newPagesTestSetup(t, 4)
			s.provider.answer = func(page, _ int) (*ocr.OCRResult, error) {
				if page == 2 {
					if tc.result != nil {
						return tc.result, nil
					}
					return nil, fmt.Errorf("provider: %w", tc.sentinel)
				}
				return &ocr.OCRResult{Text: pageText(page)}, nil
			}

			jobID, processed, err := s.run(context.Background(), "auto", OCROptions{})

			require.Error(t, err)
			assert.Nil(t, processed)
			assert.ErrorIs(t, err, tc.sentinel)
			assert.Contains(t, err.Error(), "page 2")
			assert.Equal(t, []int{1, 2}, s.provider.calledPages(), "the run stops at the failed page; the page is not asked for again")

			stored := s.storedPages(jobID)
			assert.Contains(t, stored, 0)
			assert.NotContains(t, stored, 1, "nothing is stored for the failed page")
			run := s.runRecord(jobID)
			assert.False(t, run.Complete)
			assert.Equal(t, "2", run.FailedPages)
			assert.Equal(t, "1 of 4 pages transcribed; page 2 failed", run.IncompleteReason)
			assert.NotContains(t, run.FailedDetail, "half a page", "the record must not carry page text")
		})
	}
}

// An account problem stops the document at once. It is nobody's failed page.
func TestOCRPage_AccountErrorAbortsWithoutFailingAPage(t *testing.T) {
	t.Setenv("OCR_PAGE_CONCURRENCY", "1")
	s := newPagesTestSetup(t, 5)
	s.provider.answer = func(page, _ int) (*ocr.OCRResult, error) {
		if page >= 3 {
			return nil, fmt.Errorf("credit balance is too low: %w", llmerrors.ErrAccount)
		}
		return &ocr.OCRResult{Text: pageText(page)}, nil
	}

	jobID, processed, err := s.run(context.Background(), "auto", OCROptions{})

	require.Error(t, err)
	assert.Nil(t, processed)
	assert.ErrorIs(t, err, llmerrors.ErrAccount)
	assert.True(t, llmerrors.IsDocumentIndependent(err))
	assert.Equal(t, []int{1, 2, 3}, s.provider.calledPages(), "no further page is tried once the account fails")
	run := s.runRecord(jobID)
	assert.Empty(t, run.FailedPages, "an account problem says nothing about the page")
	assert.Equal(t, 2, run.PagesStored)
	assert.False(t, run.Complete)
}

// (a) A blank image is stored as a blank page without a model call.
func TestOCRPage_BlankPageIsStoredWithoutAskingTheModel(t *testing.T) {
	s := newPagesTestSetup(t, 3)
	s.client.source = func() *fakePageSource {
		return &fakePageSource{pages: 3, checksum: "blank-doc", blank: map[int]bool{1: true}}
	}

	jobID, processed, err := s.run(context.Background(), "auto", OCROptions{})

	require.NoError(t, err)
	assert.True(t, processed.Complete, "a blank page counts as done")
	assert.Equal(t, 3, processed.PagesStored)
	assert.Equal(t, []int{1, 3}, s.provider.calledPages(), "the blank page is not sent to the model")
	assert.Equal(t, pageText(1)+"\n\n"+pageText(3), processed.Text, "a blank page leaves no gap in the text")
	assert.Equal(t, pageStatusBlank, s.storedPages(jobID)[1].Status)
	assert.Equal(t, "2", s.runRecord(jobID).BlankPages)

	t.Run("OCR_BLANK_PAGE_DETECTION=false sends every page", func(t *testing.T) {
		t.Setenv("OCR_BLANK_PAGE_DETECTION", "false")
		s := newPagesTestSetup(t, 3)
		s.client.source = func() *fakePageSource {
			return &fakePageSource{pages: 3, checksum: "blank-doc-2", blank: map[int]bool{1: true}}
		}
		s.provider.answer = func(page, _ int) (*ocr.OCRResult, error) {
			if page == 2 {
				return &ocr.OCRResult{Text: ""}, nil
			}
			return &ocr.OCRResult{Text: pageText(page)}, nil
		}
		jobID, processed, err := s.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		assert.True(t, processed.Complete)
		assert.Equal(t, []int{1, 2, 2, 3}, s.provider.calledPages())
		assert.Equal(t, pageStatusLowText, s.storedPages(jobID)[1].Status)
	})
}

// (b) A short answer for a page that is not blank is asked for once more and
// then accepted and flagged. It never fails the document.
func TestOCRPage_ShortResultIsRetriedOnceThenAcceptedAsLowText(t *testing.T) {
	t.Run("short twice: the longer answer is stored and the page flagged", func(t *testing.T) {
		s := newPagesTestSetup(t, 3)
		s.provider.answer = func(page, attempt int) (*ocr.OCRResult, error) {
			if page == 2 {
				return &ocr.OCRResult{Text: []string{"- 7 -", ""}[attempt]}, nil
			}
			return &ocr.OCRResult{Text: pageText(page)}, nil
		}

		jobID, processed, err := s.run(context.Background(), "auto", OCROptions{})

		require.NoError(t, err)
		assert.True(t, processed.Complete, "a short page does not make the document incomplete")
		assert.Equal(t, []int{1, 2, 2, 3}, s.provider.calledPages(), "exactly one more attempt")
		page := s.storedPages(jobID)[1]
		assert.Equal(t, pageStatusLowText, page.Status)
		assert.Equal(t, "- 7 -", page.Text, "the answer with more text is kept, not the last one")
		assert.Equal(t, "2", s.runRecord(jobID).LowTextPages)
		assert.Contains(t, processed.Text, "- 7 -")
	})

	t.Run("empty twice: an empty page is stored and flagged", func(t *testing.T) {
		s := newPagesTestSetup(t, 2)
		s.provider.answer = func(page, _ int) (*ocr.OCRResult, error) {
			if page == 1 {
				return &ocr.OCRResult{}, nil
			}
			return &ocr.OCRResult{Text: pageText(page)}, nil
		}
		jobID, processed, err := s.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		assert.True(t, processed.Complete)
		assert.Equal(t, pageStatusLowText, s.storedPages(jobID)[0].Status)
		assert.Equal(t, pageText(2), processed.Text)
	})

	t.Run("no text at all, twice: asked once more, then stored empty and flagged", func(t *testing.T) {
		s := newPagesTestSetup(t, 2)
		s.provider.answer = func(page, _ int) (*ocr.OCRResult, error) {
			if page == 2 {
				return nil, fmt.Errorf("anthropic: %w", llmerrors.ErrNoText)
			}
			return &ocr.OCRResult{Text: pageText(page)}, nil
		}
		jobID, processed, err := s.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		assert.True(t, processed.Complete, "an empty answer never fails the document by itself")
		assert.Equal(t, []int{1, 2, 2}, s.provider.calledPages())
		assert.Equal(t, pageStatusLowText, s.storedPages(jobID)[1].Status)
		assert.Equal(t, "2", s.runRecord(jobID).LowTextPages, "the page is flagged for review")
	})

	t.Run("a document of nothing but short pages completes", func(t *testing.T) {
		s := newPagesTestSetup(t, 2)
		s.provider.answer = func(int, int) (*ocr.OCRResult, error) { return &ocr.OCRResult{Text: "x"}, nil }
		_, processed, err := s.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		assert.True(t, processed.Complete)
		assert.Equal(t, "x\n\nx", processed.Text)
	})

	t.Run("short, then a full answer: the full answer is the page", func(t *testing.T) {
		s := newPagesTestSetup(t, 1)
		s.provider.answer = func(page, attempt int) (*ocr.OCRResult, error) {
			if attempt == 0 {
				return &ocr.OCRResult{Text: "Inv"}, nil
			}
			return &ocr.OCRResult{Text: "Invoice 2026-001 for Jane Doe, total 12.00"}, nil
		}
		jobID, processed, err := s.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		assert.Equal(t, "Invoice 2026-001 for Jane Doe, total 12.00", processed.Text)
		assert.Equal(t, pageStatusOK, s.storedPages(jobID)[0].Status)
		assert.Empty(t, s.runRecord(jobID).LowTextPages)
	})

	t.Run("short, then refused: the page fails", func(t *testing.T) {
		s := newPagesTestSetup(t, 1)
		s.provider.answer = func(page, attempt int) (*ocr.OCRResult, error) {
			if attempt == 0 {
				return &ocr.OCRResult{Text: "Dr."}, nil
			}
			return nil, fmt.Errorf("stop_reason=refusal: %w", llmerrors.ErrRefused)
		}
		jobID, processed, err := s.run(context.Background(), "auto", OCROptions{})
		require.Error(t, err)
		assert.Nil(t, processed)
		assert.ErrorIs(t, err, llmerrors.ErrRefused)
		assert.Empty(t, s.storedPages(jobID))
	})
}

// (c) Degenerate output still fails the page.
func TestOCRPage_DegenerateOutputFailsThePage(t *testing.T) {
	s := newPagesTestSetup(t, 2)
	s.provider.answer = func(page, _ int) (*ocr.OCRResult, error) {
		if page == 1 {
			return nil, &ocr.DegenerateOutputError{Reason: ocr.DegenerateReasonRepetition, Detail: "a 12-byte unit repeats 400 times", Result: &ocr.OCRResult{Text: "loop loop loop"}}
		}
		return &ocr.OCRResult{Text: pageText(page)}, nil
	}
	jobID, processed, err := s.run(context.Background(), "auto", OCROptions{})
	require.Error(t, err)
	assert.Nil(t, processed)
	assert.NotNil(t, ocr.AsDegenerateOutput(err))
	assert.NotContains(t, s.storedPages(jobID), 0)
	assert.Equal(t, "1", s.runRecord(jobID).FailedPages)
}

// OCR_SKIP_FAILED_PAGES must not be able to produce a document that looks
// complete: the run goes on, the result is returned, but it is flagged
// incomplete and the missing pages are recorded.
func TestOCRPage_SkipFailedPagesNeverLooksComplete(t *testing.T) {
	s := newPagesTestSetup(t, 5)
	ocrSkipFailedPages = true
	s.provider.answer = func(page, _ int) (*ocr.OCRResult, error) {
		if page == 2 || page == 4 {
			return nil, fmt.Errorf("stop_reason=max_tokens: %w", llmerrors.ErrTruncated)
		}
		return &ocr.OCRResult{Text: pageText(page)}, nil
	}

	jobID, processed, err := s.run(context.Background(), "auto", OCROptions{})

	require.NoError(t, err, "the run itself is not an error with OCR_SKIP_FAILED_PAGES")
	require.NotNil(t, processed)
	assert.False(t, processed.Complete)
	assert.Equal(t, "3 of 5 pages transcribed; pages 2,4 failed", processed.IncompleteReason)
	assert.Equal(t, 3, processed.PagesStored)
	assert.Equal(t, []int{1, 2, 3, 4, 5}, s.provider.calledPages())

	run := s.runRecord(jobID)
	assert.False(t, run.Complete)
	assert.Equal(t, "2,4", run.FailedPages)
	assert.Contains(t, run.FailedDetail, "page 2:")
	assert.Contains(t, run.FailedDetail, "page 4:")

	_, gateErr := s.app.ocrWriteBack(Document{ID: s.docID}, processed, nil)
	assert.ErrorIs(t, gateErr, errOCRIncomplete, "the write-back gate refuses the incomplete result")
}

// --- completeness ---------------------------------------------------------

func TestOCRCompleteness(t *testing.T) {
	stored := func(indexes ...int) map[int]bool {
		m := map[int]bool{}
		for _, i := range indexes {
			m[i] = true
		}
		return m
	}
	for _, tc := range []struct {
		name       string
		total      int
		stored     map[int]bool
		failed     []int
		limit      int
		complete   bool
		wantReason string
	}{
		{name: "every page stored", total: 3, stored: stored(0, 1, 2), complete: true},
		{name: "every page stored despite a limit", total: 3, stored: stored(0, 1, 2), limit: 2, complete: true},
		{name: "limit cuts the document", total: 10, stored: stored(0, 1, 2, 3), limit: 4, wantReason: "limited to 4 of 10 pages"},
		{name: "one failed page", total: 5, stored: stored(0, 1, 3, 4), failed: []int{2}, wantReason: "4 of 5 pages transcribed; page 3 failed"},
		{name: "failed pages outrank the limit", total: 10, stored: stored(0, 1, 3), failed: []int{2}, limit: 4, wantReason: "3 of 10 pages transcribed; page 3 failed"},
		{name: "missing pages without a failure", total: 5, stored: stored(0, 1), wantReason: "2 of 5 pages transcribed; not processed: 3,4,5"},
		{name: "a stored page beyond the count does not stand in for a missing one", total: 3, stored: stored(0, 1, 7), wantReason: "2 of 3 pages transcribed; not processed: 3"},
		{name: "a failed page that is nevertheless stored is still a failure", total: 2, stored: stored(0, 1), failed: []int{1}, wantReason: "2 of 2 pages transcribed; page 2 failed"},
		{name: "unknown page count", total: 0, stored: stored(), wantReason: "the document's page count is not known"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			complete, reason := ocrCompleteness(tc.total, tc.stored, tc.failed, tc.limit)
			assert.Equal(t, tc.complete, complete)
			assert.Equal(t, tc.wantReason, reason)
		})
	}
}

// A page limit processes the first pages but the document is not complete.
func TestOCRDocument_PageLimitIsNotComplete(t *testing.T) {
	s := newPagesTestSetup(t, 10)

	jobID, processed, err := s.run(context.Background(), "auto", OCROptions{LimitPages: 4})

	require.NoError(t, err)
	assert.False(t, processed.Complete)
	assert.Equal(t, "limited to 4 of 10 pages", processed.IncompleteReason)
	assert.Equal(t, 10, processed.TotalPages, "the real page count, not the limit")
	assert.Equal(t, 4, processed.PagesStored)
	assert.Equal(t, []int{1, 2, 3, 4}, s.provider.calledPages())
	run := s.runRecord(jobID)
	assert.False(t, run.Complete)
	assert.Equal(t, "limited to 4 of 10 pages", run.IncompleteReason)
	assert.Equal(t, 10, run.TotalPages)

	_, gateErr := s.app.ocrWriteBack(Document{ID: s.docID}, processed, nil)
	require.ErrorIs(t, gateErr, errOCRIncomplete)
	assert.Contains(t, gateErr.Error(), "limited to 4 of 10 pages")
}

func TestOCRWriteBackGate(t *testing.T) {
	app := &App{pdfOCRTagging: true, pdfOCRCompleteTag: "ocr-complete"}
	doc := Document{ID: 7, Content: "old text"}

	t.Run("a complete result carries the text and the complete tag", func(t *testing.T) {
		suggestion, err := app.ocrWriteBack(doc, &ProcessedDocument{Text: "new text", Complete: true}, []string{"ocr-auto"})
		require.NoError(t, err)
		assert.Equal(t, "new text", suggestion.SuggestedContent)
		assert.Equal(t, []string{"ocr-complete"}, suggestion.AddTags)
		assert.Equal(t, []string{"ocr-auto"}, suggestion.RemoveTags)
		assert.True(t, suggestion.KeepOriginalTags)
	})
	t.Run("an incomplete result is refused", func(t *testing.T) {
		_, err := app.ocrWriteBack(doc, &ProcessedDocument{Text: "four pages", IncompleteReason: "limited to 4 of 10 pages"}, nil)
		assert.ErrorIs(t, err, errOCRIncomplete)
	})
	t.Run("no result is refused", func(t *testing.T) {
		_, err := app.ocrWriteBack(doc, nil, nil)
		assert.ErrorIs(t, err, errOCRIncomplete)
	})
	t.Run("a skipped run changes no content", func(t *testing.T) {
		suggestion, err := app.ocrWriteBack(doc, &ProcessedDocument{Text: "old text", Skipped: true}, []string{"ocr-auto"})
		require.NoError(t, err)
		assert.Empty(t, suggestion.SuggestedContent)
	})
	t.Run("without tagging no tag is added", func(t *testing.T) {
		suggestion, err := (&App{}).ocrWriteBack(doc, &ProcessedDocument{Text: "new text", Complete: true}, nil)
		require.NoError(t, err)
		assert.Empty(t, suggestion.AddTags)
		assert.Empty(t, suggestion.SuggestedTags)
	})
}

// --- resume ---------------------------------------------------------------

// After a failed run the next run only processes the pages that are not
// stored yet.
func TestOCRResume_OnlyMissingPagesAreProcessedAgain(t *testing.T) {
	t.Setenv("OCR_PAGE_CONCURRENCY", "1")
	s := newPagesTestSetup(t, 6)
	ocrSkipFailedPages = true
	failing := true
	s.provider.answer = func(page, _ int) (*ocr.OCRResult, error) {
		if failing && (page == 3 || page == 5) {
			return nil, fmt.Errorf("stop_reason=max_tokens: %w", llmerrors.ErrTruncated)
		}
		return &ocr.OCRResult{Text: pageText(page)}, nil
	}

	firstJob, first, err := s.run(context.Background(), "auto", OCROptions{})
	require.NoError(t, err)
	assert.False(t, first.Complete)
	assert.Equal(t, 4, first.PagesStored)

	failing = false
	s.provider.calls = nil
	secondJob, second, err := s.run(context.Background(), "auto", OCROptions{})

	require.NoError(t, err)
	assert.Equal(t, []int{3, 5}, s.provider.calledPages(), "only the failed pages are transcribed again")
	assert.True(t, second.Complete)
	assert.Equal(t, 6, second.PagesStored)
	assert.Equal(t, 2, second.NewPagesStored)
	var want []string
	for page := 1; page <= 6; page++ {
		want = append(want, pageText(page))
	}
	assert.Equal(t, strings.Join(want, "\n\n"), second.Text, "the text is in page order, taken-over pages included")

	run := s.runRecord(secondJob)
	assert.True(t, run.Complete)
	assert.Equal(t, 4, run.PagesReused)
	stored := s.storedPages(secondJob)
	require.Len(t, stored, 6, "the new run holds all of its pages")
	assert.Equal(t, firstJob, stored[0].ReusedFrom)
	assert.Empty(t, stored[2].ReusedFrom)
}

// Pages are only taken over when they are still valid.
func TestOCRResume_OnlyValidResultsAreReused(t *testing.T) {
	t.Setenv("OCR_PAGE_CONCURRENCY", "1")

	// firstRun leaves an incomplete run with pages 1 and 2 of 3 stored.
	firstRun := func(t *testing.T) *pagesTestSetup {
		s := newPagesTestSetup(t, 3)
		fail := true
		s.provider.answer = func(page, _ int) (*ocr.OCRResult, error) {
			if fail && page == 3 {
				return nil, fmt.Errorf("stop_reason=refusal: %w", llmerrors.ErrRefused)
			}
			return &ocr.OCRResult{Text: pageText(page)}, nil
		}
		_, _, err := s.run(context.Background(), "auto", OCROptions{})
		require.Error(t, err)
		fail = false
		s.provider.calls = nil
		return s
	}

	t.Run("same file and settings: taken over", func(t *testing.T) {
		s := firstRun(t)
		_, processed, err := s.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		assert.Equal(t, []int{3}, s.provider.calledPages())
		assert.True(t, processed.Complete)
	})

	t.Run("the file changed: everything is transcribed again", func(t *testing.T) {
		s := firstRun(t)
		s.client.source = func() *fakePageSource { return &fakePageSource{pages: 3, checksum: "a-different-file"} }
		_, processed, err := s.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		assert.Equal(t, []int{1, 2, 3}, s.provider.calledPages())
		assert.True(t, processed.Complete)
	})

	t.Run("the prompt changed: everything is transcribed again", func(t *testing.T) {
		s := firstRun(t)
		_, _, err := s.run(context.Background(), "auto", OCROptions{PromptOverride: "Transcribe the page word for word."})
		require.NoError(t, err)
		assert.Equal(t, []int{1, 2, 3}, s.provider.calledPages())
	})

	t.Run("the model changed: everything is transcribed again", func(t *testing.T) {
		s := firstRun(t)
		s.app.ocrProviderLabel = "test (fake/another-model)"
		_, _, err := s.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		assert.Equal(t, []int{1, 2, 3}, s.provider.calledPages())
	})

	t.Run("the render settings changed: everything is transcribed again", func(t *testing.T) {
		s := firstRun(t)
		prev := imageMaxRenderDPI
		imageMaxRenderDPI = prev + 80
		t.Cleanup(func() { imageMaxRenderDPI = prev })
		_, _, err := s.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		assert.Equal(t, []int{1, 2, 3}, s.provider.calledPages())
	})

	t.Run("another document's pages are never taken over", func(t *testing.T) {
		s := firstRun(t)
		other := newPagesTestSetup(t, 3)
		// Same file checksum and settings, different document id.
		other.client.source = s.client.source
		_, _, err := other.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		assert.Equal(t, []int{1, 2, 3}, other.provider.calledPages())
	})

	t.Run("a page limit lifted later keeps the pages of the limited run", func(t *testing.T) {
		s := newPagesTestSetup(t, 5)
		_, limited, err := s.run(context.Background(), "auto", OCROptions{LimitPages: 2})
		require.NoError(t, err)
		assert.False(t, limited.Complete)
		s.provider.calls = nil
		_, full, err := s.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		assert.Equal(t, []int{3, 4, 5}, s.provider.calledPages())
		assert.True(t, full.Complete)
	})
}

// A run that was complete and written back is finished business: asking for
// the document again transcribes it again. A complete run whose text never
// reached paperless-ngx is taken over by the automatic queue.
func TestOCRResume_CompleteRuns(t *testing.T) {
	t.Run("complete and applied: transcribed again", func(t *testing.T) {
		s := newPagesTestSetup(t, 2)
		jobID, _, err := s.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		markOCRRunApplied(s.db, jobID)
		s.provider.calls = nil

		_, processed, err := s.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		assert.Equal(t, []int{1, 2}, s.provider.calledPages())
		assert.True(t, processed.Complete)
	})

	t.Run("complete but never written back: taken over by the automatic queue", func(t *testing.T) {
		s := newPagesTestSetup(t, 2)
		_, _, err := s.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		s.provider.calls = nil

		_, processed, err := s.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		assert.Empty(t, s.provider.calledPages(), "the paid transcription is not bought again")
		assert.True(t, processed.Complete)
		assert.Equal(t, pageText(1)+"\n\n"+pageText(2), processed.Text)
	})

	t.Run("a manual run of a complete manual run transcribes again", func(t *testing.T) {
		s := newPagesTestSetup(t, 2)
		_, _, err := s.run(context.Background(), "manual", OCROptions{})
		require.NoError(t, err)
		s.provider.calls = nil

		_, _, err = s.run(context.Background(), "manual", OCROptions{})
		require.NoError(t, err)
		assert.Equal(t, []int{1, 2}, s.provider.calledPages(), "running a document again in the Playground asks the model again")
	})
}

// Rows written by an earlier version have no run (job id ""). They come from
// a different run and prompt: they are never taken over, and they break
// nothing.
func TestOCRResume_LegacyRowsAreNeverReused(t *testing.T) {
	t.Setenv("OCR_PAGE_CONCURRENCY", "1")
	s := newPagesTestSetup(t, 3)
	for index := 0; index < 3; index++ {
		// As the migration leaves them: no job id, no status.
		require.NoError(t, s.db.Exec(
			"INSERT INTO ocr_page_results (document_id, job_id, page_index, text, created_at, updated_at) VALUES (?, '', ?, ?, datetime('now'), datetime('now'))",
			s.docID, index, fmt.Sprintf("legacy text of page %d", index+1)).Error)
	}

	jobID, processed, err := s.run(context.Background(), "auto", OCROptions{})

	require.NoError(t, err)
	assert.Equal(t, []int{1, 2, 3}, s.provider.calledPages(), "every page is transcribed, none taken from the legacy rows")
	assert.True(t, processed.Complete)
	assert.NotContains(t, processed.Text, "legacy text")
	assert.Zero(t, s.runRecord(jobID).PagesReused)

	legacy, err := storedOCRPages(s.db, s.docID, "")
	require.NoError(t, err)
	assert.Empty(t, legacy, "legacy rows never count as stored pages of a run")
}

// --- concurrency and timeout ----------------------------------------------

// At most OCR_PAGE_CONCURRENCY pages are rendered and in flight at once.
func TestOCRDocument_PageConcurrencyIsBounded(t *testing.T) {
	for _, tc := range []struct {
		setting string
		want    int
	}{
		{setting: "", want: 2}, // the default
		{setting: "1", want: 1},
		{setting: "4", want: 4},
	} {
		t.Run("OCR_PAGE_CONCURRENCY="+tc.setting, func(t *testing.T) {
			if tc.setting != "" {
				t.Setenv("OCR_PAGE_CONCURRENCY", tc.setting)
			}
			s := newPagesTestSetup(t, 12)
			s.provider.delay = 15 * time.Millisecond

			// A page is "in memory" from its render until its call returns.
			var mu sync.Mutex
			rendered, maxRendered := 0, 0
			s.client.source = func() *fakePageSource {
				return &fakePageSource{pages: 12, checksum: "concurrency-doc", onRender: func(int) {
					mu.Lock()
					rendered++
					maxRendered = max(maxRendered, rendered)
					mu.Unlock()
				}}
			}
			inner := s.provider.answer
			s.provider.answer = func(page, attempt int) (*ocr.OCRResult, error) {
				mu.Lock()
				rendered--
				mu.Unlock()
				if inner != nil {
					return inner(page, attempt)
				}
				return &ocr.OCRResult{Text: pageText(page)}, nil
			}

			_, processed, err := s.run(context.Background(), "auto", OCROptions{})

			require.NoError(t, err)
			assert.True(t, processed.Complete)
			assert.Equal(t, tc.want, s.provider.maxSeen, "calls in flight")
			assert.LessOrEqual(t, maxRendered, tc.want, "rendered pages held at once")
		})
	}
}

func TestOCRPageConcurrencySetting(t *testing.T) {
	for raw, want := range map[string]int{"": 2, "1": 1, "8": 8, "0": 2, "-3": 2, "many": 2, "500": maxOCRPageConcurrency} {
		t.Setenv("OCR_PAGE_CONCURRENCY", raw)
		assert.Equal(t, want, ocrPageConcurrency(), "OCR_PAGE_CONCURRENCY=%q", raw)
	}
}

// When the document's deadline passes, the pages that were done are kept and
// the next run goes on from there: a timeout loses at most the pages in
// flight.
func TestOCRDocument_TimeoutLosesAtMostThePagesInFlight(t *testing.T) {
	t.Setenv("OCR_PAGE_CONCURRENCY", "2")
	s := newPagesTestSetup(t, 10)
	s.provider.delay = 40 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 130*time.Millisecond)
	defer cancel()
	firstJob, processed, err := s.run(ctx, "auto", OCROptions{})

	require.Error(t, err)
	assert.Nil(t, processed)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	storedFirst := len(s.storedPages(firstJob))
	started := len(s.provider.calledPages())
	assert.GreaterOrEqual(t, storedFirst, 2, "pages finished before the deadline are stored")
	assert.Less(t, storedFirst, 10)
	assert.LessOrEqual(t, started-storedFirst, 2, "only the pages in flight are lost")
	run := s.runRecord(firstJob)
	assert.False(t, run.Complete)
	assert.Empty(t, run.FailedPages, "a deadline does not fail a page")
	assert.Equal(t, storedFirst, run.PagesStored)

	s.provider.calls = nil
	_, second, err := s.run(context.Background(), "auto", OCROptions{})
	require.NoError(t, err)
	assert.True(t, second.Complete)
	assert.Len(t, s.provider.calledPages(), 10-storedFirst, "the second run only transcribes what is missing")
}

// A provider reports a request that the document's deadline cancelled as a
// service failure. The run must report the deadline, or the queue would pause
// for a provider outage that does not exist.
func TestOCRDocument_TimeoutIsNotMistakenForAProviderOutage(t *testing.T) {
	s := newPagesTestSetup(t, 4)
	s.provider.answer = func(page, _ int) (*ocr.OCRResult, error) {
		if page >= 2 {
			time.Sleep(80 * time.Millisecond)
			return nil, fmt.Errorf("request cancelled: %w: %w", llmerrors.ErrTransient, context.DeadlineExceeded)
		}
		return &ocr.OCRResult{Text: pageText(page)}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, _, err := s.run(ctx, "auto", OCROptions{})

	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, llmerrors.IsDocumentIndependent(err), "the deadline is the document's, not the provider's")
}

// --- tiling ---------------------------------------------------------------

// tileLLM answers by which part of the page the prompt names.
type tileLLM struct {
	mu      sync.Mutex
	prompts []string
	answer  func(part string) (string, error)
}

func (l *tileLLM) GenerateContent(_ context.Context, messages []llms.MessageContent, _ ...llms.CallOption) (*llms.ContentResponse, error) {
	prompt := ""
	for _, part := range messages[0].Parts {
		if text, ok := part.(llms.TextContent); ok {
			prompt = text.Text
		}
	}
	part := "whole"
	switch {
	case strings.Contains(prompt, "UPPER part of one page"):
		part = "upper"
	case strings.Contains(prompt, "LOWER part of one page"):
		part = "lower"
	}
	l.mu.Lock()
	l.prompts = append(l.prompts, prompt)
	l.mu.Unlock()
	text, err := l.answer(part)
	if err != nil {
		return nil, err
	}
	return &llms.ContentResponse{Choices: []*llms.ContentChoice{{Content: text, StopReason: "end_turn"}}}, nil
}

func (l *tileLLM) Call(context.Context, string, ...llms.CallOption) (string, error) {
	return "", errors.New("not used")
}

func TestOCRPage_TwoTiles(t *testing.T) {
	upper := "Statement for Jane Doe\nOpening balance 100.00\nCard payment 12.00"
	lower := "Card payment 12.00\nInterest 1.20\nClosing balance 89.20"

	t.Run("each half is its own call and the seam is joined", func(t *testing.T) {
		t.Setenv("OCR_PAGE_TILES", "2")
		s := newPagesTestSetup(t, 1)
		llm := &tileLLM{answer: func(part string) (string, error) {
			return map[string]string{"upper": upper, "lower": lower}[part], nil
		}}
		s.app.ocrProvider = ocr.NewLLMProviderWithModel("anthropic", "test-model", llm, "configured prompt")

		_, processed, err := s.run(context.Background(), "auto", OCROptions{})

		require.NoError(t, err)
		assert.True(t, processed.Complete)
		assert.Equal(t, "Statement for Jane Doe\nOpening balance 100.00\nCard payment 12.00\nInterest 1.20\nClosing balance 89.20", processed.Text)
		require.Len(t, llm.prompts, 2, "two calls for one page")
		assert.Contains(t, llm.prompts[0], "UPPER part of one page")
		assert.Contains(t, llm.prompts[1], "LOWER part of one page")
		assert.True(t, strings.HasPrefix(llm.prompts[0], "Transcribe the page."), "the note is added to the run's prompt, not put in its place")
	})

	t.Run("both halves must succeed", func(t *testing.T) {
		t.Setenv("OCR_PAGE_TILES", "2")
		s := newPagesTestSetup(t, 1)
		llm := &tileLLM{answer: func(part string) (string, error) {
			if part == "lower" {
				return "", fmt.Errorf("stop_reason=max_tokens: %w", llmerrors.ErrTruncated)
			}
			return upper, nil
		}}
		s.app.ocrProvider = ocr.NewLLMProviderWithModel("anthropic", "test-model", llm, "configured prompt")

		jobID, processed, err := s.run(context.Background(), "auto", OCROptions{})

		require.Error(t, err)
		assert.Nil(t, processed)
		assert.ErrorIs(t, err, llmerrors.ErrTruncated)
		assert.Empty(t, s.storedPages(jobID), "the upper half alone is not stored as the page")
	})

	t.Run("off by default", func(t *testing.T) {
		s := newPagesTestSetup(t, 1)
		llm := &tileLLM{answer: func(string) (string, error) { return upper, nil }}
		s.app.ocrProvider = ocr.NewLLMProviderWithModel("anthropic", "test-model", llm, "configured prompt")

		_, processed, err := s.run(context.Background(), "auto", OCROptions{})

		require.NoError(t, err)
		assert.Equal(t, upper, processed.Text)
		require.Len(t, llm.prompts, 1)
		assert.NotContains(t, llm.prompts[0], "part of one page")
	})

	t.Run("a run with other tiling does not take over pages", func(t *testing.T) {
		s := newPagesTestSetup(t, 2)
		ocrSkipFailedPages = true
		first := true
		s.provider.answer = func(page, _ int) (*ocr.OCRResult, error) {
			if first && page == 2 {
				return nil, fmt.Errorf("refused: %w", llmerrors.ErrRefused)
			}
			return &ocr.OCRResult{Text: pageText(page)}, nil
		}
		_, _, err := s.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		first = false

		t.Setenv("OCR_PAGE_TILES", "2")
		llm := &tileLLM{answer: func(part string) (string, error) { return upper, nil }}
		s.app.ocrProvider = ocr.NewLLMProviderWithModel("anthropic", "test-model", llm, "configured prompt")
		s.app.ocrProviderLabel = "test (fake/model)"
		_, processed, err := s.run(context.Background(), "auto", OCROptions{})
		require.NoError(t, err)
		assert.True(t, processed.Complete)
		assert.Len(t, llm.prompts, 4, "both pages are transcribed in tiles, none taken over")
	})
}

func TestOCRPageTilesSetting(t *testing.T) {
	for raw, want := range map[string]int{"": 1, "1": 1, "2": 2, "3": 1, "two": 1} {
		t.Setenv("OCR_PAGE_TILES", raw)
		assert.Equal(t, want, ocrPageTiles(), "OCR_PAGE_TILES=%q", raw)
	}
}

// --- real renderer --------------------------------------------------------

// imageHashProvider records the hash of every page image it is given.
type imageHashProvider struct {
	mu     sync.Mutex
	hashes map[int]string
}

func (p *imageHashProvider) ProcessImage(_ context.Context, image []byte, page int) (*ocr.OCRResult, error) {
	sum := sha256.Sum256(image)
	p.mu.Lock()
	if p.hashes == nil {
		p.hashes = map[int]string{}
	}
	p.hashes[page] = hex.EncodeToString(sum[:])
	p.mu.Unlock()
	return &ocr.OCRResult{Text: pageText(page)}, nil
}

// When a document's file changes under the same id, the next run must render
// the new file: no page image of the old one may be used, and no page text of
// the old one taken over.
func TestOCRDocument_NoStalePageImagesAfterTheFileChanged(t *testing.T) {
	env := newTestEnv(t)
	defer env.teardown()
	require.NoError(t, env.db.AutoMigrate(&OCRPageResult{}, &OCRRun{}))

	first, err := os.ReadFile("tests/pdf/five-pager.pdf")
	require.NoError(t, err)
	second, err := os.ReadFile("tests/pdf/sample.pdf")
	require.NoError(t, err)

	const documentID = 2077
	current := first
	env.setMockResponse(fmt.Sprintf("/api/documents/%d/download/", documentID), func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(current)
	})
	cache := t.TempDir()
	env.client.CacheFolder = cache

	provider := &imageHashProvider{}
	app := &App{Client: env.client, Database: env.db, ocrProvider: provider, ocrProcessMode: "image", ocrProviderLabel: "test (fake/model)"}
	run := func() *ProcessedDocument {
		jobID := generateJobID()
		require.NoError(t, CreateOCRRun(env.db, &OCRRun{JobID: jobID, DocumentID: documentID, Trigger: "auto"}))
		processed, err := app.ProcessDocumentOCR(context.Background(), documentID, OCROptions{ProcessMode: "image", PromptOverride: "OCR"}, jobID)
		require.NoError(t, err)
		return processed
	}

	firstRun := run()
	assert.Equal(t, 5, firstRun.TotalPages)
	firstPageOne := provider.hashes[1]
	require.NotEmpty(t, firstPageOne)

	// Nothing of the run is left in the cache folder for a later run to pick up.
	var leftovers []string
	entries, err := os.ReadDir(cache)
	require.NoError(t, err)
	for _, entry := range entries {
		sub, _ := os.ReadDir(cache + "/" + entry.Name())
		for _, file := range sub {
			leftovers = append(leftovers, entry.Name()+"/"+file.Name())
		}
	}
	assert.Empty(t, leftovers, "no page image or source file is kept after the run")

	current = second
	provider.hashes = nil
	secondRun := run()

	assert.NotEqual(t, 5, secondRun.TotalPages, "the page count is the new file's")
	assert.Len(t, provider.hashes, secondRun.TotalPages, "every page of the new file is transcribed")
	assert.NotEqual(t, firstPageOne, provider.hashes[1], "page 1 is rendered from the new file")
	assert.True(t, secondRun.Complete)
}

// The real page count comes from the renderer, and every page of a real PDF
// is transcribed when no limit is set.
func TestOCRDocument_RealPDFIsCompleteOnlyWithEveryPage(t *testing.T) {
	env := newTestEnv(t)
	defer env.teardown()
	require.NoError(t, env.db.AutoMigrate(&OCRPageResult{}, &OCRRun{}))
	pdf, err := os.ReadFile("tests/pdf/five-pager.pdf")
	require.NoError(t, err)
	const documentID = 2078
	env.setMockResponse(fmt.Sprintf("/api/documents/%d/download/", documentID), func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(pdf)
	})
	env.client.CacheFolder = t.TempDir()

	for _, mode := range []string{"image", "pdf"} {
		t.Run(mode, func(t *testing.T) {
			provider := &scriptedPageProvider{}
			app := &App{Client: env.client, Database: env.db, ocrProvider: provider, ocrProcessMode: mode, ocrProviderLabel: "test (fake/" + mode + ")"}

			limited, err := app.ProcessDocumentOCR(context.Background(), documentID, OCROptions{ProcessMode: mode, PromptOverride: "OCR", LimitPages: 4}, "")
			require.NoError(t, err)
			assert.False(t, limited.Complete)
			assert.Equal(t, "limited to 4 of 5 pages", limited.IncompleteReason)
			assert.Equal(t, 5, limited.TotalPages)

			provider.calls = nil
			full, err := app.ProcessDocumentOCR(context.Background(), documentID, OCROptions{ProcessMode: mode, PromptOverride: "OCR"}, "")
			require.NoError(t, err)
			assert.True(t, full.Complete)
			assert.Equal(t, 5, full.PagesStored)
			assert.Equal(t, []int{1, 2, 3, 4, 5}, provider.calledPages())
		})
	}
}

// A long scan is rendered with the renderer's memory of a few pages: the PDF
// is closed and reopened as rendering goes along. That must not change what
// is rendered.
func TestPDFPageSource_ReopeningDoesNotChangeThePages(t *testing.T) {
	pdf, err := os.ReadFile("tests/pdf/five-pager.pdf")
	require.NoError(t, err)

	render := func(t *testing.T) (hashes []string, reopened bool) {
		path := t.TempDir() + "/doc.pdf"
		require.NoError(t, os.WriteFile(path, pdf, 0600))
		source, err := newPDFPageSource(context.Background(), path, "checksum")
		require.NoError(t, err)
		defer source.Close()
		first := source.doc
		for index := 0; index < source.NumPages(); index++ {
			page, err := source.RenderPage(context.Background(), index, 1)
			require.NoError(t, err)
			require.Len(t, page.Tiles, 1)
			sum := sha256.Sum256(page.Tiles[0])
			hashes = append(hashes, hex.EncodeToString(sum[:]))
		}
		return hashes, source.doc != first
	}

	want, reopened := render(t)
	require.Len(t, want, 5)
	assert.False(t, reopened, "a small PDF is never reopened")

	prev := pdfReopenAfterBytes
	pdfReopenAfterBytes = 1 // reopen before every page after the first
	t.Cleanup(func() { pdfReopenAfterBytes = prev })
	got, reopened := render(t)
	assert.True(t, reopened, "the document was reopened while rendering")
	assert.Equal(t, want, got, "every page renders the same after a reopen")
}
