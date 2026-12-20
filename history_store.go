package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"gorm.io/gorm"
)

// ModificationDetail holds the structured previous and new value of one
// modification_history entry. The entry itself keeps the values as text a
// person can read; this table keeps them in a form an undo can apply and
// compare without parsing that text: ids next to names, and for content a
// checksum instead of a second copy of the text.
//
// Entries written before this table existed have no detail row. They are
// never rewritten; undoPlanFor reads what their text allows.
type ModificationDetail struct {
	ModificationID uint   `gorm:"primaryKey;autoIncrement:false"`
	PreviousData   string `gorm:"type:TEXT"` // JSON, see the history* types below
	NewData        string `gorm:"type:TEXT"`
}

// History field names as stored in ModificationHistory.ModField.
const (
	historyFieldTitle        = "title"
	historyFieldContent      = "content"
	historyFieldTags         = "tags"
	historyFieldCorrespond   = "correspondent"
	historyFieldDocumentType = "document_type"
	historyFieldCreatedDate  = "created_date"
	historyFieldCustomFields = "custom_fields"
	historyFieldSummary      = "summary"
)

// historyText is the structured value of a title or a created date.
type historyText struct {
	Text string `json:"text"`
}

// historyContent describes a document text. The text itself is in the
// history entry, in full.
type historyContent struct {
	SHA256 string `json:"sha256"`
	Length int    `json:"length"`
}

// historyRef is a correspondent or a document type. A nil ID means the
// document had none.
type historyRef struct {
	ID   *int   `json:"id"`
	Name string `json:"name"`
}

type historyTag struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type historyTags struct {
	Tags []historyTag `json:"tags"`
}

type historyCustomFields struct {
	Fields []CustomFieldResponse `json:"custom_fields"`
}

func mustHistoryJSON(v interface{}) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// normalizeHistoryContent is how document text is compared: paperless-ngx
// trims surrounding whitespace when it stores content.
func normalizeHistoryContent(text string) string {
	return strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
}

func historyContentOf(text string) historyContent {
	normalized := normalizeHistoryContent(text)
	sum := sha256.Sum256([]byte(normalized))
	return historyContent{SHA256: hex.EncodeToString(sum[:]), Length: len(text)}
}

func historyTagsOf(ids []int, idToName map[int]string) historyTags {
	tags := make([]historyTag, 0, len(ids))
	for _, id := range ids {
		tags = append(tags, historyTag{ID: id, Name: idToName[id]})
	}
	return historyTags{Tags: tags}
}

// migrateHistoryStore creates the tables of this file. It is called from
// InitializeDB.
func migrateHistoryStore(db *gorm.DB) error {
	return db.AutoMigrate(&ModificationDetail{})
}

// historyStoreReady remembers the databases whose detail table exists.
var historyStoreReady sync.Map

// ensureHistoryStore creates the detail table in a database that was opened
// without InitializeDB.
func ensureHistoryStore(db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	if _, ready := historyStoreReady.Load(sqlDB); ready {
		return nil
	}
	if !db.Migrator().HasTable(&ModificationDetail{}) {
		if err := migrateHistoryStore(db); err != nil {
			return err
		}
	}
	historyStoreReady.Store(sqlDB, true)
	return nil
}

// insertModificationWithDetail stores a history entry and, when previousData
// and newData are given, its structured values, in one transaction.
func insertModificationWithDetail(db *gorm.DB, record *ModificationHistory, previousData, newData interface{}) error {
	if db == nil {
		return errors.New("modification history database is required")
	}
	if err := ensureHistoryStore(db); err != nil {
		return err
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := InsertModification(tx, record); err != nil {
			return err
		}
		if previousData == nil && newData == nil {
			return nil
		}
		detail := ModificationDetail{ModificationID: record.ID}
		if previousData != nil {
			detail.PreviousData = mustHistoryJSON(previousData)
		}
		if newData != nil {
			detail.NewData = mustHistoryJSON(newData)
		}
		return tx.Create(&detail).Error
	})
}

// getModificationDetail returns the structured values of an entry, or nil
// for an entry that has none.
func getModificationDetail(db *gorm.DB, modificationID uint) (*ModificationDetail, error) {
	if !db.Migrator().HasTable(&ModificationDetail{}) {
		return nil, nil
	}
	var detail ModificationDetail
	err := db.Where("modification_id = ?", modificationID).First(&detail).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &detail, nil
}

// historyListValueLimit is how much of a value the history list returns.
// Document texts run to megabytes; the list shows the start of each and the
// full value is read per entry.
const historyListValueLimit = 2000

// ModificationListItem is one entry of the history list: the entry with its
// values shortened, and whether it can be undone.
type ModificationListItem struct {
	ID                uint
	DocumentID        int
	DateChanged       string
	ModField          string
	PreviousValue     string
	NewValue          string
	PreviousLength    int
	NewLength         int
	PreviousTruncated bool
	NewTruncated      bool
	RemoteID          *int
	Undone            bool
	UndoneDate        string
	Undoable          bool
	UndoBlockedReason string
}

// listModifications returns one page of the history, newest first, without
// loading whole document texts: each value is cut in the database.
func listModifications(db *gorm.DB, page, pageSize int) ([]ModificationListItem, int64, error) {
	var total int64
	if err := db.Model(&ModificationHistory{}).Count(&total).Error; err != nil {
		return nil, 0, err
	}

	type row struct {
		ID             uint
		DocumentID     int
		DateChanged    string
		ModField       string
		PreviousValue  string
		NewValue       string
		PreviousLength int
		NewLength      int
		RemoteID       *int
		Undone         bool
		UndoneDate     *string
	}
	var rows []row
	// Only free text is cut (the other fields are short and are needed whole
	// to tell whether the entry can be undone). substr and length count
	// characters, so a cut never splits one.
	err := db.Model(&ModificationHistory{}).
		Select("id, document_id, date_changed, mod_field, "+
			"CASE WHEN mod_field IN ('content', 'summary') THEN substr(previous_value, 1, ?) ELSE previous_value END AS previous_value, "+
			"CASE WHEN mod_field IN ('content', 'summary') THEN substr(new_value, 1, ?) ELSE new_value END AS new_value, "+
			"length(previous_value) AS previous_length, length(new_value) AS new_length, "+
			"remote_id, undone, undone_date", historyListValueLimit, historyListValueLimit).
		Order("date_changed DESC, id DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Scan(&rows).Error
	if err != nil {
		return nil, 0, err
	}

	items := make([]ModificationListItem, 0, len(rows))
	for _, r := range rows {
		item := ModificationListItem{
			ID:                r.ID,
			DocumentID:        r.DocumentID,
			DateChanged:       r.DateChanged,
			ModField:          r.ModField,
			PreviousValue:     r.PreviousValue,
			NewValue:          r.NewValue,
			PreviousLength:    r.PreviousLength,
			NewLength:         r.NewLength,
			PreviousTruncated: r.PreviousLength > len([]rune(r.PreviousValue)),
			NewTruncated:      r.NewLength > len([]rune(r.NewValue)),
			RemoteID:          r.RemoteID,
			Undone:            r.Undone,
		}
		if r.UndoneDate != nil {
			item.UndoneDate = *r.UndoneDate
		}
		items = append(items, item)
	}
	return items, total, nil
}
