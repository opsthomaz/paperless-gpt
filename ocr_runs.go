package main

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
)

// OCRRun is the persisted record of one OCR execution for one document.
// It survives restarts so the Activity view can answer "what did OCR do,
// when, with which options, and did it touch any originals?" — and so any
// run can be repeated with adjusted options.
type OCRRun struct {
	ID            uint   `gorm:"primaryKey" json:"id"`
	JobID         string `gorm:"index;size:64" json:"job_id"`
	DocumentID    int    `gorm:"index;not null" json:"document_id"`
	DocumentTitle string `gorm:"size:1024" json:"document_title"`
	Trigger       string `gorm:"size:16;not null" json:"trigger"` // "manual" | "auto"
	Status        string `gorm:"size:16;not null" json:"status"`  // "in_progress", "completed", "failed", "cancelled", "interrupted"

	// Run options (flattened for querying and re-running)
	LimitPages       int    `json:"limit_pages"`
	ProcessMode      string `gorm:"size:16" json:"process_mode"`
	UploadPDF        bool   `json:"upload_pdf"`
	UploadMode       string `gorm:"size:16" json:"upload_mode,omitempty"`
	ReplaceOriginal  bool   `json:"replace_original"`
	CopyMetadata     bool   `json:"copy_metadata"`
	PromptOverridden bool   `json:"prompt_overridden"`
	PromptOverride   string `gorm:"type:TEXT" json:"prompt_override,omitempty"`

	Provider string `gorm:"size:128" json:"provider"`

	PagesDone  int `json:"pages_done"`
	TotalPages int `json:"total_pages"`

	// What happened to the searchable PDF: "none", "attached", "versioned", "replaced",
	// "skipped" (e.g. page limit below document length), or "failed".
	PDFAction string `gorm:"size:16" json:"pdf_action"`
	PDFDetail string `gorm:"size:1024" json:"pdf_detail,omitempty"`

	Error string `gorm:"type:TEXT" json:"error,omitempty"`

	// Complete is the verdict of the completeness check (see ocrCompleteness):
	// every page of the document has a successfully stored result. Only a
	// complete run may be written back to paperless-ngx or earn the document
	// the OCR-complete tag. A run can finish ("completed") without being
	// complete: a page limit cut it, or failed pages were skipped.
	Complete         bool   `json:"complete"`
	IncompleteReason string `gorm:"size:2048" json:"incomplete_reason,omitempty"`
	// PagesStored counts the pages with a stored result, PagesReused how many
	// of them were taken over from an earlier, unfinished run.
	PagesStored int `json:"pages_stored"`
	PagesReused int `json:"pages_reused"`
	// Page numbers (1-based, comma-separated) by outcome, and the reason each
	// failed page failed. They never contain document text.
	FailedPages  string `gorm:"size:4096" json:"failed_pages,omitempty"`
	FailedDetail string `gorm:"type:TEXT" json:"failed_detail,omitempty"`
	BlankPages   string `gorm:"size:4096" json:"blank_pages,omitempty"`
	LowTextPages string `gorm:"size:4096" json:"low_text_pages,omitempty"`
	// Fingerprint identifies what the run transcribed and how: the file, the
	// provider and model, the prompt and the render settings. Pages are only
	// taken over between runs with the same fingerprint.
	Fingerprint  string `gorm:"index;size:64" json:"-"`
	FileChecksum string `gorm:"size:64" json:"-"`
	// Applied says the run's text was written to the document in paperless-ngx.
	Applied bool `json:"applied"`

	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	CreatedAt  time.Time  `json:"-"`
	UpdatedAt  time.Time  `json:"-"`
}

const (
	// Page texts are kept for this many most-recent runs per document so the
	// Playground can compare runs without the database growing unbounded.
	ocrRunsWithPagesPerDocument = 5
	// Hard cap on stored run records (small rows; pruned oldest-first).
	maxOCRRunRecords = 1000
)

// CreateOCRRun inserts the record for a starting run.
func CreateOCRRun(db *gorm.DB, run *OCRRun) error {
	run.Status = "in_progress"
	run.StartedAt = time.Now()
	return db.Create(run).Error
}

// FinishOCRRun marks a run as finished with its outcome.
func FinishOCRRun(db *gorm.DB, jobID string, status string, errorMsg string, pagesDone, totalPages int, pdfAction, pdfDetail string) error {
	now := time.Now()
	updates := map[string]interface{}{
		"status":      status,
		"error":       errorMsg,
		"pages_done":  pagesDone,
		"total_pages": totalPages,
		"finished_at": &now,
	}
	if pdfAction != "" {
		updates["pdf_action"] = pdfAction
		updates["pdf_detail"] = pdfDetail
	}
	return db.Model(&OCRRun{}).Where("job_id = ?", jobID).Updates(updates).Error
}

// MarkInterruptedOCRRuns flags runs that were in progress when the process
// died. Called once on startup.
func MarkInterruptedOCRRuns(db *gorm.DB) error {
	return db.Model(&OCRRun{}).Where("status = ?", "in_progress").
		Updates(map[string]interface{}{"status": "interrupted", "error": "paperless-gpt restarted while this run was in progress"}).Error
}

// ListOCRRuns returns runs newest-first, optionally filtered by document.
func ListOCRRuns(db *gorm.DB, documentID int, limit, offset int) ([]OCRRun, int64, error) {
	query := db.Model(&OCRRun{})
	if documentID > 0 {
		query = query.Where("document_id = ?", documentID)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var runs []OCRRun
	err := query.Order("started_at DESC").Limit(limit).Offset(offset).Find(&runs).Error
	return runs, total, err
}

// GetOCRRunByJobID returns a single run.
func GetOCRRunByJobID(db *gorm.DB, jobID string) (*OCRRun, error) {
	var run OCRRun
	err := db.Where("job_id = ?", jobID).First(&run).Error
	if err != nil {
		return nil, err
	}
	return &run, nil
}

// PruneOCRRuns keeps page texts for the newest runs of a document and caps
// the total number of run records. Best-effort; errors are returned for
// logging but never abort a run.
func PruneOCRRuns(db *gorm.DB, documentID int) error {
	// Collect the job IDs of the runs whose page texts we keep.
	var keepJobIDs []string
	if err := db.Model(&OCRRun{}).
		Where("document_id = ? AND job_id <> ''", documentID).
		Order("started_at DESC").
		Limit(ocrRunsWithPagesPerDocument).
		Pluck("job_id", &keepJobIDs).Error; err != nil {
		return err
	}
	// Delete page results of this document that belong to older runs.
	// Legacy rows (job_id = '') are also dropped once newer runs exist.
	if len(keepJobIDs) > 0 {
		if err := db.Where("document_id = ? AND job_id NOT IN ?", documentID, keepJobIDs).
			Delete(&OCRPageResult{}).Error; err != nil {
			return err
		}
	}
	// Cap total run records, oldest first.
	var total int64
	if err := db.Model(&OCRRun{}).Count(&total).Error; err != nil {
		return err
	}
	if total > maxOCRRunRecords {
		type oldestRun struct {
			ID    uint
			JobID string
		}
		var oldest []oldestRun
		if err := db.Model(&OCRRun{}).Order("started_at ASC").
			Limit(int(total - maxOCRRunRecords)).
			Find(&oldest).Error; err != nil {
			return err
		}
		if len(oldest) > 0 {
			ids := make([]uint, 0, len(oldest))
			jobIDs := make([]string, 0, len(oldest))
			for _, r := range oldest {
				ids = append(ids, r.ID)
				if r.JobID != "" {
					jobIDs = append(jobIDs, r.JobID)
				}
			}
			// Delete the runs' page results first so they are never orphaned
			// (left behind with no matching OCRRun) by the record cap.
			if len(jobIDs) > 0 {
				if err := db.Where("job_id IN ?", jobIDs).Delete(&OCRPageResult{}).Error; err != nil {
					return err
				}
			}
			if err := db.Where("id IN ?", ids).Delete(&OCRRun{}).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// LatestOCRRunJobID returns the job id of the newest run of a document that
// has stored page results, or "" if none exist.
func LatestOCRRunJobID(db *gorm.DB, documentID int) string {
	var jobID string
	db.Model(&OCRPageResult{}).
		Where("document_id = ?", documentID).
		Order("updated_at DESC").
		Limit(1).
		Pluck("job_id", &jobID)
	return jobID
}

// ocrRunOutcome is what a run found out about its pages, recorded on the run
// so the result of the completeness check is stored and can be shown.
type ocrRunOutcome struct {
	Complete         bool
	IncompleteReason string
	TotalPages       int
	PagesStored      int
	PagesReused      int
	FailedPages      []int // 0-based
	FailedDetail     []string
	BlankPages       []int // 0-based
	LowTextPages     []int // 0-based
}

// recordOCRRunStart stores what identifies the run's input as soon as it is
// known, so an interrupted run can still be matched by a later one.
func recordOCRRunStart(db *gorm.DB, jobID string, totalPages int, fingerprint, fileChecksum string) error {
	if db == nil || jobID == "" {
		return nil
	}
	ocrDBMu.Lock()
	defer ocrDBMu.Unlock()
	return db.Model(&OCRRun{}).Where("job_id = ?", jobID).Updates(map[string]interface{}{
		"total_pages":   totalPages,
		"fingerprint":   fingerprint,
		"file_checksum": fileChecksum,
	}).Error
}

// recordOCRRunOutcome stores the page outcome of a run. It is written by the
// OCR pipeline itself, whichever caller started the run and however the run
// ends, so every path leaves the same record.
func recordOCRRunOutcome(db *gorm.DB, jobID string, outcome ocrRunOutcome) error {
	if db == nil || jobID == "" {
		return nil
	}
	ocrDBMu.Lock()
	defer ocrDBMu.Unlock()
	return db.Model(&OCRRun{}).Where("job_id = ?", jobID).Updates(map[string]interface{}{
		"complete":          outcome.Complete,
		"incomplete_reason": outcome.IncompleteReason,
		"total_pages":       outcome.TotalPages,
		"pages_stored":      outcome.PagesStored,
		"pages_reused":      outcome.PagesReused,
		"failed_pages":      pageNumberList(outcome.FailedPages),
		"failed_detail":     strings.Join(outcome.FailedDetail, "\n"),
		"blank_pages":       pageNumberList(outcome.BlankPages),
		"low_text_pages":    pageNumberList(outcome.LowTextPages),
	}).Error
}

// markOCRRunApplied records that the run's text reached paperless-ngx.
func markOCRRunApplied(db *gorm.DB, jobID string) {
	if db == nil || jobID == "" {
		return
	}
	ocrDBMu.Lock()
	defer ocrDBMu.Unlock()
	if err := db.Model(&OCRRun{}).Where("job_id = ?", jobID).Update("applied", true).Error; err != nil {
		log.Warnf("Failed to mark OCR run %s as applied: %v", jobID, err)
	}
}

// pageNumberList formats 0-based page indexes as 1-based numbers: "3,7".
func pageNumberList(indexes []int) string {
	if len(indexes) == 0 {
		return ""
	}
	sorted := append([]int(nil), indexes...)
	sort.Ints(sorted)
	parts := make([]string, len(sorted))
	for i, index := range sorted {
		parts[i] = strconv.Itoa(index + 1)
	}
	return strings.Join(parts, ",")
}

// reusableOCRPages returns the stored pages of earlier runs that a new run of
// the same document may take over instead of transcribing them again, by
// page index.
//
// Only pages of runs with the same fingerprint qualify: same file, provider,
// model, prompt and render settings. Rows of no run (job id "", written by an
// earlier version) never do. The source run must be unfinished business: a
// run that did not get every page, or, for the automatic queues, a complete
// run whose text never reached paperless-ngx. A run that was completed and
// applied is not a source, so asking for a document again transcribes it
// again.
func reusableOCRPages(db *gorm.DB, documentID int, fingerprint, currentJobID string, automatic bool) (map[int]OCRPageResult, error) {
	pages := map[int]OCRPageResult{}
	if db == nil || fingerprint == "" || currentJobID == "" {
		return pages, nil
	}
	ocrDBMu.Lock()
	defer ocrDBMu.Unlock()
	query := db.Table("ocr_page_results AS p").
		Select("p.*").
		Joins("JOIN ocr_runs AS r ON r.job_id = p.job_id AND r.document_id = p.document_id").
		Where("p.document_id = ? AND p.job_id <> '' AND p.job_id <> ?", documentID, currentJobID).
		Where("r.fingerprint = ?", fingerprint).
		Where("p.status IN ?", storedPageStatuses)
	if automatic {
		query = query.Where("r.complete = ? OR (r.applied = ? AND r.`trigger` <> ?)", false, false, "manual")
	} else {
		query = query.Where("r.complete = ?", false)
	}
	var rows []OCRPageResult
	// Oldest first, so the newest result of a page wins below.
	if err := query.Order("p.updated_at ASC, p.id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		pages[row.PageIndex] = row
	}
	return pages, nil
}

// copyOCRPagesToRun stores pages taken over from earlier runs under the new
// run, so every run holds all of its pages and outlives the pruning of the
// runs it took them from.
func copyOCRPagesToRun(ctx context.Context, db *gorm.DB, pages map[int]OCRPageResult, jobID string) error {
	if db == nil || len(pages) == 0 {
		return nil
	}
	ocrDBMu.Lock()
	defer ocrDBMu.Unlock()
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, page := range pages {
			source := page.JobID
			if page.ReusedFrom != "" {
				source = page.ReusedFrom
			}
			if err := saveOCRPageLocked(ctx, tx, OCRPageResult{
				DocumentID:     page.DocumentID,
				JobID:          jobID,
				PageIndex:      page.PageIndex,
				Text:           page.Text,
				OcrLimitHit:    page.OcrLimitHit,
				GenerationInfo: page.GenerationInfo,
				Status:         page.Status,
				ReusedFrom:     source,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}
