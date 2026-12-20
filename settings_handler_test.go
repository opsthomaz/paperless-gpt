package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Saving settings reads the request before it takes the settings lock, so a
// client that never finishes its request cannot stop document processing.
func TestUpdateSettingsHandler_DoesNotHoldTheLockWhileReadingTheBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	app := &App{}
	bodyReader, bodyWriter := io.Pipe()
	recorder := httptest.NewRecorder()
	ginContext, _ := gin.CreateTestContext(recorder)
	ginContext.Request = httptest.NewRequest(http.MethodPost, "/api/settings", bodyReader)
	ginContext.Request.Header.Set("Content-Type", "application/json")

	done := make(chan struct{})
	go func() {
		defer close(done)
		app.updateSettingsHandler(ginContext)
	}()

	// The body has not arrived. Processing must still be able to read the
	// settings.
	_, _ = bodyWriter.Write([]byte(`{"custom_fields_`))
	deadline := time.Now().Add(2 * time.Second)
	acquired := false
	for time.Now().Before(deadline) && !acquired {
		time.Sleep(20 * time.Millisecond)
		if settingsMutex.TryRLock() {
			settingsMutex.RUnlock()
			acquired = true
		}
	}
	// Give a handler that locks first the time to do so, then look again.
	time.Sleep(100 * time.Millisecond)
	stillFree := settingsMutex.TryRLock()
	if stillFree {
		settingsMutex.RUnlock()
	}

	// End the request with an invalid body: nothing is saved.
	_ = bodyWriter.CloseWithError(io.ErrUnexpectedEOF)
	<-done
	assert.True(t, acquired && stillFree, "the settings lock was held while the request body was being read")
	assert.Equal(t, http.StatusBadRequest, recorder.Code)
	var body map[string]interface{}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
}
