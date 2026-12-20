package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// legacyDatabaseSchema is the database an earlier version wrote: no OCR runs,
// no job_id on page results, and one row per (document, page) enforced by a
// unique index.
var legacyDatabaseSchema = []string{
	"CREATE TABLE `modification_histories` (`id` integer PRIMARY KEY AUTOINCREMENT,`document_id` integer NOT NULL,`date_changed` text NOT NULL,`mod_field` text NOT NULL,`previous_value` text,`new_value` text,`undone` numeric NOT NULL DEFAULT false,`undone_date` text DEFAULT null)",
	"CREATE TABLE `ocr_page_results` (`id` integer PRIMARY KEY AUTOINCREMENT,`document_id` integer NOT NULL,`page_index` integer NOT NULL,`text` text,`ocr_limit_hit` numeric,`generation_info` TEXT,`created_at` datetime,`updated_at` datetime)",
	"CREATE INDEX `idx_ocr_page_results_document_id` ON `ocr_page_results`(`document_id`)",
	"CREATE UNIQUE INDEX `idx_ocr_doc_page` ON `ocr_page_results`(`document_id`,`page_index`)",
	"INSERT INTO `modification_histories` (`document_id`,`date_changed`,`mod_field`,`previous_value`,`new_value`) VALUES (7,'2026-06-01T10:00:00Z','title','scan.pdf','Invoice 42')",
	"INSERT INTO `modification_histories` (`document_id`,`date_changed`,`mod_field`,`previous_value`,`new_value`,`undone`,`undone_date`) VALUES (7,'2026-06-01T10:00:01Z','tags','[a]','[a b]',true,'2026-06-02T08:00:00Z')",
	"INSERT INTO `ocr_page_results` (`document_id`,`page_index`,`text`,`ocr_limit_hit`,`generation_info`,`created_at`,`updated_at`) VALUES (7,0,'page one',false,'{}','2026-06-01 10:00:00','2026-06-01 10:00:00')",
	"INSERT INTO `ocr_page_results` (`document_id`,`page_index`,`text`,`ocr_limit_hit`,`generation_info`,`created_at`,`updated_at`) VALUES (7,1,'page two',true,'{}','2026-06-01 10:00:05','2026-06-01 10:00:05')",
	"INSERT INTO `ocr_page_results` (`document_id`,`page_index`,`text`,`ocr_limit_hit`,`generation_info`,`created_at`,`updated_at`) VALUES (8,0,'other document',false,'{}','2026-06-01 11:00:00','2026-06-01 11:00:00')",
}

// writeLegacyDatabase creates db/modification_history.db in the working
// directory with the legacy schema and a few rows.
func writeLegacyDatabase(t *testing.T) {
	t.Helper()
	require.NoError(t, os.MkdirAll("db", 0750))
	db, err := gorm.Open(sqlite.Open(filepath.Join("db", "modification_history.db")), &gorm.Config{})
	require.NoError(t, err)
	for _, statement := range legacyDatabaseSchema {
		require.NoError(t, db.Exec(statement).Error)
	}
	closeTestDatabase(t, db)
}

func closeTestDatabase(t *testing.T, db *gorm.DB) {
	t.Helper()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())
}

func tableRowCount(t *testing.T, db *gorm.DB, table string) int64 {
	t.Helper()
	var count int64
	require.NoError(t, db.Table(table).Count(&count).Error)
	return count
}

// A database written by the earlier schema must open without a manual step,
// keep every row, and accept a second OCR run of a document already in it.
func TestInitializeDB_MigratesLegacyOCRPageResults(t *testing.T) {
	t.Chdir(t.TempDir())
	writeLegacyDatabase(t)

	db := InitializeDB()
	t.Cleanup(func() { closeTestDatabase(t, db) })

	assert.EqualValues(t, 2, tableRowCount(t, db, "modification_histories"))
	assert.EqualValues(t, 3, tableRowCount(t, db, "ocr_page_results"))
	assert.False(t, db.Migrator().HasIndex(&OCRPageResult{}, legacyOCRPageUniqueIndex), "the unique index on (document_id, page_index) must be gone")

	// The history rows are unchanged and readable.
	history, total, err := GetPaginatedModifications(db, 1, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 2, total)
	require.Len(t, history, 2)
	assert.Equal(t, "tags", history[0].ModField)
	assert.True(t, history[0].Undone)
	assert.Equal(t, "title", history[1].ModField)
	assert.Equal(t, "Invoice 42", history[1].NewValue)
	assert.Nil(t, history[1].RemoteID)

	// The stored pages are still found, as pages that belong to no run.
	pages, err := GetOcrPageResults(db, 7, "")
	require.NoError(t, err)
	require.Len(t, pages, 2)
	assert.Equal(t, "page one", pages[0].Text)
	assert.Equal(t, "", pages[0].JobID)
	assert.Equal(t, "page two", pages[1].Text)
	assert.True(t, pages[1].OcrLimitHit)
	// The migration does not touch the time the pages were written.
	assert.Equal(t, time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC), pages[0].UpdatedAt.UTC())
	assert.Equal(t, time.Date(2026, 6, 1, 10, 0, 5, 0, time.UTC), pages[1].UpdatedAt.UTC())
	assert.Equal(t, time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC), pages[0].CreatedAt.UTC())

	// A new run of the same document stores the same pages again.
	require.NoError(t, SaveSingleOcrPageResult(db, 7, "run-2", 0, "page one, second run", false, "{}"))
	require.NoError(t, SaveSingleOcrPageResult(db, 7, "run-2", 1, "page two, second run", false, "{}"))
	assert.EqualValues(t, 5, tableRowCount(t, db, "ocr_page_results"))

	secondRun, err := GetOcrPageResults(db, 7, "run-2")
	require.NoError(t, err)
	require.Len(t, secondRun, 2)
	assert.Equal(t, "page one, second run", secondRun[0].Text)

	// An empty job id now means the latest run.
	latest, err := GetOcrPageResults(db, 7, "")
	require.NoError(t, err)
	require.Len(t, latest, 2)
	assert.Equal(t, "run-2", latest[0].JobID)

	// The earlier pages are untouched.
	var earlier []OCRPageResult
	require.NoError(t, db.Where("document_id = ? AND job_id = ?", 7, "").Order("page_index ASC").Find(&earlier).Error)
	require.Len(t, earlier, 2)
	assert.Equal(t, "page one", earlier[0].Text)
	assert.Equal(t, "page two", earlier[1].Text)
}

// Starting again on a migrated database changes nothing.
func TestInitializeDB_LegacyMigrationIsIdempotent(t *testing.T) {
	t.Chdir(t.TempDir())
	writeLegacyDatabase(t)

	first := InitializeDB()
	require.NoError(t, SaveSingleOcrPageResult(first, 7, "run-2", 0, "second run", false, "{}"))
	closeTestDatabase(t, first)

	second := InitializeDB()
	t.Cleanup(func() { closeTestDatabase(t, second) })

	assert.EqualValues(t, 2, tableRowCount(t, second, "modification_histories"))
	assert.EqualValues(t, 4, tableRowCount(t, second, "ocr_page_results"))
	assert.False(t, second.Migrator().HasIndex(&OCRPageResult{}, legacyOCRPageUniqueIndex))

	pages, err := GetOcrPageResults(second, 7, "run-2")
	require.NoError(t, err)
	require.Len(t, pages, 1)
	assert.Equal(t, "run-2", pages[0].JobID, "a run's pages keep their job id")

	require.NoError(t, migrateLegacyOCRPageResults(second))
	assert.EqualValues(t, 4, tableRowCount(t, second, "ocr_page_results"))
}

// A fresh database needs no migration and must not fail on the missing index.
func TestInitializeDB_FreshDatabase(t *testing.T) {
	t.Chdir(t.TempDir())

	db := InitializeDB()
	t.Cleanup(func() { closeTestDatabase(t, db) })

	assert.False(t, db.Migrator().HasIndex(&OCRPageResult{}, legacyOCRPageUniqueIndex))
	require.NoError(t, SaveSingleOcrPageResult(db, 1, "run-1", 0, "text", false, "{}"))
	require.NoError(t, SaveSingleOcrPageResult(db, 1, "run-2", 0, "text", false, "{}"))
	assert.EqualValues(t, 2, tableRowCount(t, db, "ocr_page_results"))
}
