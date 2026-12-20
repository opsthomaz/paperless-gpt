package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"paperless-gpt/ocr"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func coverageTestGlobals(t *testing.T) {
	t.Helper()
	prevComplete, prevFail, prevAuto, prevAutoTag := pdfOCRCompleteTag, failTag, autoOcrTag, autoTag
	t.Cleanup(func() {
		pdfOCRCompleteTag, failTag, autoOcrTag, autoTag = prevComplete, prevFail, prevAuto, prevAutoTag
	})
	pdfOCRCompleteTag = "gpt-ocr-complete"
	failTag = "gpt-failed"
	autoOcrTag = "gpt-ocr-auto"
	autoTag = "gpt-auto"
}

// Tag ids used by the coverage tests.
const (
	coverageTagComplete = 5
	coverageTagFail     = 6
	coverageTagTrigger  = 7
	coverageTagOther    = 8
)

func serveCoverageTags(env *testEnv) {
	env.setMockResponse("/api/tags/", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": []map[string]interface{}{
			{"id": coverageTagComplete, "name": "GPT-OCR-Complete"}, // case differs from the setting on purpose
			{"id": coverageTagFail, "name": "gpt-failed"},
			{"id": coverageTagTrigger, "name": "gpt-ocr-auto"},
			{"id": coverageTagOther, "name": "invoice"},
		}})
	})
}

// storeRun records a finished run with the given stored pages.
func storeRun(t *testing.T, db *gorm.DB, documentID int, run OCRRun, storedPages ...int) string {
	t.Helper()
	run.JobID = generateJobID()
	run.DocumentID = documentID
	if run.Trigger == "" {
		run.Trigger = "auto"
	}
	status := run.Status
	require.NoError(t, CreateOCRRun(db, &run))
	if status == "" {
		status = "completed"
	}
	require.NoError(t, db.Model(&OCRRun{}).Where("job_id = ?", run.JobID).Update("status", status).Error)
	for _, index := range storedPages {
		require.NoError(t, saveOCRPage(context.Background(), db, OCRPageResult{
			DocumentID: documentID, JobID: run.JobID, PageIndex: index, Text: fmt.Sprintf("text of page %d", index+1), Status: pageStatusOK,
		}))
	}
	return run.JobID
}

func storeLegacyPages(t *testing.T, db *gorm.DB, documentID, pages int) {
	t.Helper()
	for index := 0; index < pages; index++ {
		require.NoError(t, db.Exec(
			"INSERT INTO ocr_page_results (document_id, job_id, page_index, text, created_at, updated_at) VALUES (?, '', ?, ?, datetime('now'), datetime('now'))",
			documentID, index, "legacy text").Error)
	}
}

func intPtr(i int) *int { return &i }

// The statuses of the coverage check, one document each.
func TestCoverageStatuses(t *testing.T) {
	coverageTestGlobals(t)
	db := newPrivateTestDB(t)
	tags := coverageTags{complete: coverageTagComplete, fail: coverageTagFail, trigger: coverageTagTrigger}

	storeRun(t, db, 1, OCRRun{Complete: true, TotalPages: 3}, 0, 1, 2)
	storeLegacyPages(t, db, 2, 4)
	storeRun(t, db, 4, OCRRun{Status: "failed", TotalPages: 5, IncompleteReason: "2 of 5 pages transcribed; page 3 failed"}, 0, 1)
	storeRun(t, db, 5, OCRRun{Status: "failed", Error: "error downloading document images: 404"})
	storeRun(t, db, 6, OCRRun{Complete: true, TotalPages: 4}, 0, 1, 2, 3)
	storeLegacyPages(t, db, 7, 2)
	storeRun(t, db, 8, OCRRun{Complete: true, TotalPages: 2}, 0, 1)
	storeRun(t, db, 9, OCRRun{TotalPages: 10, LimitPages: 4, IncompleteReason: "limited to 4 of 10 pages"}, 0, 1, 2, 3)
	storeRun(t, db, 10, OCRRun{ProcessMode: "whole_pdf", Complete: true, TotalPages: 12}, 0)
	// An older complete run, then a newer failed one without pages: the
	// latest run WITH pages is what counts.
	storeRun(t, db, 11, OCRRun{Complete: true, TotalPages: 2, StartedAt: time.Now().Add(-time.Hour)}, 0, 1)
	storeRun(t, db, 11, OCRRun{Status: "failed", Error: "provider outage"})
	// Legacy rows next to a newer incomplete run: the run wins.
	storeLegacyPages(t, db, 12, 6)
	storeRun(t, db, 12, OCRRun{Status: "failed", TotalPages: 6, IncompleteReason: "1 of 6 pages transcribed; page 2 failed"}, 0)
	// A page stored for review only does not count.
	reviewJob := storeRun(t, db, 13, OCRRun{TotalPages: 2, IncompleteReason: "1 of 2 pages transcribed; page 2 failed"}, 0)
	require.NoError(t, saveOCRPage(context.Background(), db, OCRPageResult{DocumentID: 13, JobID: reviewJob, PageIndex: 1, Text: "garbage", Status: pageStatusReview}))
	require.NoError(t, db.Create(&OCRRequeue{DocumentID: 2, Classify: true}).Error)
	require.NoError(t, db.Create(&DocumentFailure{DocumentID: 14, Kind: failureKindOCR, Count: 3, LastError: "page 1 was refused"}).Error)

	store, err := loadCoverageStore(db)
	require.NoError(t, err)

	for _, tc := range []struct {
		name        string
		doc         coverageDocument
		status      string
		stored      int
		missing     bool
		reason      string
		completeTag bool
	}{
		{name: "every page stored", doc: coverageDocument{ID: 1, PageCount: intPtr(3), Tags: []int{coverageTagComplete}}, status: coverageComplete, stored: 3, completeTag: true},
		{name: "legacy rows, fewer than the PDF has pages", doc: coverageDocument{ID: 2, PageCount: intPtr(10), Tags: []int{coverageTagComplete}}, status: coverageLegacy, stored: 4, missing: true, completeTag: true},
		{name: "nothing stored", doc: coverageDocument{ID: 3, PageCount: intPtr(2)}, status: coverageNever, missing: true},
		{name: "a run with fewer pages than the PDF", doc: coverageDocument{ID: 4, PageCount: intPtr(5)}, status: coverageIncomplete, stored: 2, missing: true, reason: "2 of 5 pages transcribed; page 3 failed"},
		{name: "a failed run without pages", doc: coverageDocument{ID: 5, PageCount: intPtr(1)}, status: coverageFailed, missing: true, reason: "error downloading document images: 404"},
		{name: "complete by its run, but paperless-ngx counts more pages", doc: coverageDocument{ID: 6, PageCount: intPtr(6)}, status: coverageIncomplete, stored: 4, missing: true, reason: "the run stored 4 pages, paperless-ngx reports 6"},
		{name: "legacy rows for every page are still legacy", doc: coverageDocument{ID: 7, PageCount: intPtr(2)}, status: coverageLegacy, stored: 2},
		{name: "no page count from paperless-ngx: the run's count decides", doc: coverageDocument{ID: 8}, status: coverageComplete, stored: 2},
		{name: "cut by the page limit", doc: coverageDocument{ID: 9, PageCount: intPtr(10)}, status: coverageIncomplete, stored: 4, missing: true, reason: "limited to 4 of 10 pages"},
		{name: "whole_pdf stores one result for all pages", doc: coverageDocument{ID: 10, PageCount: intPtr(12)}, status: coverageComplete, stored: 12},
		{name: "the latest run with pages counts, not a later failed one", doc: coverageDocument{ID: 11, PageCount: intPtr(2)}, status: coverageComplete, stored: 2},
		{name: "a run outranks legacy rows", doc: coverageDocument{ID: 12, PageCount: intPtr(6)}, status: coverageIncomplete, stored: 1, missing: true, reason: "1 of 6 pages transcribed; page 2 failed"},
		{name: "a page held for review is not stored", doc: coverageDocument{ID: 13, PageCount: intPtr(2)}, status: coverageIncomplete, stored: 1, missing: true, reason: "1 of 2 pages transcribed; page 2 failed"},
		{name: "fail tag without any run", doc: coverageDocument{ID: 14, PageCount: intPtr(3), Tags: []int{coverageTagFail}}, status: coverageFailed, missing: true, reason: "page 1 was refused"},
		{name: "fail tag on an incomplete run", doc: coverageDocument{ID: 4, PageCount: intPtr(5), Tags: []int{coverageTagFail}}, status: coverageFailed, stored: 2, missing: true, reason: "2 of 5 pages transcribed; page 3 failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := store.coverageFor(tc.doc, tags)
			assert.Equal(t, tc.status, entry.Status)
			assert.Equal(t, tc.stored, entry.StoredPages)
			assert.Equal(t, tc.missing, entry.PagesMissing)
			assert.Equal(t, tc.reason, entry.Reason)
			assert.Equal(t, tc.completeTag, entry.CompleteTag)
		})
	}

	t.Run("a pending re-transcription request is shown", func(t *testing.T) {
		entry := store.coverageFor(coverageDocument{ID: 2, PageCount: intPtr(10), Tags: []int{coverageTagTrigger}}, tags)
		require.NotNil(t, entry.RequeueClassify)
		assert.True(t, *entry.RequeueClassify)
		assert.True(t, entry.Queued)
	})
}

// The coverage endpoint covers a library of 311 documents with a few list
// requests, not one request per document.
func TestCoverageEndpoint_ListsTheLibraryInAFewRequests(t *testing.T) {
	coverageTestGlobals(t)
	env := newTestEnv(t)
	defer env.teardown()
	serveCoverageTags(env)
	db := newPrivateTestDB(t)

	const total = 311
	listRequests := 0
	env.setMockResponse("/api/documents/", func(w http.ResponseWriter, r *http.Request) {
		listRequests++
		assert.Equal(t, "id,title,tags,page_count", r.URL.Query().Get("fields"), "only the needed fields are asked for")
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		size, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
		require.Positive(t, page)
		require.Positive(t, size)
		var results []map[string]interface{}
		for id := (page-1)*size + 1; id <= min(page*size, total); id++ {
			doc := map[string]interface{}{"id": id, "title": fmt.Sprintf("Document %d", id), "tags": []int{coverageTagOther}, "page_count": 3}
			switch id {
			case 1:
				doc["tags"] = []int{coverageTagComplete, coverageTagOther}
			case 2:
				doc["page_count"] = 10
				doc["tags"] = []int{coverageTagComplete}
			case 3:
				doc["page_count"] = nil
			}
			results = append(results, doc)
		}
		var next interface{}
		if page*size < total {
			next = fmt.Sprintf("http://paperless/api/documents/?page=%d", page+1)
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"count": total, "next": next, "results": results})
	})

	storeRun(t, db, 1, OCRRun{Complete: true, TotalPages: 3}, 0, 1, 2)
	storeLegacyPages(t, db, 2, 4)

	gin.SetMode(gin.TestMode)
	app := &App{Client: env.client, Database: db}
	router := gin.New()
	router.GET("/api/ocr/coverage", app.ocrCoverageHandler)
	before := env.requestCount
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/ocr/coverage", nil))

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, 4, listRequests, "311 documents in pages of 100")
	assert.LessOrEqual(t, env.requestCount-before, 6, "a handful of requests to paperless-ngx, whatever the number of documents")

	var resp struct {
		Documents    []coverageEntry `json:"documents"`
		Total        int             `json:"total"`
		Summary      map[string]int  `json:"summary"`
		PagesMissing int             `json:"pages_missing"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, total, resp.Total)
	require.Len(t, resp.Documents, total)
	assert.Equal(t, 1, resp.Summary[coverageComplete])
	assert.Equal(t, 1, resp.Summary[coverageLegacy])
	assert.Equal(t, total-2, resp.Summary[coverageNever])

	first, second, third := resp.Documents[0], resp.Documents[1], resp.Documents[2]
	assert.Equal(t, coverageComplete, first.Status)
	assert.True(t, first.CompleteTag, "the complete tag is found although its case differs from the setting")
	assert.Equal(t, coverageLegacy, second.Status)
	assert.Equal(t, 4, second.StoredPages)
	require.NotNil(t, second.PageCount)
	assert.Equal(t, 10, *second.PageCount)
	assert.True(t, second.PagesMissing, "4 legacy pages of 10: the case the check exists for")
	assert.True(t, second.CompleteTag, "marked complete in paperless-ngx although pages are missing")
	assert.Nil(t, third.PageCount)
	assert.False(t, third.PagesMissing, "without a page count nothing is claimed to be missing")
}

// --- re-transcription queue -----------------------------------------------

func retranscribeRouter(app *App) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/api/ocr/retranscribe", app.retranscribeHandler)
	router.POST("/api/documents/:id/ocr/apply", app.applyOCRRunHandler)
	return router
}

func postTo(router *gin.Engine, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

// Queueing a re-transcription takes the complete tag (and a fail tag) off,
// puts the trigger tag on, stores the decision about metadata, and starts
// the document's failure count afresh.
func TestRetranscribe_QueuesWithTheRightTagsAndStoresTheDecision(t *testing.T) {
	coverageTestGlobals(t)
	db := newPrivateTestDB(t)
	client := &recordingClient{taggedDocuments: map[string][]Document{"any": {
		{ID: 401, Title: "Incomplete", Tags: []string{"gpt-ocr-complete", "invoice"}},
		{ID: 402, Title: "Failed", Tags: []string{"gpt-failed"}},
	}}}
	app := &App{Client: client, Database: db, ocrProvider: &scriptedPageProvider{}, pdfOCRTagging: true, pdfOCRCompleteTag: "gpt-ocr-complete"}
	app.recordDocumentFailure(failureKindOCR, 402, "", errors.New("earlier failure"))
	app.recordDocumentFailure(failureKindOCR, 402, "", errors.New("earlier failure"))
	router := retranscribeRouter(app)

	w := postTo(router, "/api/ocr/retranscribe", `{"document_ids": [401, 402, 401], "classify": false}`)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp struct {
		Queued  int                  `json:"queued"`
		Results []retranscribeResult `json:"results"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, 2, resp.Queued, "a document named twice is queued once")

	require.Len(t, client.calls, 2)
	for _, call := range client.calls {
		assert.Equal(t, []string{"gpt-ocr-auto"}, call.AddTags, "the OCR trigger tag is added")
		assert.Contains(t, call.RemoveTags, "gpt-ocr-complete", "the loop skips a document that carries the complete tag")
		assert.Contains(t, call.RemoveTags, "gpt-failed")
		assert.Empty(t, call.SuggestedContent, "queueing changes no content")
	}
	for _, id := range []int{401, 402} {
		requeue := lookupOCRRequeue(db, id)
		require.NotNil(t, requeue, "the request is stored in the database and survives a restart")
		assert.False(t, requeue.Classify)
	}
	assert.Equal(t, 1, app.recordDocumentFailure(failureKindOCR, 402, "", errors.New("new failure")), "the failure count starts afresh")

	t.Run("a second request replaces the decision", func(t *testing.T) {
		w := postTo(router, "/api/ocr/retranscribe", `{"document_ids": [401], "classify": true}`)
		require.Equal(t, http.StatusOK, w.Code)
		assert.True(t, lookupOCRRequeue(db, 401).Classify)
	})

	t.Run("classify must be given", func(t *testing.T) {
		w := postTo(router, "/api/ocr/retranscribe", `{"document_ids": [401]}`)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("a document that cannot be queued is reported and leaves no request behind", func(t *testing.T) {
		w := postTo(router, "/api/ocr/retranscribe", `{"document_ids": [401, 499], "classify": true}`)
		assert.Equal(t, http.StatusMultiStatus, w.Code)
		assert.Nil(t, lookupOCRRequeue(db, 499))
	})

	t.Run("a failed tag update leaves no request behind", func(t *testing.T) {
		client.updateErr = errors.New("paperless-ngx is down")
		client.failAfterNCalls = 1
		w := postTo(router, "/api/ocr/retranscribe", `{"document_ids": [402], "classify": true}`)
		assert.Equal(t, http.StatusBadGateway, w.Code)
		assert.Nil(t, lookupOCRRequeue(db, 402), "without the trigger tag nothing would serve the request")
	})
}

// With the real client the tags end up as intended in paperless-ngx.
func TestRetranscribe_TagsInPaperless(t *testing.T) {
	coverageTestGlobals(t)
	env := newTestEnv(t)
	defer env.teardown()
	serveCoverageTags(env)
	db := newPrivateTestDB(t)

	const documentID = 451
	var patched map[string]interface{}
	env.setMockResponse(fmt.Sprintf("/api/documents/%d/", documentID), func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			body, _ := io.ReadAll(r.Body)
			require.NoError(t, json.Unmarshal(body, &patched))
			_, _ = w.Write(body)
			return
		}
		_ = json.NewEncoder(w).Encode(GetDocumentApiResponse{ID: documentID, Title: "Scan", Content: "four pages of text", Tags: []int{coverageTagComplete, coverageTagOther}})
	})
	env.currentTags[documentID] = []int{coverageTagComplete, coverageTagOther}

	app := &App{Client: env.client, Database: db, ocrProvider: &scriptedPageProvider{}, pdfOCRTagging: true, pdfOCRCompleteTag: pdfOCRCompleteTag}
	w := postTo(retranscribeRouter(app), "/api/ocr/retranscribe", fmt.Sprintf(`{"document_ids": [%d], "classify": true}`, documentID))

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NotNil(t, patched, "the document is patched")
	assert.ElementsMatch(t, []interface{}{float64(coverageTagOther), float64(coverageTagTrigger)}, patched["tags"],
		"the complete tag is gone, the trigger tag is on, other tags stay")
	assert.NotContains(t, patched, "content", "the document's text is not touched")
	assert.True(t, lookupOCRRequeue(db, documentID).Classify)
}

// --- applying a run from the UI -------------------------------------------

// "Apply text" writes a run's text only when the run holds every page of the
// document.
func TestApplyOCRRun_RefusesAnIncompleteRun(t *testing.T) {
	coverageTestGlobals(t)
	db := newPrivateTestDB(t)
	client := &recordingClient{taggedDocuments: map[string][]Document{"any": {{ID: 501, Title: "Scan", Content: "old tesseract text"}}}}
	app := &App{Client: client, Database: db, pdfOCRTagging: true, pdfOCRCompleteTag: "gpt-ocr-complete"}
	router := retranscribeRouter(app)
	jobID := storeRun(t, db, 501, OCRRun{Trigger: "manual", TotalPages: 3, IncompleteReason: "2 of 3 pages transcribed; page 3 failed"}, 0, 1)

	w := postTo(router, "/api/documents/501/ocr/apply", fmt.Sprintf(`{"job_id": %q}`, jobID))

	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "2 of 3 pages transcribed")
	assert.Empty(t, client.calls, "paperless-ngx is left untouched")

	t.Run("a limited run is refused as well", func(t *testing.T) {
		limited := storeRun(t, db, 501, OCRRun{Trigger: "manual", TotalPages: 10, LimitPages: 4, IncompleteReason: "limited to 4 of 10 pages"}, 0, 1, 2, 3)
		w := postTo(router, "/api/documents/501/ocr/apply", fmt.Sprintf(`{"job_id": %q}`, limited))
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Empty(t, client.calls)
	})

	t.Run("a run of another document is not found", func(t *testing.T) {
		w := postTo(router, "/api/documents/502/ocr/apply", fmt.Sprintf(`{"job_id": %q}`, jobID))
		assert.Equal(t, http.StatusNotFound, w.Code)
		assert.Empty(t, client.calls)
	})

	t.Run("the job id is required", func(t *testing.T) {
		w := postTo(router, "/api/documents/501/ocr/apply", `{}`)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("an edit for a page the document does not have is refused", func(t *testing.T) {
		w := postTo(router, "/api/documents/501/ocr/apply", fmt.Sprintf(`{"job_id": %q, "pages": [{"page_index": 3, "text": "a fourth page"}]}`, jobID))
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Empty(t, client.calls)
	})

	// The reviewer types the missing page: the run is complete and applied.
	t.Run("completing the run by hand makes it applicable", func(t *testing.T) {
		w := postTo(router, "/api/documents/501/ocr/apply", fmt.Sprintf(`{"job_id": %q, "pages": [{"page_index": 2, "text": "typed text of page 3"}]}`, jobID))

		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Len(t, client.calls, 1)
		got := client.calls[0]
		assert.Equal(t, "text of page 1\n\ntext of page 2\n\ntyped text of page 3", got.SuggestedContent)
		assert.Equal(t, []string{"gpt-ocr-complete"}, got.AddTags)
		run, err := GetOCRRunByJobID(db, jobID)
		require.NoError(t, err)
		assert.True(t, run.Complete)
		assert.True(t, run.Applied)
		assert.Empty(t, run.IncompleteReason)
		pages, err := storedOCRPages(db, 501, jobID)
		require.NoError(t, err)
		assert.Equal(t, pageStatusManual, pages[2].Status)
	})
}

func TestApplyOCRRun_CompleteRun(t *testing.T) {
	coverageTestGlobals(t)
	db := newPrivateTestDB(t)
	client := &recordingClient{taggedDocuments: map[string][]Document{"any": {{ID: 511, Title: "Scan", Content: "old"}}}}
	app := &App{Client: client, Database: db, pdfOCRTagging: true, pdfOCRCompleteTag: "gpt-ocr-complete"}
	jobID := storeRun(t, db, 511, OCRRun{Trigger: "manual", Complete: true, TotalPages: 2}, 0, 1)

	w := postTo(retranscribeRouter(app), "/api/documents/511/ocr/apply", fmt.Sprintf(`{"job_id": %q, "pages": [{"page_index": 0, "text": "corrected page 1"}]}`, jobID))

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Len(t, client.calls, 1)
	assert.Equal(t, "corrected page 1\n\ntext of page 2", client.calls[0].SuggestedContent, "the reviewer's edit is what is written")
	assert.Equal(t, []string{"gpt-ocr-complete"}, client.calls[0].AddTags)
}

// --- single-page re-OCR ---------------------------------------------------

// Re-OCR of one page renders that page only, and a rejected answer is held
// for review instead of counting as the page.
func TestReOCRPage(t *testing.T) {
	coverageTestGlobals(t)
	db := newPrivateTestDB(t)
	var rendered []int
	client := &fakeSourceClient{source: func() *fakePageSource {
		return &fakePageSource{pages: 41, checksum: "long-scan", onRender: func(index int) { rendered = append(rendered, index) }}
	}}
	provider := &scriptedPageProvider{}
	app := &App{Client: client, Database: db, ocrProvider: provider}
	jobID := storeRun(t, db, 601, OCRRun{Trigger: "manual", TotalPages: 41}, 0, 1)

	result, err := app.reOCRPage(context.Background(), 601, 7, jobID)

	require.NoError(t, err)
	assert.Equal(t, pageText(8), result.Text)
	assert.Equal(t, []int{7}, rendered, "only the requested page of the 41 is rendered")
	require.Len(t, client.opened, 1)
	assert.True(t, client.opened[0].closed.Load(), "the source is released")
	pages, err := storedOCRPages(db, 601, jobID)
	require.NoError(t, err)
	assert.Equal(t, pageStatusOK, pages[7].Status)

	t.Run("a degenerate answer is returned for review but does not count as stored", func(t *testing.T) {
		provider.answer = func(int, int) (*ocr.OCRResult, error) {
			return nil, &ocr.DegenerateOutputError{Reason: ocr.DegenerateReasonRepetition, Result: &ocr.OCRResult{Text: "loop loop loop"}}
		}
		result, err := app.reOCRPage(context.Background(), 601, 9, jobID)
		require.NoError(t, err)
		assert.Equal(t, "loop loop loop", result.Text, "the reviewer sees what the model wrote")
		pages, err := storedOCRPages(db, 601, jobID)
		require.NoError(t, err)
		assert.NotContains(t, pages, 9, "held for review, not a stored page")
	})

	t.Run("a page that does not exist is refused", func(t *testing.T) {
		_, err := app.reOCRPage(context.Background(), 601, 41, jobID)
		assert.ErrorIs(t, err, errReOCRPageUnavailable)
	})
}

// With the real client, re-OCR of one page leaves no rendered page behind
// for a later run to reuse.
func TestReOCRPage_LeavesNoPageImagesBehind(t *testing.T) {
	env := newTestEnv(t)
	defer env.teardown()
	pdf, err := os.ReadFile("tests/pdf/five-pager.pdf")
	require.NoError(t, err)
	const documentID = 611
	env.setMockResponse(fmt.Sprintf("/api/documents/%d/download/", documentID), func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(pdf)
	})
	cache := t.TempDir()
	env.client.CacheFolder = cache
	provider := &imageHashProvider{}
	app := &App{Client: env.client, Database: newPrivateTestDB(t), ocrProvider: provider}

	result, err := app.reOCRPage(context.Background(), documentID, 2, "")

	require.NoError(t, err)
	assert.Equal(t, pageText(3), result.Text)
	assert.Len(t, provider.hashes, 1, "one vision call for one page")
	var leftovers []string
	require.NoError(t, filepath.Walk(cache, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			leftovers = append(leftovers, path)
		}
		return nil
	}))
	assert.Empty(t, leftovers, "no page image and no source file stays in the cache")
}
