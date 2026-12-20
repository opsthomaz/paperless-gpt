package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// resetOCRJobQueue empties the package-level job queue and job store, now and
// when the test ends.
func resetOCRJobQueue(t *testing.T) {
	t.Helper()
	reset := func() {
		for {
			select {
			case <-jobQueue:
				continue
			default:
			}
			break
		}
		jobStore.Lock()
		jobStore.jobs = make(map[string]*Job)
		jobStore.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

type submitResponse struct {
	JobID         string `json:"job_id"`
	AlreadyQueued bool   `json:"already_queued"`
	Error         string `json:"error"`
}

func ocrJobTestRouter(t *testing.T) (*App, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	resetOCRJobQueue(t)
	app := &App{Client: &mockPaperlessClient{}, Database: newPrivateTestDB(t)}
	router := gin.New()
	router.POST("/api/documents/:id/ocr", app.submitOCRJobHandler)
	router.POST("/api/ocr/jobs/:job_id/stop", app.stopOCRJobHandler)
	return app, router
}

func postOCRJobJSON(t *testing.T, router *gin.Engine, path, body string) (*httptest.ResponseRecorder, submitResponse) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	var resp submitResponse
	if w.Body.Len() > 0 {
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
	}
	return w, resp
}

// A second request for a document that already has a job waiting gets that
// job back: no duplicate is queued, however often it is asked for.
func TestOCRJobQueue_DuplicatesAreCoalesced(t *testing.T) {
	_, router := ocrJobTestRouter(t)

	w, first := postOCRJobJSON(t, router, "/api/documents/301/ocr", `{"process_mode": "image"}`)
	require.Equal(t, http.StatusAccepted, w.Code)
	require.NotEmpty(t, first.JobID)
	assert.False(t, first.AlreadyQueued)

	for i := 0; i < 100; i++ {
		w, again := postOCRJobJSON(t, router, "/api/documents/301/ocr", `{"process_mode": "image"}`)
		require.Equal(t, http.StatusAccepted, w.Code)
		assert.Equal(t, first.JobID, again.JobID, "the waiting job is returned")
		assert.True(t, again.AlreadyQueued)
	}
	assert.Len(t, jobQueue, 1, "one job in the queue for one document")
	assert.Len(t, jobStore.GetAllJobs(), 1)

	// Another document is not affected.
	w, other := postOCRJobJSON(t, router, "/api/documents/302/ocr", `{"process_mode": "image"}`)
	require.Equal(t, http.StatusAccepted, w.Code)
	assert.NotEqual(t, first.JobID, other.JobID)
	assert.Len(t, jobQueue, 2)
}

// A document whose automatic run is in progress does not get a manual run on
// top of it.
func TestOCRJobQueue_RunningAutomaticJobCountsAsDuplicate(t *testing.T) {
	_, router := ocrJobTestRouter(t)
	jobStore.addJob(&Job{ID: "auto-run", DocumentID: 303, Status: "in_progress", CreatedAt: time.Now(), UpdatedAt: time.Now()})

	w, resp := postOCRJobJSON(t, router, "/api/documents/303/ocr", `{}`)

	require.Equal(t, http.StatusAccepted, w.Code)
	assert.Equal(t, "auto-run", resp.JobID)
	assert.True(t, resp.AlreadyQueued)
	assert.Empty(t, jobQueue)
}

// With the queue full the handler answers at once instead of blocking.
func TestOCRJobQueue_FullQueueDoesNotBlockTheHandler(t *testing.T) {
	_, router := ocrJobTestRouter(t)
	for i := 0; i < cap(jobQueue); i++ {
		w, _ := postOCRJobJSON(t, router, fmt.Sprintf("/api/documents/%d/ocr", 1000+i), `{}`)
		require.Equal(t, http.StatusAccepted, w.Code)
	}
	require.Len(t, jobQueue, cap(jobQueue))
	storedBefore := len(jobStore.GetAllJobs())

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w, _ := postOCRJobJSON(t, router, "/api/documents/9999/ocr", `{}`)
		done <- w
	}()

	select {
	case w := <-done:
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Equal(t, "30", w.Header().Get("Retry-After"))
		assert.Contains(t, w.Body.String(), "queue is full")
	case <-time.After(2 * time.Second):
		t.Fatal("the handler blocked on a full queue")
	}
	assert.Len(t, jobStore.GetAllJobs(), storedBefore, "the rejected job is not left in the store")
}

// A job that is still waiting can be stopped; no worker starts it afterwards.
func TestOCRJobQueue_PendingJobCanBeCancelled(t *testing.T) {
	app, router := ocrJobTestRouter(t)
	var ocrCalls atomic.Int32
	app.docProcessor = nil

	w, resp := postOCRJobJSON(t, router, "/api/documents/304/ocr", `{}`)
	require.Equal(t, http.StatusAccepted, w.Code)

	w, _ = postOCRJobJSON(t, router, "/api/ocr/jobs/"+resp.JobID+"/stop", "")
	require.Equal(t, http.StatusNoContent, w.Code, "a waiting job can be stopped")

	job, exists := jobStore.getJob(resp.JobID)
	require.True(t, exists)
	assert.Equal(t, "cancelled", job.Status)
	run, err := GetOCRRunByJobID(app.Database, resp.JobID)
	require.NoError(t, err)
	assert.Equal(t, "cancelled", run.Status)

	// The worker takes the job off the queue and drops it without running OCR.
	app.ocrProvider = &scriptedPageProvider{answer: nil}
	app.Client = &fakeSourceClient{source: func() *fakePageSource {
		ocrCalls.Add(1)
		return &fakePageSource{pages: 1}
	}}
	queued := <-jobQueue
	processJob(app, queued)
	assert.Zero(t, ocrCalls.Load(), "a cancelled job is never started")
	job, _ = jobStore.getJob(resp.JobID)
	assert.Equal(t, "cancelled", job.Status)

	// Stopping it again, or an unknown job, is a 404.
	w, _ = postOCRJobJSON(t, router, "/api/ocr/jobs/"+resp.JobID+"/stop", "")
	assert.Equal(t, http.StatusNotFound, w.Code)
	w, _ = postOCRJobJSON(t, router, "/api/ocr/jobs/no-such-job/stop", "")
	assert.Equal(t, http.StatusNotFound, w.Code)

	// The document is free for a new run.
	app.Client = &mockPaperlessClient{}
	w, next := postOCRJobJSON(t, router, "/api/documents/304/ocr", `{}`)
	require.Equal(t, http.StatusAccepted, w.Code)
	assert.NotEqual(t, resp.JobID, next.JobID)
	assert.False(t, next.AlreadyQueued)
}

// A running job is still stopped through its context.
func TestOCRJobQueue_RunningJobCanBeCancelled(t *testing.T) {
	app, router := ocrJobTestRouter(t)
	provider := &scriptedPageProvider{delay: 5 * time.Second}
	app.ocrProvider = provider
	app.ocrProcessMode = "image"
	app.Client = &fakeSourceClient{source: func() *fakePageSource { return &fakePageSource{pages: 3, checksum: "running-job"} }}

	jobID, duplicate, err := app.submitOCRJob(305, "Document 305", OCROptions{ProcessMode: "image", PromptOverride: "OCR"})
	require.NoError(t, err)
	require.False(t, duplicate)

	finished := make(chan struct{})
	go func() {
		processJob(app, <-jobQueue)
		close(finished)
	}()
	require.Eventually(t, func() bool { return len(provider.calledPages()) > 0 }, 2*time.Second, 5*time.Millisecond)

	w, _ := postOCRJobJSON(t, router, "/api/ocr/jobs/"+jobID+"/stop", "")
	require.Equal(t, http.StatusNoContent, w.Code)

	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("the running job did not stop")
	}
	job, _ := jobStore.getJob(jobID)
	assert.Equal(t, "cancelled", job.Status)
	run, err := GetOCRRunByJobID(app.Database, jobID)
	require.NoError(t, err)
	assert.Equal(t, "cancelled", run.Status)
	assert.False(t, run.Complete)
}

// A manual run that does not cover the document is recorded as such.
func TestOCRJob_ManualRunRecordsIncompleteness(t *testing.T) {
	app, _ := ocrJobTestRouter(t)
	app.ocrProvider = &scriptedPageProvider{}
	app.ocrProcessMode = "image"
	app.Client = &fakeSourceClient{source: func() *fakePageSource { return &fakePageSource{pages: 6, checksum: "manual-limited"} }}

	jobID, _, err := app.submitOCRJob(306, "Document 306", OCROptions{ProcessMode: "image", PromptOverride: "OCR", LimitPages: 2})
	require.NoError(t, err)
	processJob(app, <-jobQueue)

	run, err := GetOCRRunByJobID(app.Database, jobID)
	require.NoError(t, err)
	assert.Equal(t, "completed", run.Status)
	assert.False(t, run.Complete)
	assert.Equal(t, "limited to 2 of 6 pages", run.IncompleteReason)
	assert.Equal(t, 6, run.TotalPages)
	assert.Equal(t, 2, run.PagesStored)
}

func TestCancelRunningOCRJobs_CancelsEveryRunningJob(t *testing.T) {
	jobCancellersMu.Lock()
	saved := jobCancellers
	jobCancellers = make(map[string]context.CancelFunc)
	jobCancellersMu.Unlock()
	t.Cleanup(func() {
		jobCancellersMu.Lock()
		jobCancellers = saved
		jobCancellersMu.Unlock()
	})

	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelA()
	defer cancelB()
	jobCancellersMu.Lock()
	jobCancellers["a"] = cancelA
	jobCancellers["b"] = cancelB
	jobCancellersMu.Unlock()

	assert.Equal(t, 2, cancelRunningOCRJobs())
	assert.ErrorIs(t, ctxA.Err(), context.Canceled)
	assert.ErrorIs(t, ctxB.Err(), context.Canceled)
}
