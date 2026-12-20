package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// productionSettingsFile is the settings.json of the running installation,
// written by an earlier version.
const productionSettingsFile = `{"custom_fields_enable":true,"custom_fields_selected_ids":[],"custom_fields_write_mode":"update","tags_auto_create":true}`

// settingsTestClient answers the custom field refresh that reading the
// settings starts in the background.
type settingsTestClient struct{ ClientInterface }

func (settingsTestClient) GetCustomFields(context.Context) ([]CustomField, error) {
	return nil, errors.New("no paperless-ngx in this test")
}

func settingsTestRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	app := &App{Client: settingsTestClient{}}
	router := gin.New()
	router.GET("/api/settings", app.getSettingsHandler)
	router.POST("/api/settings", app.updateSettingsHandler)
	return router
}

func postSettings(router http.Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/settings", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func readSettingsFile(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(configDir, settingsFile))
	require.NoError(t, err)
	var content map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &content), string(data))
	return content
}

// useSettings replaces the live settings for one test.
func useSettings(t *testing.T, s Settings) {
	t.Helper()
	settingsMutex.Lock()
	previous, previousUnknown := settings, settingsUnknownKeys
	settings, settingsUnknownKeys = s, nil
	settingsMutex.Unlock()
	t.Cleanup(func() {
		settingsMutex.Lock()
		settings, settingsUnknownKeys = previous, previousUnknown
		settingsMutex.Unlock()
	})
}

func TestProductionSettingsFileLoadsAndRoundTrips(t *testing.T) {
	useTempSettingsDir(t, productionSettingsFile)
	useSettings(t, Settings{})
	t.Setenv("ENABLE_AUTO_CUSTOM_FIELDS", "")

	loadSettings()

	got := currentSettings()
	assert.True(t, got.CustomFieldsEnable)
	assert.Equal(t, []int{}, got.CustomFieldsSelectedIDs)
	assert.Equal(t, "update", got.CustomFieldsWriteMode)
	assert.True(t, got.TagsAutoCreate)
	assert.True(t, tagsAutoCreateEnabled())

	// Loading alone leaves the file as it was.
	data, err := os.ReadFile(filepath.Join(configDir, settingsFile))
	require.NoError(t, err)
	assert.Equal(t, productionSettingsFile, string(data))

	// A save that changes something else keeps every value.
	enable := false
	_, err = applySettingsUpdate(settingsUpdate{TagsAutoCreate: &enable})
	require.NoError(t, err)

	content := readSettingsFile(t)
	assert.JSONEq(t, `true`, string(content["custom_fields_enable"]))
	assert.JSONEq(t, `[]`, string(content["custom_fields_selected_ids"]))
	assert.JSONEq(t, `"update"`, string(content["custom_fields_write_mode"]))
	assert.JSONEq(t, `false`, string(content["tags_auto_create"]))

	// And what was saved loads again to the same settings.
	saved := currentSettings()
	useSettings(t, Settings{})
	loadSettings()
	assert.Equal(t, saved, currentSettings())
}

// Keys this version does not know (from a newer or an older version) survive
// a save untouched; a known key is never duplicated or resurrected by them.
func TestUnknownSettingsKeysSurviveASave(t *testing.T) {
	useTempSettingsDir(t, `{
		"custom_fields_enable": true,
		"custom_fields_selected_ids": [3, 4],
		"custom_fields_write_mode": "append",
		"tags_auto_create": false,
		"future_setting": {"nested": [1, 2, {"deep": "value"}]},
		"old_flag": 7
	}`)
	useSettings(t, Settings{})
	t.Setenv("ENABLE_AUTO_CUSTOM_FIELDS", "")
	loadSettings()

	limit := 12
	require.NoError(t, updateOCRDefaults(OCRDefaults{LimitPages: &limit}))

	content := readSettingsFile(t)
	assert.JSONEq(t, `{"nested": [1, 2, {"deep": "value"}]}`, string(content["future_setting"]))
	assert.JSONEq(t, `7`, string(content["old_flag"]))
	assert.JSONEq(t, `[3, 4]`, string(content["custom_fields_selected_ids"]))
	assert.JSONEq(t, `{"limit_pages": 12}`, string(content["ocr"]))

	// A second load and save still carries them.
	useSettings(t, Settings{})
	loadSettings()
	on := true
	_, err := applySettingsUpdate(settingsUpdate{TagsAutoCreate: &on})
	require.NoError(t, err)
	content = readSettingsFile(t)
	assert.JSONEq(t, `7`, string(content["old_flag"]))
	assert.Contains(t, content, "future_setting")
	assert.JSONEq(t, `true`, string(content["tags_auto_create"]))
	assert.JSONEq(t, `{"limit_pages": 12}`, string(content["ocr"]))
}

// Workflows leave settings.json when they are migrated to their own files.
// Being absent from the file must not bring them back as an "unknown" key.
func TestMigratedWorkflowsAreNotKeptAsUnknownKey(t *testing.T) {
	useTempSettingsDir(t, `{"custom_fields_write_mode":"append","workflows":[{"id":"w1","name":"n","trigger_tag":"t"}]}`)
	useSettings(t, Settings{})
	loadSettings()

	_, err := updateSettings(func(next *Settings) error {
		next.Workflows = nil
		return nil
	})
	require.NoError(t, err)
	assert.NotContains(t, readSettingsFile(t), "workflows")
}

func TestSettingsFileIsReplacedAtomically(t *testing.T) {
	useTempSettingsDir(t, productionSettingsFile)
	useSettings(t, Settings{})
	loadSettings()

	for i := 1; i <= 5; i++ {
		ids := []int{i}
		_, err := applySettingsUpdate(settingsUpdate{CustomFieldsSelectedIDs: &ids})
		require.NoError(t, err)
	}

	entries, err := os.ReadDir(configDir)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	assert.Equal(t, []string{settingsFile}, names, "no temporary file is left next to settings.json")

	info, err := os.Stat(filepath.Join(configDir, settingsFile))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
	assert.JSONEq(t, `[5]`, string(readSettingsFile(t)["custom_fields_selected_ids"]))
}

// While settings.json is being replaced, a reader of the file sees the old
// content or the new one in full, never a truncated file. With a plain
// truncate-and-write this fails within a few hundred iterations.
func TestSettingsFileIsNeverSeenHalfWritten(t *testing.T) {
	useTempSettingsDir(t, productionSettingsFile)
	useSettings(t, Settings{})
	loadSettings()
	path := filepath.Join(configDir, settingsFile)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var bad []string
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			data, err := os.ReadFile(path)
			if err != nil {
				bad = append(bad, err.Error())
				continue
			}
			var parsed Settings
			if err := json.Unmarshal(data, &parsed); err != nil {
				bad = append(bad, fmt.Sprintf("%v in %q", err, data))
			}
		}
	}()

	// A long list makes the file big enough for a partial write to show.
	ids := make([]int, 2000)
	for i := range ids {
		ids[i] = i + 1
	}
	for i := 0; i < 300; i++ {
		ids[0] = i + 1
		_, err := applySettingsUpdate(settingsUpdate{CustomFieldsSelectedIDs: &ids})
		require.NoError(t, err)
	}
	close(stop)
	wg.Wait()
	assert.Empty(t, bad, "a reader saw settings.json missing or incomplete")
}

// A change that cannot be written leaves the live settings as they were:
// what the app does and what a restart would load stay the same.
func TestSettingsStayUnchangedWhenTheFileCannotBeWritten(t *testing.T) {
	useTempSettingsDir(t, "")
	before := Settings{CustomFieldsSelectedIDs: []int{1, 2, 3}, CustomFieldsWriteMode: "append"}
	useSettings(t, before)

	// "config" is a file, so no settings.json can be created inside it.
	require.NoError(t, os.WriteFile(configDir, []byte("in the way"), 0600))

	rec := postSettings(settingsTestRouter(), `{"custom_fields_selected_ids":[7,8,9],"tags_auto_create":true,"custom_fields_write_mode":"replace"}`)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	assert.Equal(t, before, currentSettings())

	limit := 3
	require.Error(t, updateOCRDefaults(OCRDefaults{LimitPages: &limit}))
	assert.Equal(t, before, currentSettings())
}

// A request that is refused changes nothing, in memory or on disk.
func TestRejectedSettingsRequestChangesNothing(t *testing.T) {
	cases := map[string]string{
		"wrong type after a valid field": `{"custom_fields_selected_ids":[7,8,9],"custom_fields_enable":"not-a-bool"}`,
		"truncated body":                 `{"custom_fields_selected_ids":[7,8,9],"tags_auto_create":tr`,
		"unknown write mode":             `{"custom_fields_selected_ids":[7,8,9],"custom_fields_write_mode":"overwrite"}`,
		"empty write mode":               `{"tags_auto_create":true,"custom_fields_write_mode":""}`,
		"field id that cannot exist":     `{"tags_auto_create":true,"custom_fields_selected_ids":[4,0]}`,
		"not an object":                  `[1,2,3]`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			useTempSettingsDir(t, "")
			before := Settings{CustomFieldsSelectedIDs: []int{1, 2, 3}, CustomFieldsWriteMode: "append"}
			useSettings(t, before)

			rec := postSettings(settingsTestRouter(), body)

			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Equal(t, before, currentSettings())
			assert.NoFileExists(t, filepath.Join(configDir, settingsFile))
		})
	}
}

func TestSettingsUpdateIsPartialAndAnswersWithTheResult(t *testing.T) {
	useTempSettingsDir(t, "")
	limit := 4
	useSettings(t, Settings{
		CustomFieldsEnable:      true,
		CustomFieldsSelectedIDs: []int{1, 2},
		CustomFieldsWriteMode:   "append",
		OCR:                     OCRDefaults{LimitPages: &limit},
	})

	rec := postSettings(settingsTestRouter(), `{"tags_auto_create":true}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var answer struct {
		Settings Settings `json:"settings"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer))
	assert.True(t, answer.Settings.TagsAutoCreate)
	assert.True(t, answer.Settings.CustomFieldsEnable)
	assert.Equal(t, []int{1, 2}, answer.Settings.CustomFieldsSelectedIDs)
	assert.Equal(t, "append", answer.Settings.CustomFieldsWriteMode)
	require.NotNil(t, answer.Settings.OCR.LimitPages)
	assert.Equal(t, 4, *answer.Settings.OCR.LimitPages)

	for _, mode := range customFieldsWriteModes {
		rec := postSettings(settingsTestRouter(), fmt.Sprintf(`{"custom_fields_write_mode":%q}`, mode))
		assert.Equal(t, http.StatusOK, rec.Code, mode)
		assert.Equal(t, mode, currentSettings().CustomFieldsWriteMode)
	}

	rec = postSettings(settingsTestRouter(), `{"custom_fields_selected_ids":[]}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `[]`, string(readSettingsFile(t)["custom_fields_selected_ids"]), "an empty selection is [] for the web app, never null")
}

// Readers keep a slice they copied under the lock and use it afterwards.
// Run with -race: a writer must never write into memory a reader still has.
func TestSettingsWritersDoNotShareMemoryWithReaders(t *testing.T) {
	useTempSettingsDir(t, "")
	useSettings(t, Settings{CustomFieldsSelectedIDs: []int{1, 2, 3}, CustomFieldsWriteMode: "append"})
	router := settingsTestRouter()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			ids := customFieldIDsFor(nil)
			settingsMutex.RLock()
			live := settings.CustomFieldsSelectedIDs
			settingsMutex.RUnlock()
			sum := 0
			for _, id := range append(ids, live...) {
				sum += id
			}
			_ = sum
		}
	}()
	for i := 1; i <= 100; i++ {
		rec := postSettings(router, fmt.Sprintf(`{"custom_fields_selected_ids":[%d,%d,%d]}`, i, i+1, i+2))
		require.Equal(t, http.StatusOK, rec.Code)
	}
	close(stop)
	wg.Wait()
}

// readSettingsWithin fails the test when the settings cannot be read in the
// given time, which is what happens to the background pipeline when the
// settings lock is stuck.
func readSettingsWithin(t *testing.T, limit time.Duration, when string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = tagsAutoCreateEnabled()
		_ = customFieldIDsFor(nil)
		_ = (&App{}).effectiveOCRDefaults()
		_ = currentSettings()
	}()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("reading the settings blocked %s", when)
	}
}

// A client that starts a settings request and then goes silent must not
// freeze everything that reads the settings.
func TestStalledSettingsRequestDoesNotBlockReaders(t *testing.T) {
	useTempSettingsDir(t, "")
	useSettings(t, Settings{CustomFieldsSelectedIDs: []int{1}, CustomFieldsWriteMode: "append"})
	server := httptest.NewServer(settingsTestRouter())
	defer server.Close()

	// Headers, the first byte of a 1000-byte body, then nothing.
	conn, err := net.Dial("tcp", strings.TrimPrefix(server.URL, "http://"))
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write([]byte("POST /api/settings HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n{"))
	require.NoError(t, err)
	time.Sleep(200 * time.Millisecond) // let the handler start reading

	readSettingsWithin(t, 2*time.Second, "while a settings request was stalled in its body")

	// Other settings changes go through as well.
	on := true
	saved := make(chan error, 1)
	go func() {
		_, err := applySettingsUpdate(settingsUpdate{TagsAutoCreate: &on})
		saved <- err
	}()
	select {
	case err := <-saved:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("saving settings blocked behind the stalled request")
	}
}

// A client that asks for the settings and does not read the answer must not
// hold the lock either.
func TestSlowSettingsReaderDoesNotBlockWriters(t *testing.T) {
	useTempSettingsDir(t, "")
	// Large enough that the answer does not fit into the socket buffers.
	ids := make([]int, 400_000)
	for i := range ids {
		ids[i] = 1_000_000 + i
	}
	useSettings(t, Settings{CustomFieldsSelectedIDs: ids, CustomFieldsWriteMode: "append"})
	server := httptest.NewServer(settingsTestRouter())
	defer server.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(server.URL, "http://"))
	require.NoError(t, err)
	defer conn.Close()
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetReadBuffer(1024)
	}
	_, err = conn.Write([]byte("GET /api/settings HTTP/1.1\r\nHost: x\r\n\r\n"))
	require.NoError(t, err)
	time.Sleep(300 * time.Millisecond) // the handler is now stuck writing

	on := true
	saved := make(chan error, 1)
	go func() {
		_, err := applySettingsUpdate(settingsUpdate{TagsAutoCreate: &on})
		saved <- err
	}()
	select {
	case err := <-saved:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("saving settings blocked behind a client that does not read its answer")
	}
	readSettingsWithin(t, 2*time.Second, "after a save that had to pass a slow reader")
}

// The slow part of a change (here a mutation that blocks, in production the
// disk) runs without the lock readers need.
func TestSettingsReadersDoNotWaitForASaveInProgress(t *testing.T) {
	useTempSettingsDir(t, "")
	useSettings(t, Settings{CustomFieldsWriteMode: "append"})

	inside := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		_, err := updateSettings(func(next *Settings) error {
			close(inside)
			<-release
			next.TagsAutoCreate = true
			return nil
		})
		finished <- err
	}()

	<-inside
	readSettingsWithin(t, 2*time.Second, "while a settings change was in progress")
	assert.False(t, currentSettings().TagsAutoCreate, "the change is not visible before it is saved")

	close(release)
	require.NoError(t, <-finished)
	assert.True(t, currentSettings().TagsAutoCreate)
}

// An unreadable settings.json is kept under another name, because the next
// save replaces the file.
func TestUnreadableSettingsFileIsKept(t *testing.T) {
	const truncated = `{"custom_fields_enable": tr`
	useTempSettingsDir(t, truncated)
	useSettings(t, Settings{CustomFieldsSelectedIDs: []int{9}, TagsAutoCreate: true})
	t.Setenv("ENABLE_AUTO_CUSTOM_FIELDS", "")

	loadSettings()

	got := currentSettings()
	assert.Equal(t, Settings{CustomFieldsSelectedIDs: []int{}, CustomFieldsWriteMode: "append"}, got, "defaults, with nothing left over from before")

	kept, err := os.ReadFile(filepath.Join(configDir, settingsFile+".invalid"))
	require.NoError(t, err)
	assert.Equal(t, truncated, string(kept))
}
