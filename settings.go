package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
)

const (
	configDir    = "config"
	settingsFile = "settings.json"
)

// effectiveOCRDefaults resolves the Run Options used when a run doesn't
// specify its own: settings-persisted values (editable from the UI) override
// the env-derived ones. Auto-OCR always runs with these defaults.
func (app *App) effectiveOCRDefaults() OCROptions {
	settingsMutex.RLock()
	defer settingsMutex.RUnlock()

	opts := OCROptions{
		UploadPDF:       app.pdfUpload,
		UploadMode:      app.pdfUploadMode,
		ReplaceOriginal: app.pdfReplace,
		CopyMetadata:    app.pdfCopyMetadata,
		LimitPages:      limitOcrPages,
		ProcessMode:     app.ocrProcessMode,
	}
	o := settings.OCR
	if o.LimitPages != nil {
		opts.LimitPages = *o.LimitPages
	}
	if o.ProcessMode != nil && *o.ProcessMode != "" {
		opts.ProcessMode = *o.ProcessMode
	}
	if o.UploadPDF != nil {
		opts.UploadPDF = *o.UploadPDF
	}
	if o.ReplaceOriginal != nil {
		opts.ReplaceOriginal = *o.ReplaceOriginal
	}
	if o.CopyMetadata != nil {
		opts.CopyMetadata = *o.CopyMetadata
	}
	// Replace without upload is invalid; never let persisted defaults create it.
	// A new version never deletes anything, so replace has no meaning there.
	if !opts.UploadPDF || opts.UploadMode == PDFUploadModeVersion {
		opts.ReplaceOriginal = false
	}
	return opts
}

// effectiveOCROptionsForWorkflow resolves OCR run options for a workflow:
// global effective defaults, then optional per-workflow page limit and OCR prompt.
// Searchable PDF upload/replace stay off for workflow OCR so the original
// document (and its trigger tag) remain for the subsequent metadata pass.
func (app *App) effectiveOCROptionsForWorkflow(wf WorkflowConfig) OCROptions {
	opts := app.effectiveOCRDefaults()
	opts.UploadPDF = false
	opts.ReplaceOriginal = false
	if wf.OCRLimitPages != nil {
		opts.LimitPages = *wf.OCRLimitPages
	}
	if prompt := strings.TrimSpace(wf.Prompts["ocr_prompt"]); prompt != "" {
		opts.PromptOverride = prompt
	}
	return opts
}

// updateOCRDefaults merges new OCR defaults into settings and persists them.
func updateOCRDefaults(defaults OCRDefaults) error {
	_, err := updateSettings(func(next *Settings) error {
		next.OCR = defaults
		return nil
	})
	return err
}

// ocrDefaultsSources reports, per run option, whether the effective value
// comes from the environment or from UI-saved settings. Saved values shadow
// env values; the shadowing must always be visible (UI, API, startup log) so
// the environment never silently lies to the operator.
func ocrDefaultsSources() map[string]string {
	settingsMutex.RLock()
	defer settingsMutex.RUnlock()

	source := func(saved bool) string {
		if saved {
			return "saved"
		}
		return "env"
	}
	o := settings.OCR
	return map[string]string{
		"limit_pages":      source(o.LimitPages != nil),
		"process_mode":     source(o.ProcessMode != nil && *o.ProcessMode != ""),
		"upload_pdf":       source(o.UploadPDF != nil),
		"replace_original": source(o.ReplaceOriginal != nil),
		"copy_metadata":    source(o.CopyMetadata != nil),
	}
}

// logOCRSettingsOverrides makes shadowed env values visible at startup.
func logOCRSettingsOverrides() {
	var overridden []string
	for field, src := range ocrDefaultsSources() {
		if src == "saved" {
			overridden = append(overridden, field)
		}
	}
	if len(overridden) > 0 {
		sort.Strings(overridden)
		log.Infof("OCR defaults from config/settings.json override env values for: %s (reset via the OCR page or DELETE /api/ocr/defaults)", strings.Join(overridden, ", "))
	}
}

// settingsSaveMu serialises changes to the settings. It is held while the
// file is written; settingsMutex is not, so that reading the settings (which
// the background pipeline does for every document) never waits for a disk.
// Lock order: settingsSaveMu before settingsMutex.
var settingsSaveMu sync.Mutex

// settingsUnknownKeys holds the top-level keys of settings.json that this
// version does not know: written by a newer version, or left by an older
// one. They are written back unchanged on every save, so switching versions
// back and forth loses nothing. Guarded by settingsMutex.
var settingsUnknownKeys map[string]json.RawMessage

// settingsUpdate is a partial change to the settings: a nil field is left as
// it is.
type settingsUpdate struct {
	CustomFieldsEnable      *bool   `json:"custom_fields_enable"`
	CustomFieldsSelectedIDs *[]int  `json:"custom_fields_selected_ids"`
	CustomFieldsWriteMode   *string `json:"custom_fields_write_mode"`
	TagsAutoCreate          *bool   `json:"tags_auto_create"`
}

// settingsValidationError marks a settings change that was refused because
// of what it contains, as opposed to one that could not be written.
type settingsValidationError struct{ msg string }

func (e *settingsValidationError) Error() string { return e.msg }

// customFieldsWriteModes are the values UpdateDocuments understands. Any
// other value makes it write no custom fields at all, without an error.
var customFieldsWriteModes = []string{"append", "update", "replace"}

// applySettingsUpdate validates a partial change and makes it permanent. The
// returned settings are a copy of the result. Nothing changes, in memory or
// on disk, when the change is invalid or cannot be written.
func applySettingsUpdate(update settingsUpdate) (Settings, error) {
	return updateSettings(func(next *Settings) error {
		if update.CustomFieldsWriteMode != nil {
			if !slices.Contains(customFieldsWriteModes, *update.CustomFieldsWriteMode) {
				return &settingsValidationError{fmt.Sprintf("custom_fields_write_mode must be one of: %s", strings.Join(customFieldsWriteModes, ", "))}
			}
			next.CustomFieldsWriteMode = *update.CustomFieldsWriteMode
		}
		if update.CustomFieldsSelectedIDs != nil {
			ids := slices.Clone(*update.CustomFieldsSelectedIDs)
			if ids == nil {
				ids = []int{}
			}
			for _, id := range ids {
				if id <= 0 {
					return &settingsValidationError{"custom_fields_selected_ids must be positive custom field IDs"}
				}
			}
			next.CustomFieldsSelectedIDs = ids
		}
		if update.CustomFieldsEnable != nil {
			next.CustomFieldsEnable = *update.CustomFieldsEnable
		}
		if update.TagsAutoCreate != nil {
			next.TagsAutoCreate = *update.TagsAutoCreate
		}
		return nil
	})
}

// cachedCustomFields returns a copy of the custom fields last fetched from
// paperless-ngx.
func cachedCustomFields() []CustomField {
	customFieldsCacheMu.RLock()
	defer customFieldsCacheMu.RUnlock()
	return slices.Clone(customFieldsCache)
}

// currentSettings returns a copy of the settings that shares no memory with
// the live ones.
func currentSettings() Settings {
	settingsMutex.RLock()
	defer settingsMutex.RUnlock()
	return cloneSettings(settings)
}

func cloneSettings(s Settings) Settings {
	clone := s
	clone.CustomFieldsSelectedIDs = slices.Clone(s.CustomFieldsSelectedIDs)
	clone.Workflows = slices.Clone(s.Workflows)
	clone.OCR = OCRDefaults{
		LimitPages:      clonePtr(s.OCR.LimitPages),
		ProcessMode:     clonePtr(s.OCR.ProcessMode),
		UploadPDF:       clonePtr(s.OCR.UploadPDF),
		ReplaceOriginal: clonePtr(s.OCR.ReplaceOriginal),
		CopyMetadata:    clonePtr(s.OCR.CopyMetadata),
	}
	return clone
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// updateSettings changes the settings: mutate works on a copy, the copy is
// written to settings.json, and only then does it replace the live settings.
// An error from mutate or from writing leaves both as they were.
//
// settingsMutex is held only to copy the settings out and to swap the result
// in, never while mutate runs or the file is written.
func updateSettings(mutate func(next *Settings) error) (Settings, error) {
	settingsSaveMu.Lock()
	defer settingsSaveMu.Unlock()

	settingsMutex.RLock()
	next := cloneSettings(settings)
	unknown := settingsUnknownKeys
	settingsMutex.RUnlock()

	if err := mutate(&next); err != nil {
		return Settings{}, err
	}
	if err := writeSettingsFile(next, unknown); err != nil {
		return Settings{}, err
	}

	settingsMutex.Lock()
	settings = next
	settingsMutex.Unlock()
	return cloneSettings(next), nil
}

// saveSettingsLocked writes the live settings to settings.json. The caller
// holds settingsMutex for writing; it is for startup code that changes the
// settings in place. Changes made while requests are served go through
// updateSettings.
func saveSettingsLocked() error {
	return writeSettingsFile(settings, settingsUnknownKeys)
}

// settingsKnownKeys returns the top-level JSON keys of Settings.
func settingsKnownKeys() map[string]bool {
	known := map[string]bool{}
	t := reflect.TypeOf(Settings{})
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			known[name] = true
		}
	}
	return known
}

// marshalSettings renders settings.json: the known settings plus the keys
// this version does not know, untouched.
func marshalSettings(s Settings, unknown map[string]json.RawMessage) ([]byte, error) {
	if len(unknown) == 0 {
		return json.MarshalIndent(s, "", "  ")
	}
	encoded, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	merged := map[string]json.RawMessage{}
	if err := json.Unmarshal(encoded, &merged); err != nil {
		return nil, err
	}
	known := settingsKnownKeys()
	for key, value := range unknown {
		if !known[key] {
			merged[key] = value
		}
	}
	return json.MarshalIndent(merged, "", "  ")
}

// writeSettingsFile replaces settings.json with the given settings.
func writeSettingsFile(s Settings, unknown map[string]json.RawMessage) error {
	// Ensure the config directory exists
	if err := os.MkdirAll(configDir, 0750); err != nil {
		return err
	}
	data, err := marshalSettings(s, unknown)
	if err != nil {
		return err
	}
	return writeFileDurably(filepath.Join(configDir, settingsFile), data, 0600)
}

// writeFileDurably replaces path with data so that a reader, or the next
// start after a crash or a kill in the middle, finds either the old content
// or the new one, never a part of it: the data goes to a temporary file in
// the same directory, is flushed to disk, and is then renamed over path.
func writeFileDurably(path string, data []byte, perm os.FileMode) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Chmod(perm); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmpName, path); err != nil {
		return err
	}
	// Make the rename itself durable. Not every file system can flush a
	// directory; the content is safe either way.
	if d, openErr := os.Open(dir); openErr == nil { // #nosec G304 -- dir is the directory of the settings file, not request input
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// loadSettings loads the settings from settings.json, creating it with defaults if it doesn't exist or is corrupt.
func loadSettings() {
	settingsMutex.Lock()
	defer settingsMutex.Unlock()

	settingsPath := filepath.Join(configDir, settingsFile)
	// #nosec G304 -- settingsPath is anchored to the application-owned config directory.
	data, err := os.ReadFile(settingsPath)

	// ENABLE_AUTO_CUSTOM_FIELDS=true switches custom field suggestions on,
	// whatever the saved setting says.
	customFieldsFromEnv := parseBoolEnv("ENABLE_AUTO_CUSTOM_FIELDS")

	settingsUnknownKeys = nil

	// Define default settings
	loadDefaultSettings := func() {
		settings = Settings{
			CustomFieldsEnable:      customFieldsFromEnv,
			CustomFieldsSelectedIDs: []int{},
			CustomFieldsWriteMode:   "append",
			TagsAutoCreate:          false,
		}
	}

	if err != nil {
		if os.IsNotExist(err) {
			// File doesn't exist, create it with defaults
			log.Infof("Settings file not found at %s, creating with default values.", settingsPath)
			loadDefaultSettings()
			if err := saveSettingsLocked(); err != nil {
				log.Fatalf("Failed to create default settings file: %v", err)
			}
		} else {
			// Another error occurred while reading
			log.Warnf("Failed to read settings file: %v. Loading default settings.", err)
			loadDefaultSettings()
		}
		return
	}

	// File exists, so unmarshal it. Into a fresh value: a file that fails
	// half-way must not leave a mix of its content and what was there before.
	var loaded Settings
	if err := json.Unmarshal(data, &loaded); err != nil {
		// Keep what was there: the next save would otherwise overwrite the
		// only copy of settings someone may want to repair by hand.
		backupPath := settingsPath + ".invalid"
		if backupErr := os.WriteFile(backupPath, data, 0600); backupErr != nil { // #nosec G703 -- fixed path next to the settings file
			log.Warnf("Could not keep a copy of the unreadable settings file: %v", backupErr)
		} else {
			log.Warnf("The unreadable settings file was copied to %s", backupPath)
		}
		log.Warnf("Failed to parse settings file, please check its format. Loading default settings. Error: %v", err)
		loadDefaultSettings()
		return
	}
	settings = loaded

	// Remember the keys this version does not know, to write them back.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err == nil {
		known := settingsKnownKeys()
		for key := range raw {
			if known[key] {
				delete(raw, key)
			}
		}
		if len(raw) > 0 {
			keys := make([]string, 0, len(raw))
			for key := range raw {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			log.Warnf("settings.json has settings this version does not know (%s); they are kept as they are", strings.Join(keys, ", "))
			settingsUnknownKeys = raw
		}
	}

	// A file without the list (or with null) must still answer [] to the web
	// app, which calls array methods on it.
	if settings.CustomFieldsSelectedIDs == nil {
		settings.CustomFieldsSelectedIDs = []int{}
	}

	if customFieldsFromEnv {
		settings.CustomFieldsEnable = true
	}

	log.Info("Successfully loaded settings from settings.json")
}

// createNewTagsFromEnv reads CREATE_NEW_TAGS and its deprecated alias
// TAGS_AUTO_CREATE; either one switches the creation of new tags on.
func createNewTagsFromEnv() bool {
	return parseBoolEnv("CREATE_NEW_TAGS") || parseBoolEnv("TAGS_AUTO_CREATE")
}

func tagsAutoCreateEnabled() bool {
	settingsMutex.RLock()
	defer settingsMutex.RUnlock()
	return createNewTags || settings.TagsAutoCreate
}
