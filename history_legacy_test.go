package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// TestLegacyHistoryUndoability reports, for a history database written by an
// earlier version, how many entries of each field can be undone and why the
// others cannot. It prints counts only, never a stored value.
//
// It runs only when LEGACY_HISTORY_DB names a copy of such a database.
// LEGACY_HISTORY_CATALOG may name a JSON file with the names paperless-ngx
// holds, {"tags": {"name": id}, "correspondents": [{"ID":1,"Name":"x"}],
// "document_types": [...]}; without it, entries that can only be read with
// those names are counted separately.
func TestLegacyHistoryUndoability(t *testing.T) {
	path := os.Getenv("LEGACY_HISTORY_DB")
	if path == "" {
		t.Skip("LEGACY_HISTORY_DB is not set")
	}
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	db, err := gorm.Open(sqlite.Open("file:"+path+"?mode=ro"), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer sqlDB.Close()

	cat := &historyCatalogs{}
	if catalogPath := os.Getenv("LEGACY_HISTORY_CATALOG"); catalogPath != "" {
		raw, err := os.ReadFile(catalogPath)
		require.NoError(t, err)
		var catalog struct {
			Tags           map[string]int `json:"tags"`
			Correspondents []NamedEntry   `json:"correspondents"`
			DocumentTypes  []NamedEntry   `json:"document_types"`
		}
		require.NoError(t, json.Unmarshal(raw, &catalog))
		cat = &historyCatalogs{
			tags: catalog.Tags, haveTags: true,
			correspondents: catalog.Correspondents, haveCorrespondents: true,
			documentTypes: catalog.DocumentTypes, haveDocumentTypes: true,
		}
	}

	var rows []ModificationHistory
	require.NoError(t, db.Order("id").Find(&rows).Error)

	quoted := regexp.MustCompile(`"[^"]*"`)
	type tally struct {
		total, undoable, undoableLatest int
		reasons                         map[string]int
	}
	byField := map[string]*tally{}
	// The last entry of each document and field: an earlier one is refused
	// when it is undone, because the document changed again after it.
	latest := map[string]uint{}
	for _, row := range rows {
		latest[fmt.Sprintf("%d/%s", row.DocumentID, canonicalHistoryField(row.ModField))] = row.ID
	}
	for _, row := range rows {
		field := canonicalHistoryField(row.ModField)
		entry := byField[field]
		if entry == nil {
			entry = &tally{reasons: map[string]int{}}
			byField[field] = entry
		}
		entry.total++
		_, reason := planUndo(row, nil, cat)
		if reason == "" {
			entry.undoable++
			if latest[fmt.Sprintf("%d/%s", row.DocumentID, field)] == row.ID {
				entry.undoableLatest++
			}
			continue
		}
		entry.reasons[quoted.ReplaceAllString(reason, `"…"`)]++
	}

	fields := make([]string, 0, len(byField))
	for field := range byField {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	fmt.Printf("legacy history: %d entries\n", len(rows))
	for _, field := range fields {
		entry := byField[field]
		fmt.Printf("  %-14s total %4d  undoable %4d  (of those, the last entry for their document: %d)\n", field, entry.total, entry.undoable, entry.undoableLatest)
		reasons := make([]string, 0, len(entry.reasons))
		for reason := range entry.reasons {
			reasons = append(reasons, reason)
		}
		sort.Strings(reasons)
		for _, reason := range reasons {
			fmt.Printf("      %4d  %s\n", entry.reasons[reason], reason)
		}
	}

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, sha256.Sum256(before), sha256.Sum256(after), "reading the entries must not change the database")
}
