package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"paperless-gpt/internal/llmerrors"
	"paperless-gpt/ocr"

	"github.com/gin-gonic/gin"
)

// applyOCRRunRequest is the body of POST /api/documents/:id/ocr/apply.
type applyOCRRunRequest struct {
	// JobID names the run whose pages are applied.
	JobID string `json:"job_id"`
	// Pages are the pages a person edited in the UI; their text replaces the
	// stored text of the page.
	Pages []struct {
		PageIndex int    `json:"page_index"`
		Text      string `json:"text"`
	} `json:"pages"`
}

// errOCRRunNotFound is returned when a run to apply does not exist for the
// document.
var errOCRRunNotFound = errors.New("no such OCR run for this document")

// applyOCRRun writes the text of a stored OCR run to its document, the
// "apply" step of the OCR page. It goes through the same completeness check
// and the same write-back gate as the automatic queues: the run must hold a
// stored result for every page of the document, otherwise nothing is written
// and the error says which pages are missing. Edited pages are stored first
// and count as stored pages, so a person can complete a run by hand.
func (app *App) applyOCRRun(ctx context.Context, documentID int, req applyOCRRunRequest) (*ProcessedDocument, error) {
	if app.Database == nil {
		return nil, errors.New("no database")
	}
	run, err := GetOCRRunByJobID(app.Database, req.JobID)
	if err != nil || run.JobID == "" || run.DocumentID != documentID {
		return nil, errOCRRunNotFound
	}

	wholeDocument := run.ProcessMode == "whole_pdf"
	lastPage := run.TotalPages - 1
	if wholeDocument {
		lastPage = 0
	}
	for _, edit := range req.Pages {
		if edit.PageIndex < 0 || edit.PageIndex > lastPage {
			return nil, fmt.Errorf("%w: page %d is not a page of this document", errOCRIncomplete, edit.PageIndex+1)
		}
		saveCtx, cancel := ocrSaveTimeoutContext(ctx)
		err := saveOCRPage(saveCtx, app.Database, OCRPageResult{
			DocumentID: documentID, JobID: run.JobID, PageIndex: edit.PageIndex, Text: edit.Text, Status: pageStatusManual,
		})
		cancel()
		if err != nil {
			return nil, fmt.Errorf("storing the edited page %d: %w", edit.PageIndex+1, err)
		}
	}

	pages, err := storedOCRPages(app.Database, documentID, run.JobID)
	if err != nil {
		return nil, err
	}
	stored := make(map[int]bool, len(pages))
	indexes := make([]int, 0, len(pages))
	for index := range pages {
		stored[index] = true
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)

	var complete bool
	var reason string
	if wholeDocument {
		// One stored result stands for the whole document in this mode; the
		// run itself recorded whether the provider's answer was complete.
		complete = stored[0] && (run.Complete || pages[0].Status == pageStatusManual)
		if !complete {
			reason = "the run did not produce a complete transcription"
		}
	} else {
		complete, reason = ocrCompleteness(run.TotalPages, stored, nil, 0)
	}

	var texts []string
	for _, index := range indexes {
		if text := pages[index].Text; strings.TrimSpace(text) != "" {
			texts = append(texts, text)
		}
	}
	processed := &ProcessedDocument{
		ID:               documentID,
		Text:             strings.Join(texts, "\n\n"),
		Complete:         complete,
		IncompleteReason: reason,
		TotalPages:       run.TotalPages,
		PagesStored:      len(pages),
	}

	document, err := app.Client.GetDocument(ctx, documentID)
	if err != nil {
		return nil, fmt.Errorf("fetching the document: %w", err)
	}
	suggestion, err := app.ocrWriteBack(document, processed, nil)
	if err != nil {
		return processed, err
	}
	if err := app.Client.UpdateDocuments(ctx, []DocumentSuggestion{suggestion}, app.Database, false); err != nil {
		var partial *PartialUpdateError
		if !errors.As(err, &partial) {
			return processed, fmt.Errorf("updating the document: %w", err)
		}
		applyFailTagAfterPartialSuccess(ctx, app.Client, app.Database, partial.DocumentID, partial.DroppedFields)
	}

	// The run is complete now, also when a person completed it by hand.
	outcome := ocrRunOutcome{Complete: true, TotalPages: run.TotalPages, PagesStored: len(pages), PagesReused: run.PagesReused}
	for _, index := range indexes {
		switch pages[index].Status {
		case pageStatusBlank:
			outcome.BlankPages = append(outcome.BlankPages, index)
		case pageStatusLowText:
			outcome.LowTextPages = append(outcome.LowTextPages, index)
		}
	}
	if err := recordOCRRunOutcome(app.Database, run.JobID, outcome); err != nil {
		log.Warnf("Failed to record the outcome of OCR run %s: %v", run.JobID, err)
	}
	markOCRRunApplied(app.Database, run.JobID)
	return processed, nil
}

// applyOCRRunHandler handles POST /api/documents/:id/ocr/apply.
func (app *App) applyOCRRunHandler(c *gin.Context) {
	documentID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid document ID"})
		return
	}
	var req applyOCRRunRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("Invalid request payload: %v", err)})
		return
	}
	if req.JobID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "job_id is required: the text of a specific run is applied"})
		return
	}

	processed, err := app.applyOCRRun(c.Request.Context(), documentID, req)
	switch {
	case errors.Is(err, errOCRRunNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "No such OCR run for this document"})
	case errors.Is(err, errOCRIncomplete):
		reason := strings.TrimPrefix(err.Error(), errOCRIncomplete.Error()+": ")
		c.JSON(http.StatusConflict, gin.H{
			"error":  "This run does not cover every page of the document, so its text was not written. Nothing was changed. " + reason + ".",
			"reason": reason,
		})
	case err != nil:
		log.Errorf("Applying OCR run %s to document %d failed: %v", req.JobID, documentID, err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "Applying the text failed — nothing was written."})
	default:
		c.JSON(http.StatusOK, gin.H{
			"applied":      true,
			"pages":        processed.PagesStored,
			"total_pages":  processed.TotalPages,
			"complete_tag": app.pdfOCRTagging && app.pdfOCRCompleteTag != "",
		})
	}
}

// reOCRPage transcribes one page of a document again, for the page-by-page
// review in the UI, and stores the result under the given run (or the
// document's latest run).
//
// Only the requested page is rendered, from a fresh download: no page image
// is left behind for a later run to pick up, and a long document is not
// rendered as a whole for one page.
//
// The reviewer sees the result before anything is applied, so an answer the
// page rules reject (degenerate, or cut off) is returned for review. It is
// stored as "review", which does not count as a stored page until a person
// has edited it.
func (app *App) reOCRPage(ctx context.Context, documentID, pageIndex int, jobID string) (*ocr.OCRResult, error) {
	provider := app.getOCRProvider()
	if provider == nil {
		return nil, errors.New("OCR is not enabled: no OCR provider is configured")
	}
	source, err := app.openImagePageSource(ctx, documentID, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errReOCRPageUnavailable, err)
	}
	defer source.Close()
	if pageIndex < 0 || pageIndex >= source.Available() {
		return nil, fmt.Errorf("%w: page %d out of range: document has %d pages", errReOCRPageUnavailable, pageIndex+1, source.NumPages())
	}
	page, err := source.RenderPage(ctx, pageIndex, 1)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errReOCRPageUnavailable, err)
	}

	status := pageStatusOK
	result, err := provider.ProcessImage(ctx, page.Tiles[0], pageIndex+1)
	if errors.Is(err, llmerrors.ErrNoText) {
		result, err = &ocr.OCRResult{}, nil
	}
	if degenerate := ocr.AsDegenerateOutput(err); degenerate != nil && degenerate.Result != nil {
		log.Warnf("Re-OCR for doc %d page %d returned degenerate output (%s); returning it for review", documentID, pageIndex, degenerate.Reason)
		result, err = degenerate.Result, nil
		status = pageStatusReview
	}
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, nil
	}
	switch {
	case result.OcrLimitHit:
		status = pageStatusReview
	case status == pageStatusOK && ocr.IsShortPageText(result.Text):
		status = pageStatusLowText
	}

	var genInfoJSON string
	if result.GenerationInfo != nil {
		if b, err := json.Marshal(result.GenerationInfo); err == nil {
			genInfoJSON = string(b)
		}
	}
	// Attribute the corrected page to a run: an explicit job id wins,
	// otherwise the latest run of the document.
	if jobID == "" {
		jobID = LatestOCRRunJobID(app.Database, documentID)
	}
	saveCtx, cancel := ocrSaveTimeoutContext(ctx)
	defer cancel()
	if saveErr := saveOCRPage(saveCtx, app.Database, OCRPageResult{
		DocumentID: documentID, JobID: jobID, PageIndex: pageIndex, Text: result.Text,
		OcrLimitHit: result.OcrLimitHit, GenerationInfo: genInfoJSON, Status: status,
	}); saveErr != nil {
		log.Errorf("Failed to save re-OCR result for doc %d page %d: %v", documentID, pageIndex, saveErr)
	}
	return result, nil
}

// errReOCRPageUnavailable marks a re-OCR request whose page could not be
// fetched or does not exist.
var errReOCRPageUnavailable = errors.New("invalid page index or failed to render the page")
