package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"os"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"

	"paperless-gpt/internal/llmerrors"
	"paperless-gpt/internal/pdfrender"
	"paperless-gpt/ocr"

	"github.com/sirupsen/logrus"
)

// --- settings -------------------------------------------------------------

const (
	defaultOCRPageConcurrency = 2
	maxOCRPageConcurrency     = 16
)

// ocrPageConcurrency is the number of pages of one document that are rendered
// and in flight at the same time (OCR_PAGE_CONCURRENCY). Every page in flight
// holds its rendered image, so this is what bounds the memory of a long
// document.
func ocrPageConcurrency() int {
	raw := strings.TrimSpace(os.Getenv("OCR_PAGE_CONCURRENCY"))
	if raw == "" {
		return defaultOCRPageConcurrency
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		log.Warnf("Invalid OCR_PAGE_CONCURRENCY value %q, using %d", raw, defaultOCRPageConcurrency)
		return defaultOCRPageConcurrency
	}
	return min(n, maxOCRPageConcurrency)
}

// ocrPageTiles is the number of tiles a page is sent in (OCR_PAGE_TILES): 1,
// the whole page, or 2, an upper and a lower half that overlap.
func ocrPageTiles() int {
	raw := strings.TrimSpace(os.Getenv("OCR_PAGE_TILES"))
	if raw == "" {
		return 1
	}
	n, err := strconv.Atoi(raw)
	if err != nil || (n != 1 && n != 2) {
		log.Warnf("Invalid OCR_PAGE_TILES value %q (expected 1 or 2), using 1", raw)
		return 1
	}
	return n
}

// ocrBlankPageDetection reports whether a page whose rendered image is blank
// is stored as blank without asking the model (OCR_BLANK_PAGE_DETECTION,
// on by default).
func ocrBlankPageDetection() bool {
	return !strings.EqualFold(strings.TrimSpace(os.Getenv("OCR_BLANK_PAGE_DETECTION")), "false")
}

// --- page sources ---------------------------------------------------------

// renderedPage is one page ready for the OCR provider.
type renderedPage struct {
	// Tiles holds what is sent to the provider, top to bottom: one image (or
	// one single-page PDF), or one image per tile.
	Tiles [][]byte
	// TileBlank says, per tile, that the image shows nothing.
	TileBlank []bool
	// Blank says the whole page shows nothing. Only meaningful with BlankKnown.
	Blank bool
	// BlankKnown says the page was measured (a rendered image was available).
	BlankKnown bool
}

// ocrPageSource delivers the pages of one document to the OCR pipeline, one
// at a time and on demand.
type ocrPageSource interface {
	// NumPages is the real number of pages of the document.
	NumPages() int
	// Available is how many pages, counted from the first, RenderPage can
	// deliver. It is NumPages unless the source itself was cut by a page limit.
	Available() int
	// Checksum is the SHA-256 of the file, or "" when it is not known.
	Checksum() string
	// RenderPage returns page index (0-based) in the given number of tiles.
	// It is safe for concurrent use.
	RenderPage(ctx context.Context, index, tiles int) (*renderedPage, error)
	// Close releases the document and its temporary files.
	Close()
}

// ocrPageSourceOpener is implemented by Paperless clients that can open a
// document for on-demand page rendering (the real client does). Other
// implementations of ClientInterface are served through
// DownloadDocumentAsImages.
type ocrPageSourceOpener interface {
	OpenOCRPageSource(ctx context.Context, documentID int) (ocrPageSource, error)
}

// pdfReopenAfterBytes is how much page data the renderer may have read from
// a PDF before the document is closed and opened again. PDFium keeps what it
// has read (for a scan: the compressed image of every page rendered so far)
// until the document is closed, and its memory never shrinks while it is
// open. Reopening drops all of it, so a scan of several hundred megabytes is
// rendered with the memory of a few pages.
var pdfReopenAfterBytes int64 = 24 << 20

// pdfPageSource renders the pages of a PDF file with PDFium.
type pdfPageSource struct {
	mu       sync.Mutex // a PDFium document is not safe for concurrent use
	doc      *pdfrender.Document
	path     string
	checksum string
	pages    int
	// bytesPerPage is the file size divided by the page count: an estimate of
	// what rendering one page makes PDFium read and keep.
	bytesPerPage int64
	// readSinceOpen estimates the page data read since the document was opened.
	readSinceOpen int64
}

func newPDFPageSource(ctx context.Context, path, checksum string) (*pdfPageSource, error) {
	doc, err := pdfrender.OpenFile(ctx, path)
	if err != nil {
		return nil, err
	}
	source := &pdfPageSource{doc: doc, path: path, checksum: checksum, pages: doc.NumPages()}
	if info, err := os.Stat(path); err == nil && source.pages > 0 {
		source.bytesPerPage = info.Size() / int64(source.pages)
	}
	return source, nil
}

// reopenIfGrown closes and reopens the document once the renderer has read
// more than pdfReopenAfterBytes from it. The caller holds mu.
func (s *pdfPageSource) reopenIfGrown(ctx context.Context) error {
	if s.readSinceOpen < pdfReopenAfterBytes {
		return nil
	}
	if err := s.doc.Close(); err != nil {
		log.WithError(err).Debug("Closing the PDF before reopening it failed")
	}
	s.doc = nil
	// Hand the renderer's memory back before the next instance grows its own.
	debug.FreeOSMemory()
	doc, err := pdfrender.OpenFile(ctx, s.path)
	if err != nil {
		return fmt.Errorf("reopening the PDF: %w", err)
	}
	if doc.NumPages() != s.pages {
		_ = doc.Close()
		return fmt.Errorf("reopening the PDF: it has %d pages now, %d before", doc.NumPages(), s.pages)
	}
	s.doc = doc
	s.readSinceOpen = 0
	return nil
}

func (s *pdfPageSource) NumPages() int    { return s.pages }
func (s *pdfPageSource) Available() int   { return s.pages }
func (s *pdfPageSource) Checksum() string { return s.checksum }

func (s *pdfPageSource) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.doc != nil {
		if err := s.doc.Close(); err != nil {
			log.WithError(err).Debug("Closing the PDF after OCR failed")
		}
		s.doc = nil
	}
	if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
		log.WithError(err).WithField("path", s.path).Warn("Failed to remove temporary document file")
	}
}

// render draws one page. With tiles the page is drawn at the resolution at
// which one tile, not the whole page, fills the IMAGE_MAX_* limits.
func (s *pdfPageSource) render(ctx context.Context, index, tiles int) (*image.RGBA, float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if s.doc == nil {
		return nil, 0, errors.New("the document is closed")
	}
	if err := s.reopenIfGrown(ctx); err != nil {
		return nil, 0, err
	}
	s.readSinceOpen += s.bytesPerPage
	wPts, hPts, err := s.doc.PageSize(index)
	if err != nil {
		return nil, 0, err
	}
	dpi := pageRenderDPI(wPts, hPts*ocr.TileHeightFraction(tiles), imageMaxPixelDimension, imageMaxTotalPixels, imageMaxRenderDPI)
	img, err := s.doc.RenderDPI(index, dpi)
	return img, dpi, err
}

func (s *pdfPageSource) RenderPage(ctx context.Context, index, tiles int) (*renderedPage, error) {
	img, dpi, err := s.render(ctx, index, tiles)
	if err != nil {
		return nil, fmt.Errorf("rendering page %d: %w", index+1, err)
	}
	page := &renderedPage{BlankKnown: true}
	page.Blank, _ = ocr.IsBlankImage(img)
	rects := ocr.TileRects(img.Bounds(), tiles)
	for _, rect := range rects {
		tile := image.Image(img)
		tileBlank := page.Blank
		if len(rects) > 1 {
			sub := img.SubImage(rect)
			tile = sub
			tileBlank, _ = ocr.IsBlankImage(sub)
		}
		buf, encoded, err := encodePageJPEG(tile)
		if err != nil {
			return nil, fmt.Errorf("encoding page %d: %w", index+1, err)
		}
		log.Debugf("Page %d: image %dx%d, %d bytes, %.0f DPI", index+1, encoded.Bounds().Dx(), encoded.Bounds().Dy(), buf.Len(), dpi)
		page.Tiles = append(page.Tiles, buf.Bytes())
		page.TileBlank = append(page.TileBlank, tileBlank)
	}
	return page, nil
}

// singleImagePageSource is a document whose file is one image.
type singleImagePageSource struct {
	jpeg     []byte
	checksum string
}

func (s *singleImagePageSource) NumPages() int    { return 1 }
func (s *singleImagePageSource) Available() int   { return 1 }
func (s *singleImagePageSource) Checksum() string { return s.checksum }
func (s *singleImagePageSource) Close()           {}

func (s *singleImagePageSource) RenderPage(_ context.Context, index, _ int) (*renderedPage, error) {
	if index != 0 {
		return nil, fmt.Errorf("page %d out of range: document has 1 page", index+1)
	}
	return measuredImagePage(s.jpeg), nil
}

// measuredImagePage wraps an encoded page image, measuring whether it is
// blank when it can be decoded.
func measuredImagePage(data []byte) *renderedPage {
	page := &renderedPage{Tiles: [][]byte{data}, TileBlank: []bool{false}}
	if img, _, err := image.Decode(bytes.NewReader(data)); err == nil {
		page.BlankKnown = true
		page.Blank, _ = ocr.IsBlankImage(img)
		page.TileBlank[0] = page.Blank
	}
	return page
}

// filePageSource serves pages that already exist as files: page images from
// a client without on-demand rendering, or the single-page PDFs of pdf mode.
type filePageSource struct {
	paths    []string
	total    int
	checksum string
	images   bool // the files are images (measure blankness), not PDFs
}

func (s *filePageSource) NumPages() int    { return s.total }
func (s *filePageSource) Available() int   { return len(s.paths) }
func (s *filePageSource) Checksum() string { return s.checksum }

func (s *filePageSource) Close() {
	for _, path := range s.paths {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			log.WithError(err).WithField("path", path).Warn("Failed to remove temporary page file")
		}
	}
}

func (s *filePageSource) RenderPage(_ context.Context, index, _ int) (*renderedPage, error) {
	if index < 0 || index >= len(s.paths) {
		return nil, fmt.Errorf("page %d out of range: %d pages available", index+1, len(s.paths))
	}
	// #nosec G304 -- the paths come from the app-controlled download cache.
	data, err := os.ReadFile(s.paths[index])
	if err != nil {
		return nil, fmt.Errorf("reading page %d: %w", index+1, err)
	}
	if s.images {
		return measuredImagePage(data), nil
	}
	return &renderedPage{Tiles: [][]byte{data}, TileBlank: []bool{false}}, nil
}

// openImagePageSource opens a document for image-mode OCR.
func (app *App) openImagePageSource(ctx context.Context, documentID, pageLimit int) (ocrPageSource, error) {
	if opener, ok := app.Client.(ocrPageSourceOpener); ok {
		return opener.OpenOCRPageSource(ctx, documentID)
	}
	paths, total, err := app.Client.DownloadDocumentAsImages(ctx, documentID, pageLimit)
	source := &filePageSource{paths: paths, total: total, images: true}
	if err != nil {
		source.Close()
		return nil, err
	}
	return source, nil
}

// --- per-page transcription -----------------------------------------------

// pageOutcome is what became of one page.
type pageOutcome struct {
	index    int
	status   string // one of the pageStatus constants; "" when the page failed
	text     string
	limitHit bool
	genInfo  string
	err      error
	// independent says err is not about this page or document (account,
	// service, shutdown): the run stops and nothing is held against the document.
	independent bool
	// image is the page image, kept only when a searchable PDF is assembled.
	image []byte
}

// errPageShortAndRetryFailed marks a page whose first answer was short and
// whose second attempt failed.
var errPageShortAndRetryFailed = errors.New("the page's text was short and the second attempt failed")

// isDocumentIndependentError reports whether a failed OCR call says nothing
// about the page: an account or service problem, an unreachable provider, or
// a shutdown.
func isDocumentIndependentError(ctx context.Context, err error) bool {
	return err != nil && (ctx.Err() != nil || llmerrors.IsDocumentIndependent(err) || isUnreachable(err))
}

// transcribeOnce asks the provider for one image and applies the rules that
// decide whether its answer may become text of the page.
func transcribeOnce(ctx context.Context, provider ocr.Provider, payload []byte, pageNumber int, logger *logrus.Entry) (text string, limitHit bool, genInfo string, err error) {
	result, err := provider.ProcessImage(ctx, payload, pageNumber)
	if degenerate := ocr.AsDegenerateOutput(err); degenerate != nil {
		switch {
		case degenerate.NoText:
			// Every attempt was nothing but a remark that there is nothing to
			// read: the model found no text. That is an empty answer.
			logger.Info("Vision model found no text on this page")
			return "", false, "", nil
		case ocrDegeneratePageAction == degeneratePageActionAccept && degenerate.Result != nil && !errors.Is(err, llmerrors.ErrTruncated):
			logger.WithField("reason", degenerate.Reason).Warn("Storing degenerate OCR output because OCR_DEGENERATE_PAGE_ACTION=accept")
			result, err = degenerate.Result, nil
		}
	}
	if errors.Is(err, llmerrors.ErrNoText) {
		// The model finished normally and wrote nothing: an empty answer.
		return "", false, "", nil
	}
	if err != nil {
		return "", false, "", err
	}
	if result == nil {
		return "", false, "", errors.New("the OCR provider returned no result")
	}
	if result.OcrLimitHit {
		// Whatever the provider calls it: an answer that stopped at the token
		// limit is not the whole page.
		return "", true, "", fmt.Errorf("the answer stopped at the output token limit: %w", llmerrors.ErrTruncated)
	}
	if result.GenerationInfo != nil {
		if b, marshalErr := json.Marshal(result.GenerationInfo); marshalErr == nil {
			genInfo = string(b)
		}
	}
	return result.Text, false, genInfo, nil
}

// transcribeTiles transcribes the tiles of one page and joins them. Every
// tile that is not blank must succeed.
func transcribeTiles(ctx context.Context, provider ocr.Provider, page *renderedPage, pageNumber int, logger *logrus.Entry) (text string, genInfo string, err error) {
	if len(page.Tiles) == 1 {
		text, _, genInfo, err = transcribeOnce(ctx, provider, page.Tiles[0], pageNumber, logger)
		return text, genInfo, err
	}
	texts := make([]string, len(page.Tiles))
	for i, tile := range page.Tiles {
		if page.TileBlank[i] {
			continue
		}
		tileProvider := provider
		if llmProvider, ok := provider.(*ocr.LLMProvider); ok {
			tileProvider = llmProvider.WithPrompt(llmProvider.GetPrompt() + ocr.TilePromptNote(i, len(page.Tiles)))
		}
		tileText, _, tileInfo, tileErr := transcribeOnce(ctx, tileProvider, tile, pageNumber, logger.WithField("tile", i+1))
		if tileErr != nil {
			return "", "", fmt.Errorf("part %d of %d: %w", i+1, len(page.Tiles), tileErr)
		}
		texts[i] = tileText
		if tileInfo != "" {
			genInfo = tileInfo
		}
	}
	return ocr.JoinTileTexts(texts[0], texts[1]), genInfo, nil
}

// pageRun is what is the same for every page of one run.
type pageRun struct {
	provider       ocr.Provider
	source         ocrPageSource
	tiles          int
	blankDetection bool
	keepImages     bool
	routes         []pageRoute
}

// transcribePage produces the outcome of one page:
//
//   - a page whose image is blank is stored as blank, without a model call;
//   - a page with a usable text layer (page routing) takes that text;
//   - otherwise the model is asked. A short answer (fewer than
//     ocr.MinPageTextChars letters and digits) is asked for once more; if the
//     second answer is short as well, the longer of the two is the page's
//     text and the page is flagged "low text". A short or empty answer never
//     fails the page by itself.
//   - a cut-off, refused or degenerate answer fails the page: nothing is
//     stored as its text.
func (run *pageRun) transcribePage(ctx context.Context, index int, logger *logrus.Entry) pageOutcome {
	outcome := pageOutcome{index: index}
	fail := func(err error) pageOutcome {
		outcome.err = err
		outcome.independent = isDocumentIndependentError(ctx, err)
		return outcome
	}

	// Page routing is only planned for runs that need no page images.
	if index < len(run.routes) && run.routes[index].UseTextLayer {
		logger.Infof("Using the page's own text layer instead of OCR (%s)", run.routes[index].Reason)
		outcome.status, outcome.text = pageStatusOK, run.routes[index].Text
		return outcome
	}

	page, err := run.source.RenderPage(ctx, index, run.tiles)
	if err != nil {
		return fail(err)
	}
	if run.keepImages && len(page.Tiles) == 1 {
		outcome.image = page.Tiles[0]
	}

	if page.BlankKnown && page.Blank && run.blankDetection {
		logger.Info("The rendered page is blank; storing it as a blank page without asking the model")
		outcome.status = pageStatusBlank
		return outcome
	}

	text, genInfo, err := transcribeTiles(ctx, run.provider, page, index+1, logger)
	if err != nil {
		return fail(err)
	}
	outcome.status, outcome.text, outcome.genInfo = pageStatusOK, text, genInfo
	if !ocr.IsShortPageText(text) {
		return outcome
	}

	logger.WithField("content_length", len(text)).Info("The page's text is short; asking the model once more")
	secondText, secondInfo, err := transcribeTiles(ctx, run.provider, page, index+1, logger)
	if err != nil {
		if isDocumentIndependentError(ctx, err) {
			return fail(err)
		}
		// A short answer followed by a cut-off, refused or degenerate one is
		// not a page that can be trusted to be nearly empty.
		return fail(fmt.Errorf("%w: %w", errPageShortAndRetryFailed, err))
	}
	if ocr.CountLettersAndDigits(secondText) > ocr.CountLettersAndDigits(text) {
		outcome.text, outcome.genInfo = secondText, secondInfo
	}
	if ocr.IsShortPageText(outcome.text) {
		logger.WithField("content_length", len(outcome.text)).Warn("The page's text is short after two attempts; storing it and flagging the page as low text")
		outcome.status = pageStatusLowText
	}
	return outcome
}

// --- one document ---------------------------------------------------------

// pagedOCRResult is the state of a document's pages after a run.
type pagedOCRResult struct {
	totalPages   int
	plannedPages int               // pages this run was allowed to process (page limit)
	stored       map[int]pageEntry // successfully stored pages, taken over ones included
	failed       map[int]error     // pages that failed in this run
	reused       int               // pages taken over from an earlier run
	newlyStored  int               // pages this run stored itself
	images       map[int][]byte    // page images, when kept
	fileChecksum string
	// abortErr is why the run stopped before it had tried every planned page.
	abortErr error
}

type pageEntry struct {
	status string
	text   string
}

// pagedOCROptions configures runPagedOCR.
type pagedOCROptions struct {
	documentID  int
	jobID       string
	limitPages  int
	concurrency int
	tiles       int
	keepImages  bool
	// resume allows taking over pages of earlier runs with this fingerprint.
	resume      bool
	fingerprint func(checksum string) string
	routes      func(pages, totalPages int) []pageRoute
}

// runPagedOCR transcribes the pages of a document that are not stored yet,
// at most concurrency at a time, and stores every page as soon as it is done.
func (app *App) runPagedOCR(ctx context.Context, provider ocr.Provider, source ocrPageSource, opts pagedOCROptions, docLogger *logrus.Entry) *pagedOCRResult {
	result := &pagedOCRResult{
		totalPages:   source.NumPages(),
		stored:       map[int]pageEntry{},
		failed:       map[int]error{},
		images:       map[int][]byte{},
		fileChecksum: source.Checksum(),
	}
	result.plannedPages = min(result.totalPages, source.Available())
	if opts.limitPages > 0 && opts.limitPages < result.plannedPages {
		result.plannedPages = opts.limitPages
	}
	jobStore.setTotalPages(opts.jobID, result.totalPages)

	fingerprint := ""
	if opts.resume && opts.fingerprint != nil {
		fingerprint = opts.fingerprint(result.fileChecksum)
	}
	if err := recordOCRRunStart(app.Database, opts.jobID, result.totalPages, fingerprint, result.fileChecksum); err != nil {
		docLogger.WithError(err).Warn("Failed to record the OCR run's fingerprint")
	}

	// Take over what earlier, unfinished runs of the same file with the same
	// settings already transcribed.
	if fingerprint != "" && app.Database != nil && opts.jobID != "" {
		automatic := true
		if run, err := GetOCRRunByJobID(app.Database, opts.jobID); err == nil {
			automatic = run.Trigger != "manual"
		}
		reusable, err := reusableOCRPages(app.Database, opts.documentID, fingerprint, opts.jobID, automatic)
		if err != nil {
			docLogger.WithError(err).Warn("Could not look up pages of earlier OCR runs; transcribing every page")
		} else if len(reusable) > 0 {
			for index := range reusable {
				if index < 0 || index >= result.totalPages {
					delete(reusable, index)
				}
			}
			saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*ocrPageResultSaveTimeout)
			err := copyOCRPagesToRun(saveCtx, app.Database, reusable, opts.jobID)
			cancel()
			if err != nil {
				docLogger.WithError(err).Warn("Could not take over pages of earlier OCR runs; transcribing every page")
			} else {
				for index, page := range reusable {
					result.stored[index] = pageEntry{status: page.Status, text: page.Text}
				}
				result.reused = len(reusable)
				docLogger.Infof("Resuming: %d of %d pages are already stored from an earlier run of this file with the same settings", result.reused, result.totalPages)
			}
		}
	}

	var todo []int
	for index := 0; index < result.plannedPages; index++ {
		if _, done := result.stored[index]; !done {
			todo = append(todo, index)
		}
	}
	jobStore.updatePagesDone(opts.jobID, len(result.stored))
	if len(todo) == 0 {
		return result
	}

	run := &pageRun{
		provider:       provider,
		source:         source,
		tiles:          opts.tiles,
		blankDetection: ocrBlankPageDetection(),
		keepImages:     opts.keepImages,
	}
	if opts.routes != nil {
		run.routes = opts.routes(result.plannedPages, result.totalPages)
	}

	// runCtx stops calls in flight when the run is over for a reason that has
	// nothing to do with the pages (they would only wait out their backoff).
	runCtx, stopRun := context.WithCancel(ctx)
	defer stopRun()

	var (
		mu       sync.Mutex
		stopped  bool // no further pages are started
		wg       sync.WaitGroup
		pageList = make(chan int)
	)
	workers := max(1, min(opts.concurrency, len(todo)))
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range pageList {
				// A page handed over just before the run was stopped is not started.
				mu.Lock()
				halt := stopped
				mu.Unlock()
				if halt {
					continue
				}
				pageLogger := docLogger.WithField("page", index+1)
				outcome := run.transcribePage(runCtx, index, pageLogger)

				if outcome.err == nil {
					// Store the page even if the document's deadline has just
					// passed: the call is paid for and the next run takes it over.
					saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ocrPageResultSaveTimeout)
					saveErr := saveOCRPage(saveCtx, app.Database, OCRPageResult{
						DocumentID:     opts.documentID,
						JobID:          opts.jobID,
						PageIndex:      index,
						Text:           outcome.text,
						OcrLimitHit:    outcome.limitHit,
						GenerationInfo: outcome.genInfo,
						Status:         outcome.status,
					})
					cancel()
					if saveErr != nil {
						pageLogger.WithError(saveErr).Error("Failed to save OCR page result to database")
						outcome.err = fmt.Errorf("the page's text could not be stored: %w", saveErr)
					}
				}

				mu.Lock()
				switch {
				case outcome.err == nil:
					result.stored[index] = pageEntry{status: outcome.status, text: outcome.text}
					result.newlyStored++
					if outcome.image != nil {
						result.images[index] = outcome.image
					}
				case outcome.independent:
					if result.abortErr == nil || !isDocumentIndependentError(ctx, result.abortErr) {
						result.abortErr = fmt.Errorf("error performing OCR for document %d, page %d: %w", opts.documentID, index+1, outcome.err)
					}
					stopped = true
					stopRun()
				default:
					result.failed[index] = outcome.err
					pageLogger.WithError(outcome.err).Warn("OCR failed for this page; nothing is stored as its text")
					if !continuePastFailedPage(outcome.err) {
						if result.abortErr == nil {
							result.abortErr = fmt.Errorf("error performing OCR for document %d, page %d: %w", opts.documentID, index+1, outcome.err)
						}
						stopped = true
					}
				}
				done := len(result.stored) + len(result.failed)
				mu.Unlock()
				jobStore.updatePagesDone(opts.jobID, done)
			}
		}()
	}

dispatch:
	for _, index := range todo {
		mu.Lock()
		halt := stopped
		mu.Unlock()
		if halt {
			break
		}
		select {
		case <-ctx.Done():
			break dispatch
		case pageList <- index:
		}
	}
	close(pageList)
	wg.Wait()

	if ctx.Err() != nil {
		// The document's own deadline or a shutdown ended the run. Report
		// that, not what the interrupted calls returned: a provider reports
		// its cancelled request as a service failure, which this is not.
		result.abortErr = fmt.Errorf("OCR of document %d stopped after %d of %d pages: %w", opts.documentID, len(result.stored), result.totalPages, ctx.Err())
	}
	return result
}

// continuePastFailedPage reports whether the run goes on to the remaining
// pages after one page failed. It does with OCR_SKIP_FAILED_PAGES, and for a
// degenerate page with OCR_DEGENERATE_PAGE_ACTION=skip. Either way the failed
// page stays recorded as failed and the document is not complete.
func continuePastFailedPage(err error) bool {
	if ocrSkipFailedPages {
		return true
	}
	return ocrDegeneratePageAction == degeneratePageActionSkip && ocr.AsDegenerateOutput(err) != nil
}

// --- completeness ---------------------------------------------------------

// ocrCompleteness is the one place that decides whether a document's
// transcription is complete: every page of the document, as counted by the
// renderer, has a successfully stored result, and no page failed. Everything
// that writes OCR text or the OCR-complete tag to paperless-ngx asks here.
func ocrCompleteness(totalPages int, storedPages map[int]bool, failedPages []int, limitPages int) (complete bool, reason string) {
	if totalPages <= 0 {
		return false, "the document's page count is not known"
	}
	var missing []int
	for index := 0; index < totalPages; index++ {
		if !storedPages[index] {
			missing = append(missing, index)
		}
	}
	failed := append([]int(nil), failedPages...)
	sort.Ints(failed)
	switch {
	case len(missing) == 0 && len(failed) == 0:
		return true, ""
	case len(failed) > 0:
		noun := "pages"
		if len(failed) == 1 {
			noun = "page"
		}
		return false, fmt.Sprintf("%d of %d pages transcribed; %s %s failed", totalPages-len(missing), totalPages, noun, pageNumberList(failed))
	case limitPages > 0 && limitPages < totalPages && len(missing) == totalPages-limitPages:
		return false, fmt.Sprintf("limited to %d of %d pages", limitPages, totalPages)
	default:
		return false, fmt.Sprintf("%d of %d pages transcribed; not processed: %s", totalPages-len(missing), totalPages, pageNumberList(missing))
	}
}

// outcome summarizes the pages for the run record.
func (r *pagedOCRResult) outcome(limitPages int) ocrRunOutcome {
	stored := make(map[int]bool, len(r.stored))
	out := ocrRunOutcome{TotalPages: r.totalPages, PagesStored: len(r.stored), PagesReused: r.reused}
	for index, page := range r.stored {
		stored[index] = true
		switch page.status {
		case pageStatusBlank:
			out.BlankPages = append(out.BlankPages, index)
		case pageStatusLowText:
			out.LowTextPages = append(out.LowTextPages, index)
		}
	}
	for index := range r.failed {
		out.FailedPages = append(out.FailedPages, index)
	}
	sort.Ints(out.FailedPages)
	for _, index := range out.FailedPages {
		out.FailedDetail = append(out.FailedDetail, fmt.Sprintf("page %d: %v", index+1, r.failed[index]))
	}
	out.Complete, out.IncompleteReason = ocrCompleteness(r.totalPages, stored, out.FailedPages, limitPages)
	return out
}

// text joins the stored pages in page order. Pages without text (blank
// pages) leave no gap.
func (r *pagedOCRResult) text() string {
	indexes := make([]int, 0, len(r.stored))
	for index := range r.stored {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	var parts []string
	for _, index := range indexes {
		if text := r.stored[index].text; strings.TrimSpace(text) != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// --- fingerprint ----------------------------------------------------------

// ocrPromptHash identifies the OCR prompt of a run independently of the
// document: the template is rendered without and with a fixed stand-in for
// the existing content, so a change anywhere in it changes the hash.
func ocrPromptHash(options OCROptions) string {
	const standIn = "\x01existing-content\x01"
	render := func(content string) string {
		var text string
		var err error
		if options.PromptOverride != "" {
			text, err = renderOCRPromptOverride(options.PromptOverride, content)
		} else if ocrTemplate != nil {
			text, err = renderOCRPrompt(content)
		}
		if err != nil {
			return "unrenderable:" + options.PromptOverride
		}
		return text
	}
	sum := sha256.Sum256([]byte(render("") + "\x00" + render(standIn)))
	return hex.EncodeToString(sum[:])
}

// ocrRunFingerprint identifies what a run transcribes and how. Two runs with
// the same fingerprint would ask the same model the same question about the
// same page images, so one may take over the other's pages.
func (app *App) ocrRunFingerprint(fileChecksum, processMode string, options OCROptions, tiles int) string {
	if fileChecksum == "" {
		return ""
	}
	parts := []string{
		"v1",
		"file=" + fileChecksum,
		"mode=" + processMode,
		"provider=" + app.getOCRProviderLabel(),
		"prompt=" + ocrPromptHash(options),
		fmt.Sprintf("render=%d/%d/%d/%d/%d", imageMaxPixelDimension, imageMaxTotalPixels, imageMaxRenderDPI, imageMaxFileBytes, imageJPEGQuality),
		fmt.Sprintf("tiles=%d", tiles),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])
}

// ocrSaveTimeoutContext is a short context for bookkeeping that must also
// work after the document's own deadline has passed.
func ocrSaveTimeoutContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 4*ocrPageResultSaveTimeout)
}
