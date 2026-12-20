package main

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// Coverage statuses of a document.
const (
	// coverageComplete: the latest run with stored pages covers every page.
	coverageComplete = "complete"
	// coverageIncomplete: that run has fewer stored pages than the PDF has pages.
	coverageIncomplete = "incomplete"
	// coverageNever: no page of the document is stored.
	coverageNever = "never"
	// coverageLegacy: only rows of an earlier version (no run) are stored.
	coverageLegacy = "legacy"
	// coverageFailed: OCR was given up on (fail tag), or the latest run failed
	// without leaving a page.
	coverageFailed = "failed"
)

// coverageEntry is what the coverage check reports for one document.
type coverageEntry struct {
	DocumentID int    `json:"document_id"`
	Title      string `json:"title"`
	// PageCount is paperless-ngx's page count of the document; null when
	// paperless-ngx does not report one.
	PageCount *int `json:"page_count"`
	// StoredPages is the number of pages with a stored successful result in
	// the latest run that has any (for status "legacy": the legacy rows).
	StoredPages int `json:"stored_pages"`
	// PagesMissing says fewer pages are stored than the PDF has.
	PagesMissing bool   `json:"pages_missing"`
	CompleteTag  bool   `json:"complete_tag"`
	FailTag      bool   `json:"fail_tag"`
	Queued       bool   `json:"queued"` // carries the OCR trigger tag
	Status       string `json:"status"`
	// Reason says why the document is not complete, when a run recorded it.
	Reason        string     `json:"reason,omitempty"`
	LastRunAt     *time.Time `json:"last_run_at,omitempty"`
	LastRunStatus string     `json:"last_run_status,omitempty"`
	// RequeueClassify is set while a re-transcription request is pending.
	RequeueClassify *bool `json:"requeue_classify,omitempty"`
}

// coverageLister is implemented by Paperless clients that can list every
// document with its page count in a few requests.
type coverageLister interface {
	ListDocumentsForCoverage(ctx context.Context) ([]coverageDocument, error)
}

// coverageTags are the ids of the tags the coverage check looks at.
type coverageTags struct {
	complete, fail, trigger int
}

func lookupCoverageTags(allTags map[string]int) coverageTags {
	find := func(name string) int {
		if name == "" {
			return 0
		}
		for tagName, id := range allTags {
			if strings.EqualFold(tagName, name) {
				return id
			}
		}
		return 0
	}
	return coverageTags{complete: find(pdfOCRCompleteTag), fail: find(failTag), trigger: find(autoOcrTag)}
}

// coverageStore is what the local database knows about the stored pages.
type coverageStore struct {
	// pages[documentID][jobID] is the number of stored pages; job "" holds
	// the legacy rows.
	pages    map[int]map[string]int
	runs     map[int][]OCRRun // newest first
	failures map[int]string   // last error of a document's OCR failure count
	requeue  map[int]bool
}

// loadCoverageStore reads the stored page counts and runs of all documents
// with a handful of queries, whatever the number of documents.
func loadCoverageStore(db *gorm.DB) (*coverageStore, error) {
	store := &coverageStore{pages: map[int]map[string]int{}, runs: map[int][]OCRRun{}, failures: map[int]string{}, requeue: map[int]bool{}}
	if db == nil {
		return store, nil
	}
	ocrDBMu.Lock()
	defer ocrDBMu.Unlock()

	var counts []struct {
		DocumentID int
		JobID      string
		Pages      int
	}
	// Rows of a run count when their status says the page is stored; rows of
	// no run are the legacy rows, which have no status.
	if err := db.Model(&OCRPageResult{}).
		Select("document_id, job_id, COUNT(*) AS pages").
		Where("job_id = '' OR job_id IS NULL OR status IN ?", storedPageStatuses).
		Group("document_id, job_id").
		Scan(&counts).Error; err != nil {
		return nil, err
	}
	for _, count := range counts {
		if store.pages[count.DocumentID] == nil {
			store.pages[count.DocumentID] = map[string]int{}
		}
		store.pages[count.DocumentID][count.JobID] += count.Pages
	}

	var runs []OCRRun
	if err := db.Omit("prompt_override").Order("started_at DESC, id DESC").Find(&runs).Error; err != nil {
		return nil, err
	}
	for _, run := range runs {
		store.runs[run.DocumentID] = append(store.runs[run.DocumentID], run)
	}

	if db.Migrator().HasTable(&DocumentFailure{}) {
		var failures []DocumentFailure
		if err := db.Where("kind = ?", failureKindOCR).Find(&failures).Error; err != nil {
			return nil, err
		}
		for _, failure := range failures {
			store.failures[failure.DocumentID] = failure.LastError
		}
	}
	if db.Migrator().HasTable(&OCRRequeue{}) {
		var requeues []OCRRequeue
		if err := db.Find(&requeues).Error; err != nil {
			return nil, err
		}
		for _, requeue := range requeues {
			store.requeue[requeue.DocumentID] = requeue.Classify
		}
	}
	return store, nil
}

// coverageFor works out the coverage of one document.
func (store *coverageStore) coverageFor(doc coverageDocument, tags coverageTags) coverageEntry {
	entry := coverageEntry{DocumentID: doc.ID, Title: doc.Title, PageCount: doc.PageCount}
	for _, tagID := range doc.Tags {
		switch {
		case tagID == 0:
		case tagID == tags.complete:
			entry.CompleteTag = true
		case tagID == tags.fail:
			entry.FailTag = true
		case tagID == tags.trigger:
			entry.Queued = true
		}
	}
	if classify, pending := store.requeue[doc.ID]; pending {
		entry.RequeueClassify = &classify
	}

	pages := store.pages[doc.ID]
	runs := store.runs[doc.ID]
	if len(runs) > 0 {
		startedAt := runs[0].StartedAt
		entry.LastRunAt = &startedAt
		entry.LastRunStatus = runs[0].Status
	}

	// The latest valid run: the newest run that has stored pages. Rows of no
	// run are not a run.
	var valid *OCRRun
	for i := range runs {
		if runs[i].JobID != "" && pages[runs[i].JobID] > 0 {
			valid = &runs[i]
			break
		}
	}

	runReason := func(run *OCRRun) string {
		switch {
		case run.IncompleteReason != "":
			return run.IncompleteReason
		case run.Error != "":
			return run.Error
		}
		return ""
	}

	switch {
	case valid != nil:
		entry.StoredPages = pages[valid.JobID]
		if valid.ProcessMode == "whole_pdf" && valid.Complete {
			// One stored result covers the whole document in this mode.
			entry.StoredPages = valid.TotalPages
		}
		target := valid.TotalPages
		if doc.PageCount != nil {
			target = *doc.PageCount
		}
		switch {
		case valid.Complete && entry.StoredPages >= target:
			entry.Status = coverageComplete
		case entry.FailTag:
			entry.Status = coverageFailed
			entry.Reason = runReason(valid)
		default:
			entry.Status = coverageIncomplete
			entry.Reason = runReason(valid)
			if entry.Reason == "" && valid.Complete {
				entry.Reason = fmt.Sprintf("the run stored %d pages, paperless-ngx reports %d", entry.StoredPages, target)
			}
		}
	case entry.FailTag, len(runs) > 0 && (runs[0].Status == "failed" || runs[0].Status == "interrupted"):
		entry.Status = coverageFailed
		if len(runs) > 0 {
			entry.Reason = runReason(&runs[0])
		}
		entry.StoredPages = pages[""]
	case pages[""] > 0:
		entry.Status = coverageLegacy
		entry.StoredPages = pages[""]
	default:
		entry.Status = coverageNever
	}
	if entry.Reason == "" && entry.Status == coverageFailed {
		entry.Reason = store.failures[doc.ID]
	}
	if doc.PageCount != nil && entry.StoredPages < *doc.PageCount {
		entry.PagesMissing = true
	}
	return entry
}

// ocrCoverageHandler handles GET /api/ocr/coverage: for every document in
// paperless-ngx, how many of its pages have a stored transcription.
func (app *App) ocrCoverageHandler(c *gin.Context) {
	lister, ok := app.Client.(coverageLister)
	if !ok {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "The paperless-ngx client cannot list documents for the coverage check"})
		return
	}
	ctx := c.Request.Context()
	documents, err := lister.ListDocumentsForCoverage(ctx)
	if err != nil {
		log.Errorf("Coverage check: %v", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "Failed to list the documents in paperless-ngx"})
		return
	}
	allTags, err := app.Client.GetAllTags(ctx)
	if err != nil {
		log.Errorf("Coverage check: fetching tags: %v", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "Failed to fetch the tags from paperless-ngx"})
		return
	}
	store, err := loadCoverageStore(app.Database)
	if err != nil {
		log.Errorf("Coverage check: reading stored pages: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the stored OCR pages"})
		return
	}

	tags := lookupCoverageTags(allTags)
	entries := make([]coverageEntry, 0, len(documents))
	summary := map[string]int{coverageComplete: 0, coverageIncomplete: 0, coverageNever: 0, coverageLegacy: 0, coverageFailed: 0}
	pagesMissing := 0
	for _, doc := range documents {
		entry := store.coverageFor(doc, tags)
		summary[entry.Status]++
		if entry.PagesMissing {
			pagesMissing++
		}
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].DocumentID < entries[j].DocumentID })

	c.JSON(http.StatusOK, gin.H{
		"documents":        entries,
		"total":            len(entries),
		"summary":          summary,
		"pages_missing":    pagesMissing,
		"ocr_complete_tag": pdfOCRCompleteTag,
		"auto_tag":         autoOcrTag,
		"fail_tag":         failTag,
		"classify_default": autoOcrThenClassify,
	})
}

// maxRetranscribeDocuments bounds one re-transcription request.
const maxRetranscribeDocuments = 1000

type retranscribeRequest struct {
	DocumentIDs []int `json:"document_ids"`
	// Classify decides whether metadata (title, tags, correspondent, ...) is
	// generated again after the transcription, for these documents only and
	// whatever AUTO_OCR_THEN_CLASSIFY says.
	Classify *bool `json:"classify"`
}

type retranscribeResult struct {
	DocumentID int    `json:"document_id"`
	Queued     bool   `json:"queued"`
	Error      string `json:"error,omitempty"`
}

// queueRetranscription puts one document back into the auto-OCR queue.
//
// The queue is the OCR trigger tag in paperless-ngx, as for any other
// document, so the request survives a restart of paperless-gpt and is worked
// off by the same loop with the same failure rules. Two things a tag cannot
// say are handled here: the OCR-complete tag (and a fail tag) come off, since
// the loop skips a document that carries the complete tag; and whether
// metadata is generated afterwards is stored in the local database, where the
// loop looks it up when it reaches the document.
func (app *App) queueRetranscription(ctx context.Context, documentID int, classify bool) error {
	document, err := app.Client.GetDocument(ctx, documentID)
	if err != nil {
		return fmt.Errorf("fetching the document: %w", err)
	}

	if app.Database != nil {
		ocrDBMu.Lock()
		err = app.Database.Save(&OCRRequeue{DocumentID: documentID, Classify: classify, RequestedAt: time.Now()}).Error
		ocrDBMu.Unlock()
		if err != nil {
			return fmt.Errorf("storing the request: %w", err)
		}
	}
	// A fresh request starts with a fresh failure count.
	app.resetDocumentFailures(failureKindOCR, documentID)

	var removeTags []string
	for _, tag := range []string{app.pdfOCRCompleteTag, pdfOCRCompleteTag, failTag} {
		if tag != "" && !containsTagCaseInsensitive(removeTags, tag) && !strings.EqualFold(tag, autoOcrTag) {
			removeTags = append(removeTags, tag)
		}
	}
	suggestion := DocumentSuggestion{
		ID:               documentID,
		OriginalDocument: document,
		RemoveTags:       removeTags,
		AddTags:          []string{autoOcrTag},
	}
	if err := app.Client.UpdateDocuments(ctx, []DocumentSuggestion{suggestion}, app.Database, false); err != nil {
		// Without the trigger tag nothing would ever serve the request.
		deleteOCRRequeue(app.Database, documentID)
		return fmt.Errorf("updating the tags: %w", err)
	}
	return nil
}

// retranscribeHandler handles POST /api/ocr/retranscribe.
func (app *App) retranscribeHandler(c *gin.Context) {
	var req retranscribeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("Invalid request payload: %v", err)})
		return
	}
	if len(req.DocumentIDs) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "document_ids must name at least one document"})
		return
	}
	if len(req.DocumentIDs) > maxRetranscribeDocuments {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("at most %d documents per request", maxRetranscribeDocuments)})
		return
	}
	if req.Classify == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "classify must be true (generate metadata again afterwards) or false (text only)"})
		return
	}
	if !app.isOcrEnabled() {
		c.JSON(http.StatusBadRequest, gin.H{"error": "OCR is not enabled: no OCR provider is configured"})
		return
	}
	if autoOcrTag == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "No OCR trigger tag (AUTO_OCR_TAG) is configured"})
		return
	}

	seen := map[int]bool{}
	results := make([]retranscribeResult, 0, len(req.DocumentIDs))
	queued := 0
	for _, documentID := range req.DocumentIDs {
		if documentID <= 0 || seen[documentID] {
			continue
		}
		seen[documentID] = true
		result := retranscribeResult{DocumentID: documentID}
		if err := app.queueRetranscription(c.Request.Context(), documentID, *req.Classify); err != nil {
			log.Errorf("Re-transcription of document %d could not be queued: %v", documentID, err)
			result.Error = err.Error()
		} else {
			result.Queued = true
			queued++
		}
		results = append(results, result)
	}

	status := http.StatusOK
	if queued == 0 {
		status = http.StatusBadGateway
	} else if queued < len(results) {
		status = http.StatusMultiStatus
	}
	c.JSON(status, gin.H{"queued": queued, "classify": *req.Classify, "results": results})
}
