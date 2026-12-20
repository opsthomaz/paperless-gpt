package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"text/template"
	"time"

	"paperless-gpt/internal/llmerrors"
	"paperless-gpt/ocr"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ocrQueueTestGlobals sets the tags and limits the background tests rely on.
func ocrQueueTestGlobals(t *testing.T) {
	t.Helper()
	prevFailTag, prevAutoOcrTag, prevAutoTag := failTag, autoOcrTag, autoTag
	prevMaxRetries, prevChaining, prevSkipDocs := ocrMaxRetries, autoOcrThenClassify, ocrSkipFailedDocuments
	prevSkipPages, prevAction := ocrSkipFailedPages, ocrDegeneratePageAction
	t.Cleanup(func() {
		failTag, autoOcrTag, autoTag = prevFailTag, prevAutoOcrTag, prevAutoTag
		ocrMaxRetries, autoOcrThenClassify, ocrSkipFailedDocuments = prevMaxRetries, prevChaining, prevSkipDocs
		ocrSkipFailedPages, ocrDegeneratePageAction = prevSkipPages, prevAction
	})
	failTag = "paperless-gpt-failed"
	autoOcrTag = "paperless-gpt-ocr-auto"
	autoTag = "paperless-gpt-auto"
	ocrMaxRetries = 3
	autoOcrThenClassify = false
	ocrSkipFailedDocuments = false
	ocrSkipFailedPages = false
	ocrDegeneratePageAction = degeneratePageActionFail
}

func ocrQueueDoc(id int) Document {
	return Document{ID: id, Title: fmt.Sprintf("Document %d", id), Content: "old tesseract text", Tags: []string{autoOcrTag}}
}

// --- persisted failure counts ---------------------------------------------

// The failure count survives a restart: a document that failed twice before
// the restart is given up on at its next failure, not three failures later.
func TestOCRFailureCountSurvivesRestart(t *testing.T) {
	ocrQueueTestGlobals(t)
	db := newPrivateTestDB(t)
	client := &recordingClient{taggedDocuments: map[string][]Document{autoOcrTag: {ocrQueueDoc(31)}}}
	processor := &mockDocumentProcessor{mockErr: errors.New("pdf is broken")}

	beforeRestart := &App{Client: client, docProcessor: processor, Database: db}
	for round := 1; round <= 2; round++ {
		_, err := beforeRestart.processAutoOcrTagDocuments(context.Background())
		require.Error(t, err)
	}
	require.Empty(t, client.calls)

	// A new process: nothing in memory, the same database.
	afterRestart := &App{Client: client, docProcessor: processor, Database: db}
	_, err := afterRestart.processAutoOcrTagDocuments(context.Background())

	assert.NoError(t, err, "the document is given up on and taken out of the queue")
	require.Len(t, client.calls, 1, "the third failure overall applies the fail tag")
	assert.Equal(t, []string{autoOcrTag}, client.calls[0].RemoveTags)
	assert.Equal(t, []string{failTag}, client.calls[0].SuggestedTags)

	var remaining int64
	require.NoError(t, db.Model(&DocumentFailure{}).Where("document_id = ?", 31).Count(&remaining).Error)
	assert.Zero(t, remaining, "the count is cleared once the document left the queue")
}

func TestDocumentFailureCount(t *testing.T) {
	db := newPrivateTestDB(t)
	app := &App{Database: db}
	cause := errors.New("page 3 was refused")

	t.Run("counts per document and queue", func(t *testing.T) {
		assert.Equal(t, 1, app.recordDocumentFailure(failureKindOCR, 40, "file-a", cause))
		assert.Equal(t, 2, app.recordDocumentFailure(failureKindOCR, 40, "file-a", cause))
		assert.Equal(t, 1, app.recordDocumentFailure(failureKindSuggestion, 40, "", cause), "the queues count separately")
		assert.Equal(t, 1, app.recordDocumentFailure(failureKindOCR, 41, "file-a", cause), "documents count separately")

		var row DocumentFailure
		require.NoError(t, db.Where("document_id = ? AND kind = ?", 40, failureKindOCR).First(&row).Error)
		assert.Equal(t, "page 3 was refused", row.LastError, "the reason is stored")
	})

	t.Run("a success resets the count", func(t *testing.T) {
		app.resetDocumentFailures(failureKindOCR, 40)
		assert.Equal(t, 1, app.recordDocumentFailure(failureKindOCR, 40, "file-a", cause))
	})

	t.Run("a changed file starts a new count", func(t *testing.T) {
		assert.Equal(t, 1, app.recordDocumentFailure(failureKindOCR, 42, "file-a", cause))
		assert.Equal(t, 2, app.recordDocumentFailure(failureKindOCR, 42, "file-a", cause))
		assert.Equal(t, 1, app.recordDocumentFailure(failureKindOCR, 42, "file-b", cause), "failures of the old file do not carry over")
		assert.Equal(t, 2, app.recordDocumentFailure(failureKindOCR, 42, "file-b", cause))
		assert.Equal(t, 3, app.recordDocumentFailure(failureKindOCR, 42, "", cause), "an unknown checksum is not a change")
	})

	t.Run("without a database the count is kept in memory", func(t *testing.T) {
		memory := &App{}
		assert.Equal(t, 1, memory.recordDocumentFailure(failureKindOCR, 43, "", cause))
		assert.Equal(t, 2, memory.recordDocumentFailure(failureKindOCR, 43, "", cause))
		memory.resetDocumentFailures(failureKindOCR, 43)
		assert.Equal(t, 1, memory.recordDocumentFailure(failureKindOCR, 43, "", cause))
	})
}

// The suggestion queue's count is persisted the same way.
func TestSuggestionFailureCountSurvivesRestart(t *testing.T) {
	ocrQueueTestGlobals(t)
	prevMax := autoTagMaxRetries
	t.Cleanup(func() { autoTagMaxRetries = prevMax })
	autoTagMaxRetries = 3
	db := newPrivateTestDB(t)
	client := &recordingClient{
		taggedDocuments: map[string][]Document{autoTag: {{ID: 51, Title: "Broken Doc", Tags: []string{autoTag}}}},
		getAllTagsErr:   errors.New("exceeds the available context size"),
	}

	for round := 1; round <= 2; round++ {
		_, err := (&App{Client: client, Database: db}).processAutoTagDocuments(context.Background())
		require.Error(t, err)
	}
	require.Empty(t, client.calls)

	_, err := (&App{Client: client, Database: db}).processAutoTagDocuments(context.Background())
	assert.NoError(t, err)
	require.Len(t, client.calls, 1)
	assert.Equal(t, []string{failTag}, client.calls[0].SuggestedTags)
}

// --- failures that are not about the document -----------------------------

// No credit, a bad key, a usage or rate limit, a service that is down: none
// of them may count against a document or fail-tag it, however often it
// happens and whatever OCR_SKIP_FAILED_DOCUMENTS says.
func TestOCRQueue_ProviderOutageNeverCountsOrFailTags(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "no credit", err: fmt.Errorf("error performing OCR for document 61, page 1: credit balance is too low: %w", llmerrors.ErrAccount)},
		{name: "rate limit after retries", err: fmt.Errorf("error performing OCR for document 61, page 1: 429 Too Many Requests: %w", llmerrors.ErrTransient)},
	} {
		for _, skipFailedDocuments := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s (OCR_SKIP_FAILED_DOCUMENTS=%v)", tc.name, skipFailedDocuments), func(t *testing.T) {
				ocrQueueTestGlobals(t)
				ocrSkipFailedDocuments = skipFailedDocuments
				ocrMaxRetries = 1
				db := newPrivateTestDB(t)
				client := &recordingClient{taggedDocuments: map[string][]Document{autoOcrTag: {ocrQueueDoc(61), ocrQueueDoc(62), ocrQueueDoc(63)}}}
				var attempts atomic.Int32
				processor := &mockDocumentProcessor{}
				processor.processed = nil
				processor.mockErr = tc.err
				app := &App{Client: client, Database: db, docProcessor: countingProcessor{inner: processor, calls: &attempts}}

				for round := 1; round <= 5; round++ {
					_, err := app.processAutoOcrTagDocuments(context.Background())
					require.Error(t, err)
					assert.True(t, isProviderOutage(err), "the loop must be able to tell an outage from a document failure: %v", err)
				}

				assert.Empty(t, client.calls, "no tag is touched: the documents stay in the queue, without a fail tag")
				assert.EqualValues(t, 5, attempts.Load(), "one document per cycle is tried; the others are not sent into the same failure")
				var counted int64
				require.NoError(t, db.Model(&DocumentFailure{}).Count(&counted).Error)
				assert.Zero(t, counted, "nothing is counted against any document")
			})
		}
	}
}

// countingProcessor counts the OCR attempts made through it.
type countingProcessor struct {
	inner DocumentProcessor
	calls *atomic.Int32
}

func (c countingProcessor) ProcessDocumentOCR(ctx context.Context, documentID int, options OCROptions, jobID string) (*ProcessedDocument, error) {
	c.calls.Add(1)
	return c.inner.ProcessDocumentOCR(ctx, documentID, options, jobID)
}

// The same holds for the classification queue.
func TestTagQueue_ProviderOutageNeverCountsOrFailTags(t *testing.T) {
	ocrQueueTestGlobals(t)
	prevMax := autoTagMaxRetries
	t.Cleanup(func() { autoTagMaxRetries = prevMax })
	autoTagMaxRetries = 1
	db := newPrivateTestDB(t)
	client := &recordingClient{
		taggedDocuments: map[string][]Document{autoTag: {
			{ID: 71, Title: "A", Tags: []string{autoTag}},
			{ID: 72, Title: "B", Tags: []string{autoTag}},
		}},
		getAllTagsErr: fmt.Errorf("invalid x-api-key: %w", llmerrors.ErrAccount),
	}
	app := &App{Client: client, Database: db}

	for round := 1; round <= 4; round++ {
		_, err := app.processAutoTagDocuments(context.Background())
		require.Error(t, err)
		assert.True(t, isProviderOutage(err))
	}
	assert.Empty(t, client.calls, "no document is fail-tagged for an account problem")
	var counted int64
	require.NoError(t, db.Model(&DocumentFailure{}).Count(&counted).Error)
	assert.Zero(t, counted)
}

// outageStub is a background processor whose OCR queue reports a provider
// outage for a while and then works again.
type outageStub struct {
	ocrCalls, tagCalls atomic.Int64
	outageCycles       int64
	ocrErr             error
}

func (a *outageStub) isOcrEnabled() bool { return true }
func (a *outageStub) processAutoOcrTagDocuments(context.Context) (int, error) {
	if n := a.ocrCalls.Add(1); n <= a.outageCycles {
		return 0, a.ocrErr
	}
	return 0, nil
}
func (a *outageStub) processAutoTagDocuments(context.Context) (int, error) {
	a.tagCalls.Add(1)
	return 0, nil
}

func shortenBackgroundTimings(t *testing.T) {
	t.Helper()
	prevPoll, prevMin, prevMax, prevOutage := backgroundPollInterval, backgroundMinBackoff, backgroundMaxBackoff, backgroundOutageMinBackoff
	t.Cleanup(func() {
		backgroundPollInterval, backgroundMinBackoff, backgroundMaxBackoff, backgroundOutageMinBackoff = prevPoll, prevMin, prevMax, prevOutage
	})
	backgroundPollInterval = 2 * time.Millisecond
	backgroundMinBackoff = 2 * time.Millisecond
	backgroundOutageMinBackoff = 5 * time.Millisecond
	backgroundMaxBackoff = 20 * time.Millisecond
}

// During an outage the loop pauses with a growing wait, says so once in a
// clear message, and resumes by itself when the provider works again.
func TestBackgroundLoop_PausesOnProviderOutageAndRecovers(t *testing.T) {
	shortenBackgroundTimings(t)
	var logs bytes.Buffer
	prevOut := log.Out
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prevOut) })

	app := &outageStub{outageCycles: 4, ocrErr: fmt.Errorf("one or more errors occurred: document 5 OCR error: credit balance is too low: %w", llmerrors.ErrAccount)}
	ctx, cancel := context.WithCancel(context.Background())
	done := StartBackgroundTasks(ctx, app)

	require.Eventually(t, func() bool { return app.ocrCalls.Load() >= 7 }, 5*time.Second, 2*time.Millisecond, "the loop keeps trying and gets past the outage")
	cancel()
	<-done

	output := logs.String()
	assert.Equal(t, 1, strings.Count(output, "The LLM provider cannot be used right now"), "the outage is announced once, not every cycle")
	assert.Contains(t, output, "credit balance is too low")
	assert.Contains(t, output, "Documents keep their tags and nothing is counted against them")
	assert.Equal(t, 1, strings.Count(output, "The LLM provider works again"), "the recovery is announced")
	assert.NotContains(t, output, "Error in background tagging", "an outage is not reported as a processing error every cycle")
	assert.GreaterOrEqual(t, app.tagCalls.Load(), int64(4), "the tagging queue still runs in every cycle of the outage")
}

// An error in the OCR queue must not keep the tagging queue of the same
// cycle from running.
func TestBackgroundCycle_OCRFailureDoesNotBlockTagging(t *testing.T) {
	app := &outageStub{outageCycles: 1 << 30, ocrErr: errors.New("document 9 OCR error: pdf is broken")}

	_, err := runBackgroundCycle(context.Background(), app)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "pdf is broken")
	assert.EqualValues(t, 1, app.tagCalls.Load(), "classification runs although OCR failed")
}

// One failing document does not block the others of the same cycle.
func TestOCRQueue_OneFailingDocumentDoesNotBlockOthers(t *testing.T) {
	ocrQueueTestGlobals(t)
	db := newPrivateTestDB(t)
	client := &recordingClient{taggedDocuments: map[string][]Document{autoOcrTag: {ocrQueueDoc(81), ocrQueueDoc(82), ocrQueueDoc(83)}}}
	processor := &mockDocumentProcessor{mockText: "transcribed", perDocErr: map[int]error{82: errors.New("pdf is broken")}}
	app := &App{Client: client, Database: db, docProcessor: processor}

	count, err := app.processAutoOcrTagDocuments(context.Background())

	require.Error(t, err)
	assert.Equal(t, 2, count)
	assert.Len(t, client.callsFor(81), 1)
	assert.Empty(t, client.callsFor(82), "the failing document keeps its tag for the next attempt")
	assert.Len(t, client.callsFor(83), 1, "the document after the failing one is processed in the same cycle")
}

// --- the completeness invariant in the queues -----------------------------

// An OCR result that does not cover every page is never written: no content,
// no complete tag. Failed pages count as a failure of the document.
func TestOCRQueue_IncompleteResultIsNeverWritten(t *testing.T) {
	ocrQueueTestGlobals(t)
	db := newPrivateTestDB(t)
	client := &recordingClient{taggedDocuments: map[string][]Document{autoOcrTag: {ocrQueueDoc(91)}}}
	processor := &mockDocumentProcessor{processed: func(id int) *ProcessedDocument {
		return &ProcessedDocument{ID: id, Text: "pages 1, 2 and 4", TotalPages: 4, PagesStored: 3, IncompleteReason: "3 of 4 pages transcribed; page 3 failed"}
	}}
	app := &App{Client: client, Database: db, docProcessor: processor, pdfOCRTagging: true, pdfOCRCompleteTag: "paperless-gpt-ocr-complete"}

	for round := 1; round <= 2; round++ {
		count, err := app.processAutoOcrTagDocuments(context.Background())
		require.Error(t, err)
		assert.ErrorIs(t, err, errOCRIncomplete)
		assert.Contains(t, err.Error(), "page 3 failed", "the reason is reported")
		assert.Zero(t, count)
		assert.Empty(t, client.calls, "round %d: paperless-ngx is left untouched", round)
	}

	// Third incomplete run: the document is given up on and marked.
	_, err := app.processAutoOcrTagDocuments(context.Background())
	assert.NoError(t, err)
	require.Len(t, client.calls, 1)
	got := client.calls[0]
	assert.Empty(t, got.SuggestedContent, "the partial text is never written")
	assert.Equal(t, []string{autoOcrTag}, got.RemoveTags)
	assert.Equal(t, []string{failTag}, got.SuggestedTags, "marked failed, never complete")
	assert.Empty(t, got.AddTags)
}

// A document cut by OCR_LIMIT_PAGES is processed but not complete. Running it
// again would end the same way, so it is marked at once.
func TestOCRQueue_PageLimitedDocumentIsMarkedNotCompleted(t *testing.T) {
	ocrQueueTestGlobals(t)
	db := newPrivateTestDB(t)
	client := &recordingClient{taggedDocuments: map[string][]Document{autoOcrTag: {ocrQueueDoc(92)}}}
	processor := &mockDocumentProcessor{processed: func(id int) *ProcessedDocument {
		return &ProcessedDocument{ID: id, Text: "the first four pages", TotalPages: 10, PagesStored: 4, IncompleteReason: "limited to 4 of 10 pages", PageLimited: true}
	}}
	app := &App{Client: client, Database: db, docProcessor: processor, pdfOCRTagging: true, pdfOCRCompleteTag: "paperless-gpt-ocr-complete"}

	count, err := app.processAutoOcrTagDocuments(context.Background())

	assert.NoError(t, err)
	assert.Zero(t, count)
	require.Len(t, client.calls, 1)
	got := client.calls[0]
	assert.Empty(t, got.SuggestedContent, "four of ten pages are not the document's text")
	assert.Equal(t, []string{failTag}, got.SuggestedTags)
	assert.NotContains(t, got.AddTags, "paperless-gpt-ocr-complete")
	assert.Equal(t, []string{autoOcrTag}, got.RemoveTags)
}

// A complete result is written with the complete tag, and the run is marked
// as applied.
func TestOCRQueue_CompleteResultIsWrittenAndMarkedApplied(t *testing.T) {
	ocrQueueTestGlobals(t)
	db := newPrivateTestDB(t)
	client := &recordingClient{taggedDocuments: map[string][]Document{autoOcrTag: {ocrQueueDoc(93)}}}
	app := &App{Client: client, Database: db, docProcessor: &mockDocumentProcessor{mockText: "every page"}, pdfOCRTagging: true, pdfOCRCompleteTag: "paperless-gpt-ocr-complete"}

	count, err := app.processAutoOcrTagDocuments(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, count)
	require.Len(t, client.calls, 1)
	assert.Equal(t, "every page", client.calls[0].SuggestedContent)
	assert.Equal(t, []string{"paperless-gpt-ocr-complete"}, client.calls[0].AddTags)
	var run OCRRun
	require.NoError(t, db.Where("document_id = ?", 93).First(&run).Error)
	assert.True(t, run.Applied)
}

// The workflow OCR path goes through the same gate.
func TestWorkflowOCR_IncompleteResultIsNeverWritten(t *testing.T) {
	ocrQueueTestGlobals(t)
	db := newPrivateTestDB(t)
	client := &recordingClient{}
	processor := &mockDocumentProcessor{processed: func(id int) *ProcessedDocument {
		return &ProcessedDocument{ID: id, Text: "part", TotalPages: 6, PagesStored: 5, IncompleteReason: "5 of 6 pages transcribed; page 2 failed"}
	}}
	app := &App{Client: client, Database: db, docProcessor: processor, pdfOCRTagging: true, pdfOCRCompleteTag: "paperless-gpt-ocr-complete"}
	doc := Document{ID: 94, Title: "Workflow doc", Content: "old text", Tags: []string{"invoice-workflow"}}

	updated, err := app.runWorkflowDocumentOCR(context.Background(), doc, WorkflowConfig{ID: "invoices"}, "invoice-workflow", documentLogger(doc.ID))

	require.Error(t, err)
	assert.ErrorIs(t, err, errOCRIncomplete)
	assert.Nil(t, updated, "the workflow does not go on to generate metadata from a part of the document")
	assert.Empty(t, client.calls, "nothing is written")

	t.Run("a complete result is written", func(t *testing.T) {
		client := &recordingClient{}
		app := &App{Client: client, Database: db, docProcessor: &mockDocumentProcessor{mockText: "all six pages"}, pdfOCRTagging: true, pdfOCRCompleteTag: "paperless-gpt-ocr-complete"}
		updated, err := app.runWorkflowDocumentOCR(context.Background(), doc, WorkflowConfig{ID: "invoices"}, "invoice-workflow", documentLogger(doc.ID))
		require.NoError(t, err)
		require.NotNil(t, updated)
		assert.Equal(t, "all six pages", updated.Content)
		require.Len(t, client.calls, 1)
		assert.Equal(t, "all six pages", client.calls[0].SuggestedContent)
		assert.Equal(t, []string{"paperless-gpt-ocr-complete"}, client.calls[0].AddTags)
	})
}

// --- OCR, then classification ---------------------------------------------

// When classification fails after a successful OCR the document must not end
// up silently unclassified: the OCR text is saved and the document is marked.
func TestOCRChain_ClassificationFailureIsVisible(t *testing.T) {
	newApp := func(t *testing.T, classifyErr error) (*App, *recordingClient) {
		ocrQueueTestGlobals(t)
		autoOcrThenClassify = true
		client := &recordingClient{
			taggedDocuments: map[string][]Document{autoOcrTag: {ocrQueueDoc(101)}},
			getAllTagsErr:   classifyErr, // makes suggestion generation fail
		}
		app := &App{Client: client, Database: newPrivateTestDB(t), docProcessor: &mockDocumentProcessor{mockText: "every page"}, pdfOCRTagging: true, pdfOCRCompleteTag: "paperless-gpt-ocr-complete"}
		return app, client
	}

	t.Run("a failure about the document applies the fail tag", func(t *testing.T) {
		app, client := newApp(t, errors.New("exceeds the available context size"))

		count, err := app.processAutoOcrTagDocuments(context.Background())

		assert.NoError(t, err)
		assert.Equal(t, 1, count)
		require.Len(t, client.calls, 1)
		got := client.calls[0]
		assert.Equal(t, "every page", got.SuggestedContent, "the complete OCR text is saved")
		assert.Contains(t, got.AddTags, "paperless-gpt-ocr-complete")
		assert.Contains(t, got.AddTags, failTag, "the document is visibly marked")
		assert.NotContains(t, got.AddTags, autoTag)
		assert.Equal(t, []string{autoOcrTag}, got.RemoveTags)
	})

	t.Run("a provider outage queues the document for classification instead", func(t *testing.T) {
		app, client := newApp(t, fmt.Errorf("credit balance is too low: %w", llmerrors.ErrAccount))

		count, err := app.processAutoOcrTagDocuments(context.Background())

		require.Error(t, err, "the loop is told about the outage so that it pauses")
		assert.True(t, isProviderOutage(err))
		assert.Equal(t, 1, count, "the OCR itself is done")
		require.Len(t, client.calls, 1)
		got := client.calls[0]
		assert.Equal(t, "every page", got.SuggestedContent, "the paid OCR is not lost")
		assert.Contains(t, got.AddTags, "paperless-gpt-ocr-complete")
		assert.Contains(t, got.AddTags, autoTag, "the document waits in the classification queue")
		assert.NotContains(t, got.AddTags, failTag, "an outage never fail-tags a document")
	})

	t.Run("classification is not attempted for an incomplete OCR", func(t *testing.T) {
		app, client := newApp(t, errors.New("classification must not run"))
		app.docProcessor = &mockDocumentProcessor{processed: func(id int) *ProcessedDocument {
			return &ProcessedDocument{ID: id, Text: "part", TotalPages: 3, PagesStored: 2, IncompleteReason: "2 of 3 pages transcribed; page 3 failed"}
		}}
		_, err := app.processAutoOcrTagDocuments(context.Background())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "classification must not run")
		assert.Empty(t, client.calls)
	})
}

// --- re-transcription requests --------------------------------------------

// A re-transcription request decides for its document whether metadata is
// generated afterwards, whatever AUTO_OCR_THEN_CLASSIFY says.
func TestOCRQueue_RequeueDecidesClassification(t *testing.T) {
	for _, tc := range []struct {
		name           string
		global         bool
		requeue        *bool
		wantClassified bool
	}{
		{name: "no request, global off", global: false},
		{name: "no request, global on", global: true, wantClassified: true},
		{name: "request with metadata, global off", global: false, requeue: boolPtr(true), wantClassified: true},
		{name: "request with text only, global on", global: true, requeue: boolPtr(false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ocrQueueTestGlobals(t)
			autoOcrThenClassify = tc.global
			db := newPrivateTestDB(t)
			// Classification fails in a recognizable way, which shows whether
			// it was attempted without needing an LLM.
			client := &recordingClient{
				taggedDocuments: map[string][]Document{autoOcrTag: {ocrQueueDoc(111)}},
				getAllTagsErr:   errors.New("classification was attempted"),
			}
			if tc.requeue != nil {
				require.NoError(t, db.Create(&OCRRequeue{DocumentID: 111, Classify: *tc.requeue, RequestedAt: time.Now()}).Error)
			}
			app := &App{Client: client, Database: db, docProcessor: &mockDocumentProcessor{mockText: "every page"}}

			_, err := app.processAutoOcrTagDocuments(context.Background())

			require.NoError(t, err)
			require.Len(t, client.calls, 1)
			classified := false
			for _, tag := range client.calls[0].AddTags {
				classified = classified || tag == failTag
			}
			assert.Equal(t, tc.wantClassified, classified, "whether classification was attempted")
			assert.Equal(t, "every page", client.calls[0].SuggestedContent)
			assert.Nil(t, lookupOCRRequeue(db, 111), "the request is served and removed")
		})
	}
}

// A request stays in place until the document was written: a failed attempt
// does not lose the decision about metadata.
func TestOCRQueue_RequeueSurvivesAFailedAttempt(t *testing.T) {
	ocrQueueTestGlobals(t)
	db := newPrivateTestDB(t)
	require.NoError(t, db.Create(&OCRRequeue{DocumentID: 112, Classify: false, RequestedAt: time.Now()}).Error)
	client := &recordingClient{taggedDocuments: map[string][]Document{autoOcrTag: {ocrQueueDoc(112)}}}
	app := &App{Client: client, Database: db, docProcessor: &mockDocumentProcessor{mockErr: errors.New("pdf is broken")}}

	_, err := app.processAutoOcrTagDocuments(context.Background())

	require.Error(t, err)
	require.NotNil(t, lookupOCRRequeue(db, 112))
	assert.False(t, lookupOCRRequeue(db, 112).Classify)
}

// --- BACKGROUND_DOCUMENT_TIMEOUT -------------------------------------------

// With a document deadline shorter than the document needs, every cycle
// stores some pages and the next one goes on from there. The document
// completes without being counted as failing, and no page is paid for twice
// except those in flight when a deadline passed.
func TestOCRQueue_DocumentTimeoutResumesInsteadOfRestarting(t *testing.T) {
	ocrQueueTestGlobals(t)
	ocrMaxRetries = 1 // one counted failure would fail-tag the document
	t.Setenv("BACKGROUND_DOCUMENT_TIMEOUT", "150ms")
	t.Setenv("OCR_PAGE_CONCURRENCY", "2")
	prevLog := log.Out
	log.SetOutput(&bytes.Buffer{})
	t.Cleanup(func() { log.SetOutput(prevLog) })
	prevLevel := logger.GetLevel()
	logger.SetLevel(logrus.ErrorLevel)
	t.Cleanup(func() { logger.SetLevel(prevLevel) })

	const pages = 12
	s := newPagesTestSetup(t, pages)
	ocrSkipFailedPages = false
	s.provider.delay = 45 * time.Millisecond
	doc := ocrQueueDoc(s.docID)
	client := &recordingClient{taggedDocuments: map[string][]Document{autoOcrTag: {doc}}}
	sourceClient := s.client
	s.app.Client = queueAndSourceClient{recordingClient: client, pages: sourceClient}
	prevTemplate := ocrTemplate
	t.Cleanup(func() { ocrTemplate = prevTemplate })
	ocrTemplate = template.Must(template.New("ocr").Parse("Transcribe the page."))

	cycles := 0
	for ; cycles < 20 && len(client.calls) == 0; cycles++ {
		_, _ = s.app.processAutoOcrTagDocuments(context.Background())
	}

	require.Len(t, client.calls, 1, "the document completes")
	got := client.calls[0]
	assert.NotEqual(t, []string{failTag}, got.SuggestedTags, "it is never fail-tagged for being slow")
	assert.Greater(t, cycles, ocrMaxRetries, "it needed more cycles than the retry budget, so the timeouts were not counted")
	var want []string
	for page := 1; page <= pages; page++ {
		want = append(want, pageText(page))
	}
	assert.Equal(t, strings.Join(want, "\n\n"), got.SuggestedContent, "every page, in order")

	calls := len(s.provider.calledPages())
	assert.LessOrEqual(t, calls, pages+2*(cycles-1), "at most the pages in flight are transcribed again per timeout")
	assert.Less(t, calls, pages*2, "the document is not started over")
}

// queueAndSourceClient serves the queue from a recordingClient and pages
// from a fakeSourceClient.
type queueAndSourceClient struct {
	*recordingClient
	pages *fakeSourceClient
}

func (c queueAndSourceClient) OpenOCRPageSource(ctx context.Context, documentID int) (ocrPageSource, error) {
	return c.pages.OpenOCRPageSource(ctx, documentID)
}

var _ ocr.Provider = (*scriptedPageProvider)(nil)
