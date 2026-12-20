package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"paperless-gpt/internal/llmerrors"
	"paperless-gpt/ocr"

	"github.com/gardar/ocrchestra/pkg/hocr"
	"github.com/gardar/ocrchestra/pkg/pdfocr"
	"github.com/sirupsen/logrus"
)

const ocrPageResultSaveTimeout = 5 * time.Second

// ocrSupportsPromptOverride reports whether the configured provider honors a
// per-run prompt (only the LLM provider does). Used to reject overrides that
// would otherwise be silently ignored.
func (app *App) ocrSupportsPromptOverride() bool {
	_, ok := app.getOCRProvider().(*ocr.LLMProvider)
	return ok
}

// replaceAfterUploadError signals that the searchable PDF was uploaded
// successfully but deleting the original document (replace mode) then failed.
// The upload must not be reported as failed — a retry would create a duplicate.
type replaceAfterUploadError struct{ cause error }

func (e *replaceAfterUploadError) Error() string {
	return "PDF uploaded but original could not be deleted: " + e.cause.Error()
}
func (e *replaceAfterUploadError) Unwrap() error { return e.cause }

// ProcessedDocument represents a document after OCR processing
type ProcessedDocument struct {
	ID               int
	Text             string
	HOCRStruct       *hocr.HOCR
	HOCR             string
	PDFData          []byte
	ReplacedOriginal bool   // true when the original document was successfully deleted and replaced
	PDFAction        string // "none", "attached", "versioned", "replaced", "skipped", "failed" — what happened to the searchable PDF
	PDFDetail        string // human-readable reason for "skipped"/"failed"

	// Complete is the verdict of ocrCompleteness: every page of the document
	// has a successfully stored result. Text may only be written to
	// paperless-ngx, and the OCR-complete tag only be set, when it is true.
	Complete bool
	// IncompleteReason says why Complete is false ("limited to 4 of 10 pages").
	IncompleteReason string
	// Skipped is set when no OCR ran because the document is already done
	// (it carries the OCR-complete tag, or its PDF has a text layer and
	// PDF_SKIP_EXISTING_OCR is on). Text is then the document's own content.
	Skipped bool
	// TotalPages is the document's real page count, PagesStored the number of
	// pages with a stored result.
	TotalPages  int
	PagesStored int
	// NewPagesStored counts the pages this run transcribed itself (as opposed
	// to pages taken over from an earlier run).
	NewPagesStored int
	// PageLimited says the only reason the run is not complete is the page
	// limit (OCR_LIMIT_PAGES): running it again would end the same way.
	PageLimited bool
}

// errOCRIncomplete is returned when something asks to write an OCR result to
// paperless-ngx that does not cover every page of the document.
var errOCRIncomplete = errors.New("the OCR result is not complete")

// ocrWriteBack builds the update that writes a finished OCR run back to its
// document: the text as content and the OCR-complete tag. It is the only
// place that puts either into an update, and it refuses unless the run is
// complete (see ocrCompleteness); a skipped run changes no content.
// removeTags are the trigger tags to take off in the same update.
func (app *App) ocrWriteBack(document Document, processed *ProcessedDocument, removeTags []string) (DocumentSuggestion, error) {
	if processed == nil {
		return DocumentSuggestion{}, fmt.Errorf("%w: no result", errOCRIncomplete)
	}
	if !processed.Complete && !processed.Skipped {
		reason := processed.IncompleteReason
		if reason == "" {
			reason = "not every page was transcribed"
		}
		return DocumentSuggestion{}, fmt.Errorf("%w: %s", errOCRIncomplete, reason)
	}
	suggestion := DocumentSuggestion{
		ID:               document.ID,
		OriginalDocument: document,
		RemoveTags:       removeTags,
	}
	if processed.Complete {
		suggestion.SuggestedContent = processed.Text
	}
	if app.pdfOCRTagging && app.pdfOCRCompleteTag != "" {
		suggestion.SuggestedTags = []string{app.pdfOCRCompleteTag}
		suggestion.KeepOriginalTags = true
		suggestion.AddTags = []string{app.pdfOCRCompleteTag}
	}
	return suggestion, nil
}

// HOCRCapable defines an interface for OCR providers that can generate hOCR
type HOCRCapable interface {
	// IsHOCREnabled returns whether hOCR generation is enabled
	IsHOCREnabled() bool

	// GetHOCRPages returns all hOCR pages collected during processing
	GetHOCRPages() []hocr.Page

	// GetHOCRDocument returns the complete hOCR document structure
	GetHOCRDocument() (*hocr.HOCR, error)

	// ResetHOCR clears any stored hOCR data
	ResetHOCR()
}

func shouldFallbackWholePDF(err error) bool {
	if err == nil {
		return false
	}

	message := strings.ToLower(err.Error())
	return (strings.Contains(message, "page") && strings.Contains(message, "limit")) ||
		strings.Contains(message, "too many pages") ||
		strings.Contains(message, "maximum number of pages") ||
		strings.Contains(message, "maximum pages") ||
		strings.Contains(message, "supports up to") ||
		strings.Contains(message, "payload too large") ||
		strings.Contains(message, "request entity too large") ||
		strings.Contains(message, "document too large") ||
		strings.Contains(message, "file too large") ||
		strings.Contains(message, "status 413") ||
		strings.Contains(message, "status: 413") ||
		strings.Contains(message, "status code 413") ||
		strings.Contains(message, "exceeds the limit")
}

// ocrProviderForRun returns the OCR provider for one run, with the OCR prompt
// rendered for the document. It is nil when OCR is not enabled.
func (app *App) ocrProviderForRun(options OCROptions, docLogger *logrus.Entry) (ocr.Provider, error) {
	provider := app.getOCRProvider()

	// Render OCR prompt per-document with existing content (same pattern as title/tag/etc. prompts).
	// A run-scoped Prompt Override takes precedence over the saved template.
	// Use a call-scoped provider clone to avoid mutating the shared singleton.
	var ocrPrompt string
	var err error
	if options.PromptOverride != "" {
		ocrPrompt, err = renderOCRPromptOverride(options.PromptOverride, options.ExistingContent)
		if err != nil {
			// An override the user explicitly typed must not silently fall back.
			return nil, fmt.Errorf("prompt override failed to render: %w", err)
		}
	} else {
		ocrPrompt, err = renderOCRPrompt(options.ExistingContent)
		if err != nil {
			docLogger.WithError(err).Warn("Failed to render per-document OCR prompt, using provider default")
			ocrPrompt = ""
		}
	}
	if ocrPrompt != "" {
		if llmProv, ok := provider.(*ocr.LLMProvider); ok {
			provider = llmProv.WithPrompt(ocrPrompt)
		}
	}
	return provider, nil
}

// ProcessDocumentOCR processes a document through OCR and returns the combined text, hOCR and PDF
func (app *App) ProcessDocumentOCR(ctx context.Context, documentID int, options OCROptions, jobID string) (*ProcessedDocument, error) {
	// Validate options for safety
	if !options.UploadPDF && options.ReplaceOriginal {
		return nil, fmt.Errorf("invalid OCROptions: cannot set ReplaceOriginal=true when UploadPDF=false")
	}
	if options.UploadMode == PDFUploadModeVersion && options.ReplaceOriginal {
		return nil, fmt.Errorf("invalid OCROptions: cannot set ReplaceOriginal=true when UploadMode=%s", PDFUploadModeVersion)
	}

	docLogger := documentLogger(documentID)
	if jobID != "" {
		docLogger = docLogger.WithField("job_id", jobID)
	}
	docLogger.Info("Starting OCR processing")

	provider, err := app.ocrProviderForRun(options, docLogger)
	if err != nil {
		return nil, err
	}

	// Determine the actual process mode to use
	processMode := options.ProcessMode
	if processMode == "" {
		processMode = app.ocrProcessMode
	} else if processMode != "image" && processMode != "pdf" && processMode != "whole_pdf" {
		return nil, fmt.Errorf("invalid ProcessMode: %s, must be one of: image, pdf, whole_pdf", processMode)
	}

	// Skip OCR if PDF already has OCR
	if app.pdfSkipExistingOCR && (processMode == "pdf" || processMode == "whole_pdf") {
		docLogger.Infof("Checking for existing OCR in PDF document (mode: %s)...", processMode)

		document, err := app.Client.GetDocument(ctx, documentID)
		if err != nil {
			return nil, fmt.Errorf("error fetching document %d: %w", documentID, err)
		}

		// Skip OCR if the document already has the OCR complete tag
		if app.pdfOCRTagging {
			if containsTagCaseInsensitive(document.Tags, app.pdfOCRCompleteTag) {
				docLogger.Infof("Document already has OCR complete tag '%s', skipping OCR processing", app.pdfOCRCompleteTag)
				return &ProcessedDocument{
					ID:      documentID,
					Text:    document.Content,
					Skipped: true,
				}, nil
			}
		}

		// Then check if PDF has OCR layers (if enabled and applicable mode)
		if app.pdfSkipExistingOCR && (processMode == "pdf" || processMode == "whole_pdf") {
			docLogger.Infof("Checking for existing OCR in PDF document (mode: %s)...", processMode)

			// Download the PDF to check for OCR layers
			_, pdfBytes, _, err := app.Client.DownloadDocumentAsPDF(ctx, documentID, 0, false)
			if err != nil {
				docLogger.Warnf("Failed to download PDF for OCR detection: %v, continuing with OCR process", err)
			} else {
				// Configure pdfocr with Strict mode
				pdfConfig := pdfocr.DefaultConfig()
				pdfConfig.Strict = true

				// Use pdfocr to detect existing OCR
				ocrResult, err := pdfocr.DetectOCR(pdfBytes, pdfConfig)
				if err != nil {
					docLogger.Warnf("OCR detection error: %v, continuing with OCR process", err)
				} else if ocrResult.HasOCR || ocrResult.HasLayerOCR {
					docLogger.Infof("⚠️ Skipping OCR processing - detected existing OCR layers in PDF")
					return &ProcessedDocument{
						ID:      documentID,
						Text:    document.Content,
						Skipped: true,
					}, nil
				}
			}
		}
	}
	if provider == nil {
		// The OCR provider follows the AI provider mode, which can be switched
		// while a job is queued; a mode without a vision provider has none.
		return nil, fmt.Errorf("OCR is not enabled: no OCR provider is configured")
	}

	// Check if we have an hOCR-capable provider
	var hocrCapable HOCRCapable
	var hasHOCR bool

	hocrCapable, hasHOCR = provider.(HOCRCapable)

	// Reset hOCR if the provider supports it
	if hasHOCR {
		hocrCapable.ResetHOCR()
	} else {
		docLogger.Debug("OCR provider does not support hOCR")
	}

	// Run options are resolved against saved/env defaults before processing.
	// Keep an explicit zero here: it means process every page.
	pageLimit := options.LimitPages

	var imageDataList [][]byte
	var originalPDFData []byte
	var totalPdfPages int
	var fullText string
	var outcome ocrRunOutcome
	newPagesStored := 0

	// Default process mode to app's ocrProcessMode if not set in options
	processMode = options.ProcessMode
	if processMode == "" {
		processMode = app.ocrProcessMode
	}

	// The page outcome is recorded on the run however this function ends.
	recordOutcome := func() {
		if err := recordOCRRunOutcome(app.Database, jobID, outcome); err != nil {
			docLogger.WithError(err).Warn("Failed to record the OCR run outcome")
		}
	}

	if processMode == "whole_pdf" {
		// Process the entire PDF in one go, skipping the splitting step
		var pdfBytes []byte
		var err error
		_, pdfBytes, totalPdfPages, err = app.Client.DownloadDocumentAsPDF(ctx, documentID, 0, false)
		if err != nil {
			return nil, fmt.Errorf("error downloading document PDF for document %d: %w", documentID, err)
		}

		// Store the PDF data in the outer variable
		originalPDFData = pdfBytes

		// Record the page total so progress reporting has a denominator
		// (whole_pdf reports a single step, but the UI still divides by it).
		jobStore.setTotalPages(jobID, totalPdfPages)
		outcome.TotalPages = totalPdfPages

		docLogger.WithFields(logrus.Fields{
			"pdf_size":         len(originalPDFData),
			"total_page_count": totalPdfPages,
		}).Debug("Processing whole PDF document")

		// Process the whole PDF in one go; page 0 indicates the entire document.
		text, _, genInfoJSON, err := transcribeOnce(ctx, provider, originalPDFData, 0, docLogger)
		if err != nil {
			if shouldFallbackWholePDF(err) {
				docLogger.WithError(err).WithField("fallback_process_mode", "pdf").Warn("Whole-PDF OCR hit a provider limit, retrying in per-page PDF mode")
				fallbackOptions := options
				fallbackOptions.ProcessMode = "pdf"
				return app.ProcessDocumentOCR(ctx, documentID, fallbackOptions, jobID)
			}
			outcome.IncompleteReason = "the document could not be transcribed"
			recordOutcome()
			return nil, fmt.Errorf("error performing OCR for document %d: %w", documentID, err)
		}
		status := pageStatusOK
		if ocr.IsShortPageText(text) {
			// A short answer for a whole document: ask once more, then take
			// the longer one. Short is not a failure (the pages may be blank).
			docLogger.Info("The document's text is short; asking the provider once more")
			secondText, _, secondInfo, secondErr := transcribeOnce(ctx, provider, originalPDFData, 0, docLogger)
			if secondErr != nil {
				outcome.IncompleteReason = "the document could not be transcribed"
				recordOutcome()
				return nil, fmt.Errorf("error performing OCR for document %d: %w", documentID, secondErr)
			}
			if ocr.CountLettersAndDigits(secondText) > ocr.CountLettersAndDigits(text) {
				text, genInfoJSON = secondText, secondInfo
			}
			if ocr.IsShortPageText(text) {
				status = pageStatusLowText
				outcome.LowTextPages = []int{0}
			}
		}

		docLogger.WithField("content_length", len(text)).Debug("OCR completed for full document")
		fullText = text

		// whole_pdf yields one combined text; store it as a single page result
		// so the Playground can show and compare it like any other run.
		saveCtx, cancel := ocrSaveTimeoutContext(ctx)
		saveErr := saveOCRPage(saveCtx, app.Database, OCRPageResult{
			DocumentID: documentID, JobID: jobID, PageIndex: 0, Text: text, GenerationInfo: genInfoJSON, Status: status,
		})
		cancel()
		if saveErr != nil {
			docLogger.WithError(saveErr).Error("Failed to save OCR result to database")
			outcome.IncompleteReason = "the document's text could not be stored"
			recordOutcome()
			return nil, fmt.Errorf("error storing the OCR result for document %d: %w", documentID, saveErr)
		}
		// The provider was given the whole document and its answer was not
		// cut off: every page is covered by the one stored result.
		outcome.Complete = true
		outcome.PagesStored = totalPdfPages
		newPagesStored = totalPdfPages
		jobStore.updatePagesDone(jobID, totalPdfPages)
		recordOutcome()
	} else {
		// Page by page: "pdf" sends single-page PDFs, "image" rendered pages.
		var source ocrPageSource
		if processMode == "pdf" {
			pdfPaths, pdfData, pdfPageCount, err := app.Client.DownloadDocumentAsPDF(ctx, documentID, pageLimit, true)
			pdfSource := &filePageSource{paths: pdfPaths, total: pdfPageCount}
			if err != nil {
				pdfSource.Close()
				return nil, fmt.Errorf("error downloading document PDFs for document %d: %w", documentID, err)
			}
			checksum := sha256.Sum256(pdfData)
			pdfSource.checksum = hex.EncodeToString(checksum[:])
			originalPDFData = pdfData
			source = pdfSource
		} else {
			var err error
			source, err = app.openImagePageSource(ctx, documentID, pageLimit)
			if err != nil {
				return nil, fmt.Errorf("error downloading document images for document %d: %w", documentID, err)
			}
		}
		defer source.Close()

		wantSearchablePDF := options.UploadPDF || app.createLocalHOCR || app.createLocalPDF || hasHOCR
		pagedOptions := pagedOCROptions{
			documentID:  documentID,
			jobID:       jobID,
			limitPages:  pageLimit,
			concurrency: ocrPageConcurrency(),
			tiles:       1,
			// A searchable PDF or hOCR is built from the provider's answers
			// of this very run, page after page: such a run transcribes every
			// page itself and in order.
			resume: !wantSearchablePDF,
		}
		if hasHOCR {
			pagedOptions.concurrency = 1
		}
		if processMode == "image" {
			if _, isLLM := provider.(*ocr.LLMProvider); isLLM {
				pagedOptions.tiles = ocrPageTiles()
			}
			pagedOptions.keepImages = hasHOCR && (options.UploadPDF || (app.createLocalPDF && app.localPDFPath != ""))
			// Pages that already carry good text can skip OCR. A searchable PDF
			// or hOCR needs OCR coordinates for every page, so routing stays
			// off when either is produced.
			if wantSearchablePDF {
				if ocrSkipDigitalPages {
					docLogger.Info("Page routing is off for this run: a searchable PDF or hOCR needs OCR on every page")
				}
			} else {
				pagedOptions.routes = func(pages, totalPages int) []pageRoute {
					return app.planPageRouting(ctx, documentID, pages, totalPages, docLogger)
				}
			}
		}
		tiles := pagedOptions.tiles
		pagedOptions.fingerprint = func(checksum string) string {
			return app.ocrRunFingerprint(checksum, processMode, options, tiles)
		}

		paged := app.runPagedOCR(ctx, provider, source, pagedOptions, docLogger)
		totalPdfPages = paged.totalPages
		newPagesStored = paged.newlyStored
		outcome = paged.outcome(pageLimit)
		recordOutcome()

		docLogger.WithFields(logrus.Fields{
			"total_page_count": paged.totalPages,
			"limit_pages":      pageLimit,
			"pages_stored":     len(paged.stored),
			"pages_reused":     paged.reused,
			"pages_failed":     len(paged.failed),
		}).Info("OCR page processing finished")

		if paged.abortErr != nil {
			return nil, paged.abortErr
		}
		if len(paged.stored) == 0 && len(paged.failed) > 0 {
			return nil, allPagesFailedError(documentID, paged.failed)
		}
		fullText = paged.text()
		if pagedOptions.keepImages {
			for index := 0; index < paged.totalPages; index++ {
				if img, ok := paged.images[index]; ok {
					imageDataList = append(imageDataList, img)
				}
			}
		}
	}

	if !outcome.Complete {
		docLogger.WithField("reason", outcome.IncompleteReason).Warn("OCR finished, but the document is not complete; its text will not be written to paperless-ngx")
	}

	// Create ProcessedDocument to hold all the results
	processedDoc := &ProcessedDocument{
		ID:               documentID,
		Text:             fullText,
		PDFAction:        "none",
		Complete:         outcome.Complete,
		IncompleteReason: outcome.IncompleteReason,
		TotalPages:       outcome.TotalPages,
		PagesStored:      outcome.PagesStored,
		NewPagesStored:   newPagesStored,
		PageLimited:      !outcome.Complete && len(outcome.FailedPages) == 0 && pageLimit > 0 && outcome.IncompleteReason == fmt.Sprintf("limited to %d of %d pages", pageLimit, outcome.TotalPages),
	}

	if options.UploadPDF && !hasHOCR {
		processedDoc.PDFAction = "skipped"
		processedDoc.PDFDetail = "The configured OCR provider does not produce hOCR; searchable PDFs need an hOCR-capable provider."
		docLogger.Warn("Searchable PDF requested but provider is not hOCR-capable")
	}

	// Generate complete hOCR if we have hOCR capability
	if hasHOCR {
		hocrDoc, err := hocrCapable.GetHOCRDocument()
		if err == nil && hocrDoc != nil {
			// Store the hOCR struct in the processed document
			processedDoc.HOCRStruct = hocrDoc

			// Generate the HTML from the complete document
			hOCR, err := hocr.GenerateHOCRDocument(hocrDoc)
			if err == nil {
				docLogger.WithField("page_count", len(hocrCapable.GetHOCRPages())).
					Info("Successfully generated hOCR document")

				// Store the HTML in the processed document
				processedDoc.HOCR = hOCR

				// Save the hOCR to a file if enabled
				if app.createLocalHOCR && app.localHOCRPath != "" {
					if err := app.saveHOCRToFile(documentID, hOCR); err != nil {
						docLogger.WithError(err).Error("Failed to save hOCR file")
					} else {
						docLogger.Info("Successfully saved hOCR file")
					}
				}

				// Generate the searchable PDF when a local copy is configured or
				// this run wants to upload one. (Historically this was gated on
				// CREATE_LOCAL_PDF alone; per-run uploads must not depend on it.)
				wantLocalPDF := app.createLocalPDF && app.localPDFPath != ""
				if wantLocalPDF || options.UploadPDF {
					// SAFETY CHECK: a searchable PDF (which is uploaded with the
					// OCR-complete tag) is only built from a complete run.
					if !outcome.Complete {
						docLogger.WithFields(logrus.Fields{
							"pages_stored": outcome.PagesStored,
							"total_pages":  totalPdfPages,
							"limit":        pageLimit,
							"process_mode": processMode,
							"reason":       outcome.IncompleteReason,
						}).Warn("Not generating PDF because the OCR run does not cover every page of the document")
						if options.UploadPDF {
							processedDoc.PDFAction = "skipped"
							processedDoc.PDFDetail = fmt.Sprintf("Only %d of %d pages were transcribed (%s); a searchable PDF needs the whole document.", outcome.PagesStored, totalPdfPages, outcome.IncompleteReason)
						}
					} else {
						docLogger.Info("Applying OCR to PDF")

						// Set up PDF configuration
						pdfConfig := pdfocr.DefaultConfig()

						var pdfData []byte
						var err error

						// For both "pdf" and "whole_pdf" modes, use ApplyOCR with original PDF data.
						// pdfocr.ApplyOCR transitively calls into gofpdi which can panic on
						// malformed PDFs (#945). Recover so the worker keeps draining the queue.
						applyOCR := func() (data []byte, err error) {
							defer func() {
								if r := recover(); r != nil {
									err = fmt.Errorf("apply OCR panicked: %v", r)
								}
							}()
							if (processMode == "pdf" || processMode == "whole_pdf") && originalPDFData != nil {
								docLogger.Debug("Using ApplyOCR with original PDF data")
								return pdfocr.ApplyOCR(originalPDFData, hocrDoc, pdfConfig)
							}
							if len(imageDataList) > 0 {
								docLogger.Debug("Using AssembleWithOCR with image data")
								return pdfocr.AssembleWithOCR(hocrDoc, imageDataList, pdfConfig)
							}
							return nil, fmt.Errorf("no suitable data available for PDF generation")
						}
						pdfData, err = applyOCR()

						if err != nil {
							docLogger.WithError(err).Error("Failed to apply OCR to PDF")
							if options.UploadPDF {
								processedDoc.PDFAction = "failed"
								processedDoc.PDFDetail = fmt.Sprintf("PDF generation failed: %v", err)
							}
						} else {
							// Store PDF data in the processed document struct
							processedDoc.PDFData = pdfData

							// Save the PDF to a file when a local copy is configured
							if wantLocalPDF {
								if err := app.savePDFToFile(ctx, documentID, pdfData); err != nil {
									docLogger.WithError(err).Error("Failed to save PDF file")
								} else {
									docLogger.Info("Successfully generated and saved PDF")
								}
							}

							// Upload PDF to paperless-ngx if requested
							if options.UploadPDF && pdfData != nil {
								err := app.uploadProcessedPDF(ctx, documentID, pdfData, options, docLogger)
								var replaceErr *replaceAfterUploadError
								var unconfirmedErr *versionUnconfirmedError
								switch {
								case err == nil && options.UploadMode == PDFUploadModeVersion:
									processedDoc.PDFAction = "versioned"
								case errors.As(err, &unconfirmedErr):
									processedDoc.PDFAction = "versioned"
									processedDoc.PDFDetail = fmt.Sprintf("Uploaded, but paperless-ngx had not confirmed the new version when paperless-gpt stopped waiting; check task %s in paperless-ngx.", unconfirmedErr.taskID)
								case err == nil && options.ReplaceOriginal:
									processedDoc.ReplacedOriginal = true
									processedDoc.PDFAction = "replaced"
								case err == nil:
									processedDoc.PDFAction = "attached"
								case errors.As(err, &replaceErr):
									// The searchable PDF was uploaded; only deleting the
									// original failed. Report it as attached-with-warning
									// rather than "failed" so the user isn't misled into a
									// retry that would create a duplicate.
									docLogger.WithError(err).Error("PDF uploaded but original could not be replaced")
									processedDoc.PDFAction = "attached"
									processedDoc.PDFDetail = fmt.Sprintf("Searchable PDF was uploaded, but the original could not be deleted: %v", replaceErr.cause)
								default:
									docLogger.WithError(err).Error("Failed to upload processed PDF")
									processedDoc.PDFAction = "failed"
									processedDoc.PDFDetail = fmt.Sprintf("PDF upload failed: %v", err)
								}
							}
						}
					}
				}
			} else {
				docLogger.WithError(err).Error("Failed to generate hOCR")
				if options.UploadPDF {
					processedDoc.PDFAction = "failed"
					processedDoc.PDFDetail = fmt.Sprintf("hOCR generation failed: %v", err)
				}
			}
		} else if err != nil {
			docLogger.WithError(err).Error("Failed to create hOCR document")
			if options.UploadPDF {
				processedDoc.PDFAction = "failed"
				processedDoc.PDFDetail = fmt.Sprintf("hOCR document creation failed: %v", err)
			}
		}
	}

	docLogger.Info("OCR processing completed successfully")
	return processedDoc, nil
}

// saveHOCRToFile saves the hOCR HTML to a file
// TODO: Implement a proper solution to store this alongside the document in Paperless
func (app *App) saveHOCRToFile(documentID int, hOCR string) error {
	// Ensure the directory exists
	if err := os.MkdirAll(app.localHOCRPath, 0750); err != nil {
		return fmt.Errorf("failed to create HOCR output directory: %w", err)
	}

	// Create the file path
	filename := fmt.Sprintf("%08d_paperless-gpt_ocr.hocr", documentID)
	filePath := filepath.Join(app.localHOCRPath, filename)

	// Write the HOCR to the file
	if err := os.WriteFile(filePath, []byte(hOCR), 0600); err != nil {
		return fmt.Errorf("failed to write HOCR file: %w", err)
	}

	return nil
}

// savePDFToFile saves the PDF data to a file
func (app *App) savePDFToFile(ctx context.Context, documentID int, pdfData []byte) error {
	// Ensure the directory exists
	if err := os.MkdirAll(app.localPDFPath, 0750); err != nil {
		return fmt.Errorf("failed to create PDF output directory: %w", err)
	}

	// Always use PDF extension for generated PDFs
	filename := fmt.Sprintf("%08d_paperless-gpt_ocr.pdf", documentID)

	// Create the file path
	filePath := filepath.Join(app.localPDFPath, filename)

	// Write the PDF to the file
	if err := os.WriteFile(filePath, pdfData, 0600); err != nil {
		return fmt.Errorf("failed to write PDF file: %w", err)
	}

	return nil
}

// Upload PDF to Paperless
func (app *App) createOCRCompleteTag(ctx context.Context, originalDoc *Document, logger *logrus.Entry) (int, error) {
	objPerms, err := app.Client.GetPermissions(ctx, originalDoc)
	if err != nil {
		logger.WithError(err).Warn("Could not get permissions for OCR complete tag")
	}
	return app.Client.CreateTag(ctx, app.pdfOCRCompleteTag, objPerms)
}

func (app *App) uploadProcessedPDF(ctx context.Context, documentID int, pdfData []byte, options OCROptions, logger *logrus.Entry) error {
	if options.UploadMode == PDFUploadModeVersion {
		return app.uploadProcessedPDFAsVersion(ctx, documentID, pdfData, logger)
	}

	// Get the original document metadata
	originalDoc, err := app.Client.GetDocument(ctx, documentID)
	if err != nil {
		return fmt.Errorf("error fetching original document: %w", err)
	}

	// Always use PDF extension for generated PDFs
	filename := fmt.Sprintf("%08d_paperless-gpt_ocr.pdf", documentID)

	// Prepare metadata for the upload
	metadata := map[string]interface{}{
		"title": originalDoc.Title,
	}

	// Copy metadata from original document if requested
	if options.CopyMetadata {
		// Get tag IDs
		allTags, err := app.Client.GetAllTags(ctx)
		if err == nil {
			var tagIDs []int
			for _, tagName := range originalDoc.Tags {
				if tagID, ok := allTags[tagName]; ok {
					tagIDs = append(tagIDs, tagID)
				}
			}

			// Add or create the OCR complete tag if tagging is enabled
			if app.pdfOCRTagging {
				if tagID, ok := allTags[app.pdfOCRCompleteTag]; ok {
					tagIDs = append(tagIDs, tagID)
				} else {
					// Create the tag if it doesn't exist
					tagID, err := app.createOCRCompleteTag(ctx, &originalDoc, logger)
					if err == nil {
						tagIDs = append(tagIDs, tagID)
					} else {
						logger.WithError(err).Warn("Could not create OCR complete tag")
					}
				}
			}

			if len(tagIDs) > 0 {
				metadata["tags"] = tagIDs
			}
		}

		// Get correspondent ID
		if originalDoc.Correspondent != "" {
			allCorrespondents, err := app.Client.GetAllCorrespondents(ctx)
			if err == nil {
				if correspondentID, ok := allCorrespondents[originalDoc.Correspondent]; ok {
					metadata["correspondent"] = correspondentID
				}
			}
		}

		// Set created date if available
		if originalDoc.CreatedDate != "" {
			metadata["created"] = originalDoc.CreatedDate
		}
	} else if app.pdfOCRTagging {
		// Even if not copying all metadata, still add the OCR complete tag if tagging is enabled
		allTags, err := app.Client.GetAllTags(ctx)
		if err == nil {
			if tagID, ok := allTags[app.pdfOCRCompleteTag]; ok {
				metadata["tags"] = []int{tagID}
			} else {
				// Create the tag if it doesn't exist
				tagID, err := app.createOCRCompleteTag(ctx, &originalDoc, logger)
				if err == nil {
					metadata["tags"] = []int{tagID}
				} else {
					logger.WithError(err).Warn("Could not create OCR complete tag")
				}
			}
		}
	}

	// Upload the PDF
	logger.WithField("filename", filename).Info("Uploading processed PDF to Paperless-ngx")
	taskID, err := app.Client.UploadDocument(ctx, pdfData, filename, metadata)
	if err != nil {
		return fmt.Errorf("error uploading PDF: %w", err)
	}

	logger.WithField("task_id", taskID).Info("PDF uploaded successfully")

	// If replacing the original is requested, delete it after upload, but
	// only once paperless-ngx has confirmed that the upload was imported.
	// Deleting on anything less (status unreadable, still pending when we stop
	// waiting) can leave neither the original nor the replacement.
	if options.ReplaceOriginal {
		logger.Info("Waiting for document processing to complete before deletion...")
		imported, reason, err := app.waitForImport(ctx, taskID, logger)
		if err != nil {
			return err
		}
		if !imported {
			return &replaceAfterUploadError{cause: fmt.Errorf(
				"paperless-ngx did not confirm the import of the searchable PDF (task %s: %s), so the original was kept; delete it once the new document shows up", taskID, reason)}
		}

		// Delete original document. The PDF is already uploaded at this point,
		// so signal that distinctly: the caller must not report the whole upload
		// as failed (a retry would create a duplicate).
		if err := app.Client.DeleteDocument(ctx, documentID); err != nil {
			return &replaceAfterUploadError{cause: err}
		}
		logger.Info("Original document deleted successfully")
	}

	return nil
}

// waitForImport polls an upload task until paperless-ngx reports it done.
// imported is true only for a SUCCESS status. A FAILURE status is returned as
// an error; anything else (status unreadable, still pending when the wait
// ends) returns imported=false with the reason, so the caller can keep data
// it would otherwise delete.
func (app *App) waitForImport(ctx context.Context, taskID string, logger *logrus.Entry) (imported bool, reason string, err error) {
	reason = "still pending"
	for attempt := 0; attempt < taskPollAttempts; attempt++ {
		task, statusErr := app.Client.GetTaskStatus(ctx, taskID)
		if statusErr != nil {
			reason = fmt.Sprintf("status unavailable: %v", statusErr)
		} else {
			status, _ := task["status"].(string)
			switch {
			case strings.EqualFold(status, "SUCCESS"):
				logger.Info("Document processing completed successfully")
				return true, "", nil
			case strings.EqualFold(status, "FAILURE"):
				return false, "", fmt.Errorf("document processing failed, not deleting original document: %v", taskResultDetail(task))
			case status == "":
				reason = "status unknown"
			default:
				reason = "still " + strings.ToLower(status)
			}
		}
		if attempt < taskPollAttempts-1 {
			logger.Infof("Document not imported yet (%s), waiting %v before checking again", reason, taskPollInterval)
			select {
			case <-ctx.Done():
				return false, ctx.Err().Error(), nil
			case <-time.After(taskPollInterval):
			}
		}
	}
	logger.Warnf("paperless-ngx did not confirm the import (%s); keeping the original document", reason)
	return false, reason, nil
}

// uploadProcessedPDFAsVersion adds the searchable PDF as a new version of the
// same document. Unlike a new-document upload there is no metadata to copy and
// nothing to delete: tags, custom fields, notes and the id stay on the document,
// and paperless-ngx keeps the original file as the previous version.
func (app *App) uploadProcessedPDFAsVersion(ctx context.Context, documentID int, pdfData []byte, logger *logrus.Entry) error {
	filename := fmt.Sprintf("%08d_paperless-gpt_ocr.pdf", documentID)
	taskID, err := app.Client.UploadDocumentVersion(ctx, documentID, pdfData, filename, "paperless-gpt OCR")
	if err != nil {
		return fmt.Errorf("error uploading PDF as new version: %w", err)
	}
	taskLogger := logger.WithField("task_id", taskID)
	taskLogger.Info("Searchable PDF uploaded; waiting for paperless-ngx to add it as a new version")

	// paperless-ngx only queues the import. Report a rejected import as a
	// failure instead of as a new version that never appears. An unknown
	// outcome (status unreadable, still pending) is not a failure: the upload
	// was accepted and retrying would add a second version.
	var lastErr error
	for attempt := 0; attempt < taskPollAttempts; attempt++ {
		task, err := app.Client.GetTaskStatus(ctx, taskID)
		if err != nil {
			lastErr = err
		} else {
			lastErr = nil
			status, _ := task["status"].(string)
			switch {
			case strings.EqualFold(status, "SUCCESS"):
				taskLogger.Info("paperless-ngx added the searchable PDF as a new version")
				return nil
			case strings.EqualFold(status, "FAILURE"):
				return fmt.Errorf("paperless-ngx rejected the new version: %v", taskResultDetail(task))
			}
		}
		if attempt < taskPollAttempts-1 {
			select {
			case <-ctx.Done():
				return &versionUnconfirmedError{taskID: taskID, cause: ctx.Err()}
			case <-time.After(taskPollInterval):
			}
		}
	}
	if lastErr != nil {
		taskLogger.WithError(lastErr).Warn("Could not check whether paperless-ngx added the new version")
	} else {
		taskLogger.Warn("paperless-ngx has not finished adding the new version; not waiting longer")
	}
	return &versionUnconfirmedError{taskID: taskID, cause: lastErr}
}

// versionUnconfirmedError means the searchable PDF was accepted for import as a
// new version, but paperless-ngx had not confirmed it when paperless-gpt stopped
// waiting. It is not a failure: retrying would add a second version.
type versionUnconfirmedError struct {
	taskID string
	cause  error
}

func (e *versionUnconfirmedError) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("paperless-ngx has not confirmed the new version (task %s): %v", e.taskID, e.cause)
	}
	return fmt.Sprintf("paperless-ngx has not confirmed the new version yet (task %s)", e.taskID)
}

func (e *versionUnconfirmedError) Unwrap() error { return e.cause }

// Waiting on paperless-ngx to import a new version; tests shorten these.
var (
	taskPollAttempts = 12
	taskPollInterval = 5 * time.Second
)

// taskResultDetail picks the most useful failure detail from a task object.
func taskResultDetail(task map[string]interface{}) interface{} {
	for _, key := range []string{"result_data", "result"} {
		if detail, ok := task[key]; ok && detail != nil {
			return detail
		}
	}
	return "no detail from paperless-ngx"
}

// What to do with a page whose OCR output the provider rejected as degenerate
// (see ocr.DegenerateOutputError), selected with OCR_DEGENERATE_PAGE_ACTION.
const (
	// Fail the page and stop the run: the document goes through the regular
	// OCR failure handling and never receives the OCR-complete tag. The default.
	degeneratePageActionFail = "fail"
	// Fail the page but go on with the other pages, like a failed page under
	// OCR_SKIP_FAILED_PAGES. The page stays recorded as failed and the
	// document is not complete.
	degeneratePageActionSkip = "skip"
	// Store the output anyway (the behavior before the check existed). An
	// answer cut off at the token limit is never stored, whatever this says.
	degeneratePageActionAccept = "accept"
)

func parseDegeneratePageAction(raw string) string {
	switch action := strings.ToLower(strings.TrimSpace(raw)); action {
	case degeneratePageActionSkip, degeneratePageActionAccept:
		return action
	default:
		return degeneratePageActionFail
	}
}

// degenerateResultForReview turns a degenerate-output error into its rejected
// result, for callers that show the text to a person before anything is
// stored. Every other outcome passes through unchanged. what names the
// request in the log line.
func degenerateResultForReview(result *ocr.OCRResult, err error, what string) (*ocr.OCRResult, error) {
	if degenerate := ocr.AsDegenerateOutput(err); degenerate != nil && degenerate.Result != nil {
		log.Warnf("%s returned degenerate output (%s); returning it for review", what, degenerate.Reason)
		return degenerate.Result, nil
	}
	return result, err
}

// allPagesFailedError is the error for a run in which every page that was
// tried failed, so there is nothing to store. If all of them failed with
// degenerate output the error stays one, so the callers give up on the
// document at once (see ocrGiveUpReason).
func allPagesFailedError(documentID int, failed map[int]error) error {
	indexes := make([]int, 0, len(failed))
	for index := range failed {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for _, index := range indexes {
		if ocr.AsDegenerateOutput(failed[index]) == nil {
			return fmt.Errorf("OCR failed for all processed pages for document %d (first: page %d: %v)", documentID, indexes[0]+1, failed[indexes[0]])
		}
	}
	return fmt.Errorf("OCR failed for all processed pages for document %d: %w", documentID, failed[indexes[0]])
}

// ocrFailureCounts reports whether a failed OCR run counts against the
// document. A shutdown, an unreachable provider and an account or service
// problem of the LLM provider never do: they say nothing about the document.
// Degenerate output always does, even with the retry budget switched off.
func ocrFailureCounts(ctx context.Context, err error) bool {
	if ctx.Err() != nil || isUnreachable(err) || llmerrors.IsDocumentIndependent(err) {
		return false
	}
	return ocrMaxRetries > 0 || ocr.AsDegenerateOutput(err) != nil
}

// ocrGiveUpReason reports whether a document is given up on after a failure
// that counted, and why. Degenerate output (a repetition loop, symbol noise,
// commentary) is the exception to the retry budget: the provider already
// regenerated the page, and asking again would buy the same answer. A cut-off
// answer is not: the next attempt can come out shorter.
func ocrGiveUpReason(err error, attempts int) (string, bool) {
	if ocr.AsDegenerateOutput(err) != nil && !errors.Is(err, llmerrors.ErrTruncated) {
		return "OCR produced degenerate output", true
	}
	return fmt.Sprintf("OCR failed %d times", attempts), attempts >= ocrMaxRetries
}
