package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
)

// Undo restores the previous value of one history entry. It only does so
// when that value is known for certain and the document still holds the
// value the entry wrote; otherwise it refuses and says why.

// errUndoBlocked: the entry cannot be undone at all (its previous value was
// never recorded, or cannot be read without guessing).
type errUndoBlocked struct{ reason string }

func (e *errUndoBlocked) Error() string { return e.reason }

// errUndoConflict: the document changed again after the entry.
type errUndoConflict struct{ reason string }

func (e *errUndoConflict) Error() string { return e.reason }

// undoNeedsCatalogReason is the reason reported when an entry can only be
// read with the tags, correspondents or document types of paperless-ngx and
// those could not be fetched.
const undoNeedsCatalogReason = "paperless-ngx could not be reached to check this entry"

// historyCatalogs are the names paperless-ngx knows, as far as they were
// fetched.
type historyCatalogs struct {
	tags               map[string]int
	haveTags           bool
	correspondents     []NamedEntry
	haveCorrespondents bool
	documentTypes      []NamedEntry
	haveDocumentTypes  bool
}

// undoPlan is what undoing an entry means: the value to restore and the
// value the document must still hold for the undo to be safe.
type undoPlan struct {
	field string

	restoreText, expectText string
	restoreTags, expectTags []int
	// 0 = the document has none
	restoreRef, expectRef       int
	restoreFields, expectFields []CustomFieldResponse

	// Trigger tags that were on the document before and are left off, so the
	// undo does not send the document through processing again.
	skippedTriggerTags []string

	// Readable values for the history entry the undo itself writes.
	previousDisplay, newDisplay string
}

func canonicalHistoryField(field string) string {
	if field == "created" {
		return historyFieldCreatedDate
	}
	return field
}

// triggerTagNames returns the tags that start processing.
func triggerTagNames() []string {
	names := []string{manualTag, autoTag, autoOcrTag}
	for _, wf := range workflows.List() {
		names = append(names, wf.TriggerTag)
	}
	return slices.DeleteFunc(names, func(name string) bool { return name == "" })
}

func isTriggerTagName(name string) bool {
	return slices.ContainsFunc(triggerTagNames(), func(trigger string) bool { return strings.EqualFold(trigger, name) })
}

// segmentLegacyTags splits the tokens of a tag list stored as "[a b c]" into
// existing tag names. Names are joined by spaces in that format, so a name
// with a space in it is only recoverable by matching against the tags that
// exist. The result is used only when exactly one split exists.
func segmentLegacyTags(tokens []string, knownTags map[string]int) (ids []int, names []string, reason string) {
	n := len(tokens)
	// ways[i] is the number of ways to split tokens[i:], capped at 2.
	ways := make([]int, n+1)
	next := make([]int, n+1)
	ways[n] = 1
	for i := n - 1; i >= 0; i-- {
		for j := i + 1; j <= n; j++ {
			if ways[j] == 0 {
				continue
			}
			if _, _, ok := lookupTagID(knownTags, strings.Join(tokens[i:j], " ")); !ok {
				continue
			}
			if ways[i] == 0 {
				next[i] = j
			}
			ways[i] = min(2, ways[i]+ways[j])
		}
	}
	switch ways[0] {
	case 0:
		return nil, nil, "a tag of this entry no longer exists in paperless-ngx under the name it had"
	case 2:
		return nil, nil, "this entry was stored in an older format and its tag names can be read in more than one way"
	}
	for i := 0; i < n; i = next[i] {
		name, id, _ := lookupTagID(knownTags, strings.Join(tokens[i:next[i]], " "))
		ids = append(ids, id)
		names = append(names, name)
	}
	return ids, names, ""
}

// legacyTagTokens returns the tokens of a "[a b c]" value, or false when the
// value is not in that form.
func legacyTagTokens(value string) ([]string, bool) {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "[") || !strings.HasSuffix(value, "]") {
		return nil, false
	}
	return strings.Fields(value[1 : len(value)-1]), true
}

// tagIDsFromHistoryText reads a tag list stored without structured values:
// a JSON array of names, or the older "[a b c]" form holding names
// (previous values) or ids (new values).
func tagIDsFromHistoryText(value string, idsExpected bool, cat *historyCatalogs) (ids []int, names []string, reason string) {
	var jsonNames []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(value)), &jsonNames); err == nil {
		if cat == nil || !cat.haveTags {
			return nil, nil, undoNeedsCatalogReason
		}
		for _, name := range jsonNames {
			stored, id, ok := lookupTagID(cat.tags, name)
			if !ok {
				return nil, nil, fmt.Sprintf("the tag %q of this entry no longer exists in paperless-ngx", name)
			}
			ids = append(ids, id)
			names = append(names, stored)
		}
		return ids, names, ""
	}

	tokens, ok := legacyTagTokens(value)
	if !ok {
		return nil, nil, "the tags of this entry were not recorded in a readable form"
	}
	if idsExpected {
		for _, token := range tokens {
			id, err := strconv.Atoi(token)
			if err != nil || id <= 0 {
				return nil, nil, "the tags of this entry were not recorded in a readable form"
			}
			ids = append(ids, id)
		}
		return ids, nil, ""
	}
	if cat == nil || !cat.haveTags {
		return nil, nil, undoNeedsCatalogReason
	}
	return segmentLegacyTags(tokens, cat.tags)
}

// refFromHistoryText reads a correspondent or document type stored without
// structured values: a name, or (new values of the older format) an id.
func refFromHistoryText(value string, entries []NamedEntry, haveEntries bool, what string) (id int, reason string) {
	value = strings.TrimSpace(value)
	if n, err := strconv.Atoi(value); err == nil && n > 0 {
		return n, ""
	}
	if !haveEntries {
		return 0, undoNeedsCatalogReason
	}
	if found := entryIDByName(entries, value); found != nil {
		return *found, ""
	}
	return 0, fmt.Sprintf("the %s %q of this entry no longer exists in paperless-ngx under that name", what, value)
}

func parseHistoryDate(value string) (string, bool) {
	normalized := normalizeCreatedDate(value)
	if _, err := time.Parse("2006-01-02", normalized); err != nil {
		return "", false
	}
	return normalized, true
}

func parseHistoryCustomFields(value string) ([]CustomFieldResponse, bool) {
	value = strings.TrimSpace(value)
	if value == "" || value == "null" {
		return nil, false
	}
	var fields []CustomFieldResponse
	if err := json.Unmarshal([]byte(value), &fields); err != nil {
		return nil, false
	}
	return fields, true
}

// planUndo decides whether an entry can be undone and what that takes. The
// second result is the reason when it cannot. For a content entry only the
// decision depends on the values being complete, so the history list can
// call it with the shortened values it holds.
func planUndo(mod ModificationHistory, detail *ModificationDetail, cat *historyCatalogs) (*undoPlan, string) {
	if mod.Undone {
		return nil, "this entry has already been undone"
	}
	field := canonicalHistoryField(mod.ModField)
	plan := &undoPlan{field: field, previousDisplay: mod.NewValue, newDisplay: mod.PreviousValue}
	hasDetail := detail != nil
	const notRecorded = "the value before this change was not recorded"
	if hasDetail && (detail.PreviousData == "" || detail.NewData == "") {
		return nil, notRecorded
	}

	switch field {
	case historyFieldTitle:
		plan.restoreText, plan.expectText = mod.PreviousValue, mod.NewValue
		if hasDetail {
			var previous, current historyText
			if json.Unmarshal([]byte(detail.PreviousData), &previous) != nil || json.Unmarshal([]byte(detail.NewData), &current) != nil {
				return nil, notRecorded
			}
			plan.restoreText, plan.expectText = previous.Text, current.Text
		}
		if strings.TrimSpace(plan.restoreText) == "" {
			return nil, "the title before this change was not recorded"
		}
		if strings.TrimSpace(plan.restoreText) == strings.TrimSpace(plan.expectText) {
			return nil, "this entry changed nothing"
		}

	case historyFieldContent:
		plan.restoreText, plan.expectText = mod.PreviousValue, mod.NewValue
		// An entry without structured values and without previous text does
		// not say whether the document was empty or the text was not kept.
		if !hasDetail && mod.PreviousValue == "" {
			return nil, "the text before this change was not recorded"
		}

	case historyFieldCreatedDate:
		previous, current := mod.PreviousValue, mod.NewValue
		if hasDetail {
			var previousText, currentText historyText
			if json.Unmarshal([]byte(detail.PreviousData), &previousText) != nil || json.Unmarshal([]byte(detail.NewData), &currentText) != nil {
				return nil, notRecorded
			}
			previous, current = previousText.Text, currentText.Text
		}
		restore, ok := parseHistoryDate(previous)
		if !ok {
			return nil, "the date before this change was not recorded"
		}
		expect, ok := parseHistoryDate(current)
		if !ok {
			return nil, "the date this change wrote was not recorded, so it cannot be compared with the document"
		}
		if restore == expect {
			return nil, "this entry changed nothing"
		}
		plan.restoreText, plan.expectText = restore, expect

	case historyFieldTags:
		var restoreNames []string
		if hasDetail {
			var previous, current historyTags
			if json.Unmarshal([]byte(detail.PreviousData), &previous) != nil || json.Unmarshal([]byte(detail.NewData), &current) != nil {
				return nil, notRecorded
			}
			for _, tag := range previous.Tags {
				plan.restoreTags = append(plan.restoreTags, tag.ID)
				restoreNames = append(restoreNames, tag.Name)
			}
			for _, tag := range current.Tags {
				plan.expectTags = append(plan.expectTags, tag.ID)
			}
		} else {
			var reason string
			if plan.restoreTags, restoreNames, reason = tagIDsFromHistoryText(mod.PreviousValue, false, cat); reason != "" {
				return nil, reason
			}
			if plan.expectTags, _, reason = tagIDsFromHistoryText(mod.NewValue, true, cat); reason != "" {
				return nil, reason
			}
		}
		// A trigger tag is not put back: it would start processing again.
		var keptIDs []int
		var keptNames []string
		for i, id := range plan.restoreTags {
			if isTriggerTagName(restoreNames[i]) {
				plan.skippedTriggerTags = append(plan.skippedTriggerTags, restoreNames[i])
				continue
			}
			keptIDs = append(keptIDs, id)
			keptNames = append(keptNames, restoreNames[i])
		}
		plan.restoreTags = keptIDs
		plan.newDisplay = marshalTagsForHistory(keptNames)
		if sameIDSet(plan.restoreTags, plan.expectTags) {
			return nil, "this entry only removed the tag that starts processing; undoing it would change nothing"
		}

	case historyFieldCorrespond, historyFieldDocumentType:
		what, entries, haveEntries := "correspondent", []NamedEntry(nil), false
		if cat != nil {
			entries, haveEntries = cat.correspondents, cat.haveCorrespondents
		}
		if field == historyFieldDocumentType {
			what = "document type"
			entries, haveEntries = nil, false
			if cat != nil {
				entries, haveEntries = cat.documentTypes, cat.haveDocumentTypes
			}
		}
		if hasDetail {
			var previous, current historyRef
			if json.Unmarshal([]byte(detail.PreviousData), &previous) != nil || json.Unmarshal([]byte(detail.NewData), &current) != nil {
				return nil, notRecorded
			}
			if previous.ID != nil {
				plan.restoreRef = *previous.ID
			}
			if current.ID != nil {
				plan.expectRef = *current.ID
			}
		} else {
			var reason string
			if plan.expectRef, reason = refFromHistoryText(mod.NewValue, entries, haveEntries, what); reason != "" {
				return nil, reason
			}
			switch {
			case strings.TrimSpace(mod.PreviousValue) != "":
				if plan.restoreRef, reason = refFromHistoryText(mod.PreviousValue, entries, haveEntries, what); reason != "" {
					return nil, reason
				}
			case field == historyFieldDocumentType:
				// Older entries were written from a copy of the document
				// that did not carry its document type: empty does not mean
				// the document had none.
				return nil, "the document type before this change was not recorded"
			}
		}
		if plan.restoreRef == plan.expectRef {
			return nil, "this entry changed nothing"
		}

	case historyFieldCustomFields:
		if hasDetail {
			var previous, current historyCustomFields
			if json.Unmarshal([]byte(detail.PreviousData), &previous) != nil || json.Unmarshal([]byte(detail.NewData), &current) != nil {
				return nil, notRecorded
			}
			plan.restoreFields, plan.expectFields = previous.Fields, current.Fields
		} else {
			var ok bool
			if plan.restoreFields, ok = parseHistoryCustomFields(mod.PreviousValue); !ok {
				return nil, "the custom fields before this change were not recorded"
			}
			if plan.expectFields, ok = parseHistoryCustomFields(mod.NewValue); !ok {
				return nil, "the custom fields this change wrote were not recorded"
			}
		}

	case historyFieldSummary:
		if mod.RemoteID == nil || *mod.RemoteID <= 0 {
			return nil, "the note this entry created was not recorded"
		}

	default:
		return nil, fmt.Sprintf("undo is not available for the field %q", mod.ModField)
	}
	return plan, ""
}

func sameIDSet(a, b []int) bool {
	left, right := slices.Clone(a), slices.Clone(b)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(slices.Compact(left), slices.Compact(right))
}

// canonicalCustomFields renders custom fields so that two sets with the
// same fields and values compare equal.
func canonicalCustomFields(fields []CustomFieldResponse) string {
	sorted := make([]CustomFieldResponse, 0, len(fields))
	for _, field := range fields {
		sorted = append(sorted, CustomFieldResponse{Field: field.Field, Value: field.Value})
	}
	slices.SortFunc(sorted, func(a, b CustomFieldResponse) int { return a.Field - b.Field })
	return mustHistoryJSON(sorted)
}

// historyCatalogNeeds reports which catalogs an entry needs to be read.
func historyCatalogNeeds(field string, hasDetail bool) (tags, correspondents, documentTypes bool) {
	if hasDetail {
		return false, false, false
	}
	switch canonicalHistoryField(field) {
	case historyFieldTags:
		return true, false, false
	case historyFieldCorrespond:
		return false, true, false
	case historyFieldDocumentType:
		return false, false, true
	}
	return false, false, false
}

// loadHistoryCatalogs fetches the catalogs asked for. A catalog that cannot
// be fetched is left out; entries that need it are then reported as such.
func loadHistoryCatalogs(ctx context.Context, client *PaperlessClient, tags, correspondents, documentTypes bool) *historyCatalogs {
	cat := &historyCatalogs{}
	if client == nil {
		return cat
	}
	if tags {
		if all, err := client.GetAllTags(ctx); err == nil {
			cat.tags, cat.haveTags = all, true
		} else {
			log.Warnf("Could not fetch tags to read history entries: %v", err)
		}
	}
	if correspondents {
		if all, err := client.ListCorrespondents(ctx); err == nil {
			cat.correspondents, cat.haveCorrespondents = all, true
		} else {
			log.Warnf("Could not fetch correspondents to read history entries: %v", err)
		}
	}
	if documentTypes {
		if all, err := client.ListDocumentTypes(ctx); err == nil {
			cat.documentTypes, cat.haveDocumentTypes = all, true
		} else {
			log.Warnf("Could not fetch document types to read history entries: %v", err)
		}
	}
	return cat
}

// annotateUndoability sets Undoable and UndoBlockedReason on the entries of
// a history page.
func annotateUndoability(ctx context.Context, db *gorm.DB, client *PaperlessClient, items []ModificationListItem) {
	if len(items) == 0 {
		return
	}
	ids := make([]uint, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	details := make(map[uint]*ModificationDetail)
	if db.Migrator().HasTable(&ModificationDetail{}) {
		var rows []ModificationDetail
		if err := db.Where("modification_id IN ?", ids).Find(&rows).Error; err == nil {
			for i := range rows {
				details[rows[i].ModificationID] = &rows[i]
			}
		}
	}

	var needTags, needCorrespondents, needDocumentTypes bool
	for _, item := range items {
		if item.Undone {
			continue
		}
		tags, correspondents, documentTypes := historyCatalogNeeds(item.ModField, details[item.ID] != nil)
		needTags = needTags || tags
		needCorrespondents = needCorrespondents || correspondents
		needDocumentTypes = needDocumentTypes || documentTypes
	}
	cat := loadHistoryCatalogs(ctx, client, needTags, needCorrespondents, needDocumentTypes)

	for i := range items {
		item := &items[i]
		mod := ModificationHistory{
			ID: item.ID, DocumentID: item.DocumentID, ModField: item.ModField,
			PreviousValue: item.PreviousValue, NewValue: item.NewValue,
			RemoteID: item.RemoteID, Undone: item.Undone,
		}
		_, reason := planUndo(mod, details[item.ID], cat)
		item.Undoable = reason == ""
		item.UndoBlockedReason = reason
	}
}

// undoResult describes an undo that was applied.
type undoResult struct {
	SkippedTriggerTags []string
}

// undoModification restores the previous value of a history entry in
// paperless-ngx, records that as a new entry and marks the entry undone.
// It returns *errUndoBlocked or *errUndoConflict when it refuses.
func undoModification(ctx context.Context, client *PaperlessClient, db *gorm.DB, mod *ModificationHistory) (*undoResult, error) {
	detail, err := getModificationDetail(db, mod.ID)
	if err != nil {
		return nil, fmt.Errorf("reading the stored values of entry %d: %w", mod.ID, err)
	}
	needTags, needCorrespondents, needDocumentTypes := historyCatalogNeeds(mod.ModField, detail != nil)
	cat := loadHistoryCatalogs(ctx, client, needTags, needCorrespondents, needDocumentTypes)
	plan, reason := planUndo(*mod, detail, cat)
	if reason != "" {
		return nil, &errUndoBlocked{reason: reason}
	}

	state, err := client.currentDocumentState(ctx, mod.DocumentID, plan.field == historyFieldContent)
	if err != nil {
		return nil, fmt.Errorf("reading the document's current state: %w", err)
	}
	const changedSince = "the document's %s changed again after this entry; undoing it would overwrite the newer value. Nothing was changed."
	conflict := func(what string) error { return &errUndoConflict{reason: fmt.Sprintf(changedSince, what)} }
	missing := func(what string) error {
		return fmt.Errorf("paperless-ngx did not return the document's %s, so it cannot be compared", what)
	}

	patch := map[string]interface{}{}
	var previousData, newData interface{}
	switch plan.field {
	case historyFieldTitle:
		if state.Title == nil {
			return nil, missing("title")
		}
		if strings.TrimSpace(*state.Title) != strings.TrimSpace(plan.expectText) {
			return nil, conflict("title")
		}
		patch["title"] = plan.restoreText
		previousData, newData = historyText{Text: *state.Title}, historyText{Text: plan.restoreText}
	case historyFieldContent:
		if state.Content == nil {
			return nil, missing("text")
		}
		if normalizeHistoryContent(*state.Content) != normalizeHistoryContent(plan.expectText) {
			return nil, conflict("text")
		}
		patch["content"] = plan.restoreText
		previousData, newData = historyContentOf(*state.Content), historyContentOf(plan.restoreText)
	case historyFieldCreatedDate:
		if state.Created == nil {
			return nil, missing("created date")
		}
		if normalizeCreatedDate(*state.Created) != plan.expectText {
			return nil, conflict("created date")
		}
		patch["created_date"] = plan.restoreText
		previousData, newData = historyText{Text: plan.expectText}, historyText{Text: plan.restoreText}
	case historyFieldTags:
		if !sameIDSet(state.TagIDs, plan.expectTags) {
			return nil, conflict("tags")
		}
		restore := plan.restoreTags
		if restore == nil {
			restore = []int{}
		}
		patch["tags"] = restore
		idToName := map[int]string{}
		if allTags, err := client.GetAllTags(ctx); err == nil {
			for name, id := range allTags {
				idToName[id] = name
			}
			names, _ := resolveTagNames(state.TagIDs, allTags)
			plan.previousDisplay = marshalTagsForHistory(names)
		}
		previousData, newData = historyTagsOf(state.TagIDs, idToName), historyTagsOf(restore, idToName)
	case historyFieldCorrespond, historyFieldDocumentType:
		key, what, current := "correspondent", "correspondent", state.Correspondent
		if plan.field == historyFieldDocumentType {
			key, what, current = "document_type", "document type", state.DocumentType
		}
		if current == nil {
			return nil, missing(what)
		}
		if *current != plan.expectRef {
			return nil, conflict(what)
		}
		if plan.restoreRef == 0 {
			patch[key] = nil
			newData = historyRef{}
		} else {
			patch[key] = plan.restoreRef
			restoreID := plan.restoreRef
			newData = historyRef{ID: &restoreID, Name: mod.PreviousValue}
		}
		currentID := *current
		previousData = historyRef{ID: &currentID, Name: mod.NewValue}
	case historyFieldCustomFields:
		if state.CustomFields == nil {
			return nil, missing("custom fields")
		}
		if canonicalCustomFields(*state.CustomFields) != canonicalCustomFields(plan.expectFields) {
			return nil, conflict("custom fields")
		}
		restore := make([]CustomFieldResponse, 0, len(plan.restoreFields))
		for _, field := range plan.restoreFields {
			restore = append(restore, CustomFieldResponse{Field: field.Field, Value: field.Value})
		}
		patch["custom_fields"] = restore
		previousData, newData = historyCustomFields{Fields: *state.CustomFields}, historyCustomFields{Fields: restore}
	default:
		return nil, &errUndoBlocked{reason: fmt.Sprintf("undo is not available for the field %q", mod.ModField)}
	}

	if err := client.PatchDocument(ctx, mod.DocumentID, patch); err != nil {
		return nil, err
	}

	// The undo is a change like any other and is recorded as one.
	reverse := ModificationHistory{
		DocumentID:    mod.DocumentID,
		ModField:      plan.field,
		PreviousValue: plan.previousDisplay,
		NewValue:      plan.newDisplay,
	}
	if err := insertModificationWithDetail(db, &reverse, previousData, newData); err != nil {
		log.Warnf("Document %d: the undo was applied, but recording it in the history failed: %v", mod.DocumentID, err)
	}
	if err := SetModificationUndone(db, mod); err != nil {
		return nil, fmt.Errorf("the undo was applied, but marking entry %d as undone failed: %w", mod.ID, err)
	}
	return &undoResult{SkippedTriggerTags: plan.skippedTriggerTags}, nil
}

// isUndoRefusal reports whether err is undo declining to act, and with what
// message.
func isUndoRefusal(err error) (blocked bool, conflict bool, message string) {
	var blockedErr *errUndoBlocked
	if errors.As(err, &blockedErr) {
		return true, false, blockedErr.reason
	}
	var conflictErr *errUndoConflict
	if errors.As(err, &conflictErr) {
		return false, true, conflictErr.reason
	}
	return false, false, ""
}
