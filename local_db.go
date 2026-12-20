package main

import (
	"context"
	"errors"
	stdlog "log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// ModificationHistory represents the schema of the modification_history table
type ModificationHistory struct {
	ID            uint   `gorm:"primaryKey"`             // Auto-incrementing primary key
	DocumentID    int    `gorm:"not null"`               // Paperless document ID
	DateChanged   string `gorm:"not null"`               // Date and time of modification
	ModField      string `gorm:"size:255;not null"`      // Field being modified
	PreviousValue string `gorm:"size:1048576"`           // Previous value of the field
	NewValue      string `gorm:"size:1048576"`           // New value of the field
	RemoteID      *int   `gorm:"default:null"`           // Related Paperless object, e.g. a note created for a summary
	Undone        bool   `gorm:"not null;default:false"` // Whether the modification has been undone
	UndoneDate    string `gorm:"default:null"`           // Date and time of undoing the modification
}

type OCRPageResult struct {
	ID             uint   `gorm:"primaryKey"`
	DocumentID     int    `gorm:"index;not null"`
	JobID          string `gorm:"index;size:64"` // OCR run this page belongs to ("" on pre-run legacy rows)
	PageIndex      int    `gorm:"not null"`
	Text           string `gorm:"size:1048576"`
	OcrLimitHit    bool
	GenerationInfo string `gorm:"type:TEXT"`
	// Status says how the page got its text (see the pageStatus constants).
	// It is empty on rows written before statuses existed, which therefore
	// never count as a stored page of a run.
	Status string `gorm:"size:16"`
	// ReusedFrom is the job id of the earlier run this row was copied from
	// when a run resumed; empty for a page the run transcribed itself.
	ReusedFrom string `gorm:"size:64"`
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// How a stored page got its text.
const (
	// pageStatusOK: transcribed by the OCR provider (or read from the page's
	// own text layer).
	pageStatusOK = "ok"
	// pageStatusBlank: the rendered page shows nothing; the model was not asked.
	pageStatusBlank = "blank"
	// pageStatusLowText: the page is not blank, but two attempts returned
	// fewer than ocr.MinPageTextChars letters and digits. The text is stored
	// as it is and the page is flagged.
	pageStatusLowText = "low_text"
	// pageStatusManual: a person edited the text in the UI.
	pageStatusManual = "manual"
	// pageStatusReview: output of a single-page re-OCR that the page rules
	// rejected. It is shown for review and does not count as stored until a
	// person edits it.
	pageStatusReview = "review"
)

// storedPageStatuses are the statuses of a page that counts as successfully
// stored for the completeness check.
var storedPageStatuses = []string{pageStatusOK, pageStatusBlank, pageStatusLowText, pageStatusManual}

// DocumentFailure counts the consecutive failed attempts to process a
// document in one background queue. It is persisted so that a restart does
// not hand a failing document a fresh round of (paid) attempts.
type DocumentFailure struct {
	ID         uint   `gorm:"primaryKey"`
	DocumentID int    `gorm:"uniqueIndex:idx_document_failure;not null"`
	Kind       string `gorm:"uniqueIndex:idx_document_failure;size:16;not null"` // failureKindOCR or failureKindSuggestion
	Count      int    `gorm:"not null"`
	// FileChecksum identifies the file the failures were counted for. A
	// different file starts a new count.
	FileChecksum string `gorm:"size:64"`
	LastError    string `gorm:"type:TEXT"`
	UpdatedAt    time.Time
}

// OCRRequeue is a pending request to transcribe a document again. The request
// itself travels as the OCR trigger tag on the document in paperless-ngx; this
// row adds what a tag cannot carry: whether metadata is generated afterwards.
// It is deleted when the document has been written back.
type OCRRequeue struct {
	DocumentID  int  `gorm:"primaryKey;autoIncrement:false"`
	Classify    bool `gorm:"not null"`
	RequestedAt time.Time
}

// InitializeDB initializes the SQLite database and migrates the schema
func InitializeDB() *gorm.DB {
	// Ensure db directory exists
	dbDir := "db"
	if err := os.MkdirAll(dbDir, 0750); err != nil {
		log.Fatalf("Failed to create db directory: %v", err)
	}

	dbPath := filepath.Join(dbDir, "modification_history.db")

	// Connect to SQLite database
	// Pages of one document are stored by several goroutines, and manual and
	// automatic runs overlap: wait for a competing writer instead of failing
	// with "database is locked".
	db, err := gorm.Open(sqlite.Open(dbPath+"?_busy_timeout=10000"), &gorm.Config{
		Logger: gormlogger.New(stdlog.New(os.Stdout, "", stdlog.LstdFlags), gormlogger.Config{
			SlowThreshold:             time.Second,
			LogLevel:                  gormlogger.Silent,
			IgnoreRecordNotFoundError: true,
			Colorful:                  false,
		}),
	})
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}

	// Migrate the schema (create the tables if they don't exist)
	err = db.AutoMigrate(&ModificationHistory{}, &OCRPageResult{}, &OCRRun{}, &PendingReview{}, &DocumentFailure{}, &OCRRequeue{})
	if err != nil {
		log.Fatalf("Failed to migrate database schema: %v", err)
	}
	if err := migrateLegacyOCRPageResults(db); err != nil {
		log.Fatalf("Failed to migrate stored OCR page results: %v", err)
	}
	if err := migrateHistoryStore(db); err != nil {
		log.Fatalf("Failed to migrate the modification history details: %v", err)
	}

	return db
}

// legacyOCRPageUniqueIndex is the unique index on (document_id, page_index)
// that an earlier schema of ocr_page_results had, when a document kept exactly
// one row per page.
const legacyOCRPageUniqueIndex = "idx_ocr_doc_page"

// migrateLegacyOCRPageResults adapts page results written before OCR runs
// were stored separately. It runs after AutoMigrate on every start and
// changes nothing once a database is migrated.
//
// Page results are now kept per run (document, job, page), so the same page
// of a document is stored once for every run. A database written by the
// earlier schema still carries its unique index on (document_id, page_index),
// which AutoMigrate leaves alone because the model no longer names it: with
// it in place, the second OCR run of any document fails on its first page.
//
// The job_id column AutoMigrate adds is NULL on the existing rows, while the
// queries address pre-run rows by an empty job_id. Left NULL, the rows would
// stay in the table but never be found again.
func migrateLegacyOCRPageResults(db *gorm.DB) error {
	if db.Migrator().HasIndex(&OCRPageResult{}, legacyOCRPageUniqueIndex) {
		if err := db.Migrator().DropIndex(&OCRPageResult{}, legacyOCRPageUniqueIndex); err != nil {
			return err
		}
		log.Infof("Dropped the index %s: OCR page results are now stored per run", legacyOCRPageUniqueIndex)
	}

	// UpdateColumn leaves updated_at alone: the rows keep the time they were
	// written, which also decides which run of a document is the latest.
	result := db.Model(&OCRPageResult{}).Where("job_id IS NULL").UpdateColumn("job_id", "")
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected > 0 {
		log.Infof("Marked %d stored OCR page results as belonging to no run", result.RowsAffected)
	}
	return nil
}

// InsertModification inserts a new modification record into the database
func InsertModification(db *gorm.DB, record *ModificationHistory) error {
	log.Debugf("Passed modification record: %+v", record)
	record.DateChanged = time.Now().Format(time.RFC3339) // Set the DateChanged field to the current time
	log.Debugf("Inserting modification record: %+v", record)
	result := db.Create(&record) // GORM's Create method
	log.Debugf("Insertion result: %+v", result)
	return result.Error
}

// GetModification retrieves a modification record by its ID
func GetModification(db *gorm.DB, id int) (*ModificationHistory, error) {
	var record ModificationHistory
	result := db.First(&record, id) // GORM's First method retrieves the first record matching the ID
	return &record, result.Error
}

// GetAllModifications retrieves all modification records from the database (deprecated - use GetPaginatedModifications instead)
func GetAllModifications(db *gorm.DB) ([]ModificationHistory, error) {
	var records []ModificationHistory
	result := db.Order("date_changed DESC").Find(&records)
	return records, result.Error
}

// GetPaginatedModifications retrieves a page of modification records with total count
func GetPaginatedModifications(db *gorm.DB, page int, pageSize int) ([]ModificationHistory, int64, error) {
	var records []ModificationHistory
	var total int64

	// Get total count
	if err := db.Model(&ModificationHistory{}).Count(&total).Error; err != nil {
		return nil, 0, err
	}

	// Calculate offset
	offset := (page - 1) * pageSize

	// Get paginated records
	result := db.Order("date_changed DESC").
		Offset(offset).
		Limit(pageSize).
		Find(&records)

	return records, total, result.Error
}

// UndoModification marks a modification record as undone and sets the undo date
func SetModificationUndone(db *gorm.DB, record *ModificationHistory) error {
	record.Undone = true
	record.UndoneDate = time.Now().Format(time.RFC3339)
	result := db.Save(&record) // GORM's Save method
	return result.Error
}

// SaveSingleOcrPageResult saves or updates the OCR result for a single page of
// one run, including GenerationInfo as JSON.
func SaveSingleOcrPageResult(db *gorm.DB, docID int, jobID string, pageIdx int, text string, ocrLimitHit bool, generationInfoJSON string) error {
	return SaveSingleOcrPageResultWithContext(context.Background(), db, docID, jobID, pageIdx, text, ocrLimitHit, generationInfoJSON)
}

// SaveSingleOcrPageResultWithContext persists a page without outliving its OCR request.
func SaveSingleOcrPageResultWithContext(ctx context.Context, db *gorm.DB, docID int, jobID string, pageIdx int, text string, ocrLimitHit bool, generationInfoJSON string) error {
	return saveOCRPage(ctx, db, OCRPageResult{
		DocumentID:     docID,
		JobID:          jobID,
		PageIndex:      pageIdx,
		Text:           text,
		OcrLimitHit:    ocrLimitHit,
		GenerationInfo: generationInfoJSON,
		Status:         pageStatusOK,
	})
}

// ocrDBMu serializes the OCR pipeline's own database access. SQLite has one
// writer at a time anyway; taking turns here keeps the pages that several
// goroutines finish at once from running into each other's locks.
var ocrDBMu sync.Mutex

// saveOCRPage inserts or replaces the row of one page of one run. A nil
// database stores nothing and is not an error (tests run without one).
func saveOCRPage(ctx context.Context, db *gorm.DB, page OCRPageResult) error {
	if db == nil {
		return nil
	}
	ocrDBMu.Lock()
	defer ocrDBMu.Unlock()
	return saveOCRPageLocked(ctx, db, page)
}

// saveOCRPageLocked is saveOCRPage for callers that hold ocrDBMu.
func saveOCRPageLocked(ctx context.Context, db *gorm.DB, page OCRPageResult) error {
	db = db.WithContext(ctx)
	var existing OCRPageResult
	tx := db.Where("document_id = ? AND job_id = ? AND page_index = ?", page.DocumentID, page.JobID, page.PageIndex).First(&existing)
	if tx.Error == nil {
		existing.Text = page.Text
		existing.OcrLimitHit = page.OcrLimitHit
		existing.GenerationInfo = page.GenerationInfo
		existing.Status = page.Status
		existing.ReusedFrom = page.ReusedFrom
		return db.Save(&existing).Error
	}
	if !errors.Is(tx.Error, gorm.ErrRecordNotFound) {
		log.Errorf("Unexpected DB error while saving an OCR page result: %v", tx.Error)
		return tx.Error
	}
	page.ID = 0
	return db.Create(&page).Error
}

// storedOCRPages returns the pages of one run that count as successfully
// stored, by page index. Rows of no run (job id "") never do: they were
// written by an earlier version, for a different run and prompt.
func storedOCRPages(db *gorm.DB, docID int, jobID string) (map[int]OCRPageResult, error) {
	pages := map[int]OCRPageResult{}
	if db == nil || jobID == "" {
		return pages, nil
	}
	ocrDBMu.Lock()
	defer ocrDBMu.Unlock()
	var rows []OCRPageResult
	if err := db.Where("document_id = ? AND job_id = ? AND status IN ?", docID, jobID, storedPageStatuses).
		Order("page_index ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		pages[row.PageIndex] = row
	}
	return pages, nil
}

// GetOcrPageResults returns the stored pages of one run. An empty jobID means
// "the latest run that has pages" (which also covers legacy rows).
func GetOcrPageResults(db *gorm.DB, docID int, jobID string) ([]OCRPageResult, error) {
	if jobID == "" {
		jobID = LatestOCRRunJobID(db, docID)
	}
	var results []OCRPageResult
	tx := db.Where("document_id = ? AND job_id = ?", docID, jobID).Order("page_index ASC").Find(&results)
	return results, tx.Error
}

func UpdateOcrPageResult(db *gorm.DB, docID int, jobID string, pageIdx int, text string, ocrLimitHit bool, generationInfoJSON string) error {
	return SaveSingleOcrPageResult(db, docID, jobID, pageIdx, text, ocrLimitHit, generationInfoJSON)
}
