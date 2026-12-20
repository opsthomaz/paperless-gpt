package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useTempSettingsDir runs a test in an empty working directory and restores
// the global settings afterwards. A non-empty content is written as
// config/settings.json first.
func useTempSettingsDir(t *testing.T, content string) {
	t.Helper()
	t.Chdir(t.TempDir())

	settingsMutex.Lock()
	previous := settings
	settingsMutex.Unlock()
	t.Cleanup(func() {
		settingsMutex.Lock()
		settings = previous
		settingsMutex.Unlock()
	})

	if content != "" {
		require.NoError(t, os.MkdirAll(configDir, 0750))
		require.NoError(t, os.WriteFile(filepath.Join(configDir, settingsFile), []byte(content), 0600))
	}
}

func TestCreateNewTagsFromEnv(t *testing.T) {
	tests := []struct {
		name          string
		createNewTags string
		tagsAutoMake  string
		want          bool
	}{
		{name: "neither set", want: false},
		{name: "CREATE_NEW_TAGS", createNewTags: "true", want: true},
		{name: "deprecated TAGS_AUTO_CREATE", tagsAutoMake: "true", want: true},
		{name: "both", createNewTags: "true", tagsAutoMake: "true", want: true},
		{name: "alias does not switch it off", createNewTags: "true", tagsAutoMake: "false", want: true},
		{name: "explicitly off", createNewTags: "false", tagsAutoMake: "false", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CREATE_NEW_TAGS", tt.createNewTags)
			t.Setenv("TAGS_AUTO_CREATE", tt.tagsAutoMake)
			assert.Equal(t, tt.want, createNewTagsFromEnv())
		})
	}
}

// A settings file written before OCR defaults and workflows existed loads as
// it is: every value is kept, and the missing parts mean "nothing saved".
func TestLoadSettings_EarlierSettingsFile(t *testing.T) {
	useTempSettingsDir(t, `{
  "custom_fields_enable": true,
  "custom_fields_selected_ids": [],
  "custom_fields_write_mode": "update",
  "tags_auto_create": true
}`)
	t.Setenv("ENABLE_AUTO_CUSTOM_FIELDS", "")

	loadSettings()

	settingsMutex.RLock()
	loaded := settings
	settingsMutex.RUnlock()
	assert.True(t, loaded.CustomFieldsEnable)
	assert.Equal(t, []int{}, loaded.CustomFieldsSelectedIDs)
	assert.Equal(t, "update", loaded.CustomFieldsWriteMode)
	assert.True(t, loaded.TagsAutoCreate)
	assert.Equal(t, OCRDefaults{}, loaded.OCR, "no saved OCR defaults: the environment applies")
	assert.Empty(t, loaded.Workflows)

	previousCreateNewTags := createNewTags
	createNewTags = false
	t.Cleanup(func() { createNewTags = previousCreateNewTags })
	assert.True(t, tagsAutoCreateEnabled(), "the saved setting alone allows new tags")
}

func TestLoadSettings_EnableAutoCustomFieldsEnv(t *testing.T) {
	t.Run("overrides a saved false", func(t *testing.T) {
		useTempSettingsDir(t, `{"custom_fields_enable": false, "custom_fields_selected_ids": [3], "custom_fields_write_mode": "append"}`)
		t.Setenv("ENABLE_AUTO_CUSTOM_FIELDS", "true")

		loadSettings()

		settingsMutex.RLock()
		defer settingsMutex.RUnlock()
		assert.True(t, settings.CustomFieldsEnable)
		assert.Equal(t, []int{3}, settings.CustomFieldsSelectedIDs)
	})

	t.Run("unset leaves the saved value", func(t *testing.T) {
		useTempSettingsDir(t, `{"custom_fields_enable": false, "custom_fields_selected_ids": []}`)
		t.Setenv("ENABLE_AUTO_CUSTOM_FIELDS", "")

		loadSettings()

		settingsMutex.RLock()
		defer settingsMutex.RUnlock()
		assert.False(t, settings.CustomFieldsEnable)
	})

	t.Run("applies to a first start without a settings file", func(t *testing.T) {
		useTempSettingsDir(t, "")
		t.Setenv("ENABLE_AUTO_CUSTOM_FIELDS", "true")

		loadSettings()

		settingsMutex.RLock()
		enabled := settings.CustomFieldsEnable
		settingsMutex.RUnlock()
		assert.True(t, enabled)

		data, err := os.ReadFile(filepath.Join(configDir, settingsFile))
		require.NoError(t, err)
		var written Settings
		require.NoError(t, json.Unmarshal(data, &written))
		assert.True(t, written.CustomFieldsEnable, "the created file carries the value")
	})
}

// The web app calls array methods on the selected ids, so a file without the
// list (or with null) must still load as an empty list.
func TestLoadSettings_MissingSelectedIDsBecomeEmptyList(t *testing.T) {
	for _, content := range []string{
		`{"custom_fields_enable": true}`,
		`{"custom_fields_enable": true, "custom_fields_selected_ids": null}`,
	} {
		useTempSettingsDir(t, content)
		t.Setenv("ENABLE_AUTO_CUSTOM_FIELDS", "")

		loadSettings()

		settingsMutex.RLock()
		ids := settings.CustomFieldsSelectedIDs
		settingsMutex.RUnlock()
		require.NotNil(t, ids, content)
		encoded, err := json.Marshal(ids)
		require.NoError(t, err)
		assert.Equal(t, "[]", string(encoded), content)
	}
}
