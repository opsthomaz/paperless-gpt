package main

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ModificationHistory is the GORM model for the modification_history table. Each
// row is an audit-log entry recording a single field change applied to a paperless
// document, retaining the previous and new values so the change can be reviewed and
// undone. Dates are stored as RFC3339 strings. The PreviousValue/NewValue columns
// are sized at 1 MiB (1048576) to hold large field values such as OCR content.
type ModificationHistory struct {
	ID            uint   `gorm:"primaryKey"`             // Auto-incrementing primary key
	DocumentID    uint   `gorm:"not null"`               // Foreign key to documents table (if applicable)
	DateChanged   string `gorm:"not null"`               // Date and time of modification
	ModField      string `gorm:"size:255;not null"`      // Field being modified
	PreviousValue string `gorm:"size:1048576"`           // Previous value of the field
	NewValue      string `gorm:"size:1048576"`           // New value of the field
	Undone        bool   `gorm:"not null;default:false"` // Whether the modification has been undone
	UndoneDate    string `gorm:"default:null"`           // Date and time of undoing the modification
}

// OCRPageResult is the GORM model for the per-page OCR cache. One row holds the
// OCR text for a single page of a document, keyed by (DocumentID, PageIndex). A
// composite unique index on those two columns guarantees one row per page (and
// also serves DocumentID-prefix lookups). GenerationInfo stores provider metadata
// as a JSON blob, and Text is sized at 1 MiB (1048576).
type OCRPageResult struct {
	ID             uint   `gorm:"primaryKey"`
	DocumentID     int    `gorm:"not null;uniqueIndex:idx_ocr_doc_page,priority:1"`
	PageIndex      int    `gorm:"not null;uniqueIndex:idx_ocr_doc_page,priority:2"`
	Text           string `gorm:"size:1048576"`
	OcrLimitHit    bool   // True when the page was reached after the OCR page limit cut processing short
	GenerationInfo string `gorm:"type:TEXT"` // Provider generation metadata, serialized as JSON
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// InitializeDB opens (creating it if necessary) the SQLite database at
// db/modification_history.db and auto-migrates the ModificationHistory and
// OCRPageResult schemas. Any failure is fatal: the process logs and exits, so the
// returned *gorm.DB is always usable.
func InitializeDB() *gorm.DB {
	// Ensure db directory exists
	dbDir := "db"
	if err := os.MkdirAll(dbDir, os.ModePerm); err != nil {
		log.Fatalf("Failed to create db directory: %v", err)
	}

	dbPath := filepath.Join(dbDir, "modification_history.db")

	// Connect to SQLite database
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}

	// Before adding the composite unique index on OCRPageResult, remove any
	// pre-existing duplicate (document_id, page_index) rows that the earlier
	// non-unique schema may have allowed; otherwise the unique-index migration
	// fails. The most recently written row (highest id) is kept.
	if db.Migrator().HasTable(&OCRPageResult{}) {
		if err := db.Exec(`DELETE FROM ocr_page_results WHERE id NOT IN ` +
			`(SELECT MAX(id) FROM ocr_page_results GROUP BY document_id, page_index)`).Error; err != nil {
			log.Warnf("Failed to deduplicate ocr_page_results before migration: %v", err)
		}
	}

	// Migrate the schema (create the tables if they don't exist)
	err = db.AutoMigrate(&ModificationHistory{}, &OCRPageResult{})
	if err != nil {
		log.Fatalf("Failed to migrate database schema: %v", err)
	}

	return db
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
func GetModification(db *gorm.DB, id uint) (*ModificationHistory, error) {
	var record ModificationHistory
	result := db.First(&record, id) // GORM's First method retrieves the first record matching the ID
	return &record, result.Error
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

// SetModificationUndone marks a modification record as undone and stamps the undo
// date with the current time (RFC3339), then persists the record.
func SetModificationUndone(db *gorm.DB, record *ModificationHistory) error {
	record.Undone = true
	record.UndoneDate = time.Now().Format(time.RFC3339)
	result := db.Save(&record) // GORM's Save method
	return result.Error
}

// SaveSingleOcrPageResult saves or updates the OCR result for a single page,
// storing GenerationInfo as JSON. It is a convenience wrapper that delegates to
// SaveSingleOcrPageResultWithContext with a background context.
func SaveSingleOcrPageResult(db *gorm.DB, docID int, pageIdx int, text string, ocrLimitHit bool, generationInfoJSON string) error {
	return SaveSingleOcrPageResultWithContext(context.Background(), db, docID, pageIdx, text, ocrLimitHit, generationInfoJSON)
}

// SaveSingleOcrPageResultWithContext upserts the OCR result for one page, keyed by
// the (document_id, page_index) unique index. It performs a single atomic insert-
// or-update (ON CONFLICT), so concurrent writers for the same page cannot create
// duplicate rows. The context is propagated to the underlying query.
func SaveSingleOcrPageResultWithContext(ctx context.Context, db *gorm.DB, docID int, pageIdx int, text string, ocrLimitHit bool, generationInfoJSON string) error {
	result := OCRPageResult{
		DocumentID:     docID,
		PageIndex:      pageIdx,
		Text:           text,
		OcrLimitHit:    ocrLimitHit,
		GenerationInfo: generationInfoJSON,
	}
	return db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "document_id"}, {Name: "page_index"}},
		DoUpdates: clause.AssignmentColumns([]string{"text", "ocr_limit_hit", "generation_info", "updated_at"}),
	}).Create(&result).Error
}

// GetOcrPageResults returns all cached OCR page results for a document, ordered by
// ascending page index. A document with no cached pages yields an empty slice and a
// nil error.
func GetOcrPageResults(db *gorm.DB, docID int) ([]OCRPageResult, error) {
	var results []OCRPageResult
	tx := db.Where("document_id = ?", docID).Order("page_index ASC").Find(&results)
	return results, tx.Error
}

// DeleteOcrPageResults removes every cached OCR page result for a document. It is
// used to clear stale pages before a fresh OCR run.
func DeleteOcrPageResults(db *gorm.DB, docID int) error {
	return db.Where("document_id = ?", docID).Delete(&OCRPageResult{}).Error
}
