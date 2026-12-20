package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"paperless-gpt/internal/llmerrors"

	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// documentFailureTracker counts consecutive processing failures per document
// in memory. It is the fallback of the persisted count (see
// recordDocumentFailure) for an App without a database. The zero value is
// ready to use.
type documentFailureTracker struct {
	mu       sync.Mutex
	failures map[int]int
}

// recordFailure increments and returns the failure count for a document.
func (t *documentFailureTracker) recordFailure(documentID int) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.failures == nil {
		t.failures = make(map[int]int)
	}
	t.failures[documentID]++
	return t.failures[documentID]
}

// reset clears the failure count for a document. Entries for documents whose
// trigger tag was removed externally before reaching the limit are never
// cleaned up; that leak is bounded by the number of such documents and
// accepted for simplicity.
func (t *documentFailureTracker) reset(documentID int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.failures, documentID)
}

// The background queues that count failures per document.
const (
	failureKindOCR        = "ocr"
	failureKindSuggestion = "suggestion"
)

// maxStoredFailureError bounds the error text kept with a failure count.
const maxStoredFailureError = 2000

func (app *App) failureTracker(kind string) *documentFailureTracker {
	if kind == failureKindSuggestion {
		return &app.suggestionFailures
	}
	return &app.ocrFailures
}

// recordDocumentFailure counts one more consecutive failure of a document in
// a background queue and returns the count, so the queue can stop retrying a
// document that keeps failing (and re-paying the provider for it every
// cycle). The count is kept in the local database: a restart does not hand
// the document a fresh round of attempts. fileChecksum, when known, ties the
// count to the document's file: failures counted for another file do not
// carry over.
func (app *App) recordDocumentFailure(kind string, documentID int, fileChecksum string, cause error) int {
	if count, ok := persistDocumentFailure(app.Database, kind, documentID, fileChecksum, cause); ok {
		return count
	}
	return app.failureTracker(kind).recordFailure(documentID)
}

// resetDocumentFailures clears a document's failure count: it succeeded, or
// it left the queue.
func (app *App) resetDocumentFailures(kind string, documentID int) {
	app.failureTracker(kind).reset(documentID)
	if app.Database == nil {
		return
	}
	ocrDBMu.Lock()
	defer ocrDBMu.Unlock()
	if err := app.Database.Where("document_id = ? AND kind = ?", documentID, kind).Delete(&DocumentFailure{}).Error; err != nil {
		log.Debugf("Could not clear the stored failure count of document %d: %v", documentID, err)
	}
}

// persistDocumentFailure stores the incremented count. ok is false when the
// count could not be stored (no database, or one without the table), so the
// caller counts in memory instead.
func persistDocumentFailure(db *gorm.DB, kind string, documentID int, fileChecksum string, cause error) (count int, ok bool) {
	if db == nil {
		return 0, false
	}
	ocrDBMu.Lock()
	defer ocrDBMu.Unlock()

	lastError := ""
	if cause != nil {
		lastError = cause.Error()
		if len(lastError) > maxStoredFailureError {
			lastError = lastError[:maxStoredFailureError]
		}
	}
	var row DocumentFailure
	err := db.Where("document_id = ? AND kind = ?", documentID, kind).First(&row).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		row = DocumentFailure{DocumentID: documentID, Kind: kind, Count: 1, FileChecksum: fileChecksum, LastError: lastError}
		if err := db.Create(&row).Error; err != nil {
			log.Debugf("Could not store the failure count of document %d: %v", documentID, err)
			return 0, false
		}
		return 1, true
	case err != nil:
		log.Debugf("Could not read the failure count of document %d: %v", documentID, err)
		return 0, false
	}
	if fileChecksum != "" && row.FileChecksum != "" && fileChecksum != row.FileChecksum {
		// The document's file changed: what failed before was another file.
		row.Count = 0
	}
	row.Count++
	row.LastError = lastError
	if fileChecksum != "" {
		row.FileChecksum = fileChecksum
	}
	if err := db.Save(&row).Error; err != nil {
		log.Debugf("Could not store the failure count of document %d: %v", documentID, err)
		return 0, false
	}
	return row.Count, true
}

// isProviderOutage reports whether an error says that the LLM provider (or
// the network to it) cannot be used right now, rather than anything about a
// document: no credit, an invalid key, a usage or rate limit, a service that
// is down or unreachable. Such a failure is never counted against a document
// and never fail-tags one; the queue waits and tries again.
func isProviderOutage(err error) bool {
	return err != nil && (llmerrors.IsDocumentIndependent(err) || isUnreachable(err))
}

// This is our interface, allowing us to enable proper testing
type BackgroundProcessor interface {
	processAutoOcrTagDocuments(ctx context.Context) (int, error)
	processAutoTagDocuments(ctx context.Context) (int, error)
	isOcrEnabled() bool
}

func getBackgroundDocumentTimeout() time.Duration {
	const defaultTimeout = 15 * time.Minute

	raw := strings.TrimSpace(os.Getenv("BACKGROUND_DOCUMENT_TIMEOUT"))
	if raw == "" {
		return defaultTimeout
	}
	if raw == "0" {
		return 0
	}
	if seconds, err := strconv.Atoi(raw); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}

	timeout, err := time.ParseDuration(raw)
	if err != nil || timeout < 0 {
		log.Warnf("Invalid BACKGROUND_DOCUMENT_TIMEOUT value %q, using default %s", raw, defaultTimeout)
		return defaultTimeout
	}
	return timeout
}

func withBackgroundDocumentTimeout(parent context.Context) (context.Context, context.CancelFunc) {
	timeout := getBackgroundDocumentTimeout()
	if timeout <= 0 {
		return parent, func() {}
	}
	return context.WithTimeout(parent, timeout)
}

func waitForBackgroundDelay(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Timing of the background loop; tests shorten these.
var (
	backgroundPollInterval = 10 * time.Second
	backgroundMinBackoff   = 10 * time.Second
	backgroundMaxBackoff   = time.Hour
	// backgroundOutageMinBackoff is the first wait after the LLM provider
	// turned out to be unusable (see isProviderOutage).
	backgroundOutageMinBackoff = time.Minute
	// backgroundWriteTimeout bounds the final update of a document. It runs
	// on its own clock: a document that used up BACKGROUND_DOCUMENT_TIMEOUT
	// must still be able to store what was paid for.
	backgroundWriteTimeout = 2 * time.Minute
)

// runBackgroundCycle runs one pass over both queues. The OCR queue comes
// first, but its errors never keep the tagging queue from running: one
// document that fails OCR must not stop classification for all others.
func runBackgroundCycle(ctx context.Context, app BackgroundProcessor) (int, error) {
	count := 0
	var errs []error

	// If OCR is enabled, run OCR tagging first
	if app.isOcrEnabled() {
		ocrCount, err := app.processAutoOcrTagDocuments(ctx)
		count += ocrCount
		if err != nil {
			errs = append(errs, fmt.Errorf("error in processAutoOcrTagDocuments: %w", err))
		}
	}

	// Run auto-tagging after OCR
	autoCount, err := app.processAutoTagDocuments(ctx)
	count += autoCount
	if err != nil {
		errs = append(errs, fmt.Errorf("error in processAutoTagDocuments: %w", err))
	}
	return count, errors.Join(errs...)
}

// shortError keeps a (possibly joined) error readable in one log line.
func shortError(err error) string {
	text := strings.Join(strings.Fields(err.Error()), " ")
	const limit = 400
	if len(text) > limit {
		text = text[:limit] + "…"
	}
	return text
}

// StartBackgroundTasks starts the background worker and returns a channel that
// closes only after the worker has observed cancellation and exited.
func StartBackgroundTasks(ctx context.Context, app BackgroundProcessor) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)

		backoffDuration := backgroundMinBackoff
		// providerDown is set while the LLM provider cannot be used. The
		// situation is announced once, not once per document and cycle.
		providerDown := false

		for {
			select {
			case <-ctx.Done():
				log.Infoln("Background tasks shutting down")
				return
			default: // needed to make this non-blocking
			}

			processedCount, err := runBackgroundCycle(ctx, app)

			if err != nil && ctx.Err() == nil {
				wait := backoffDuration
				if isProviderOutage(err) {
					wait = max(wait, backgroundOutageMinBackoff)
					if !providerDown {
						providerDown = true
						log.Warnf("The LLM provider cannot be used right now: %s. Background processing is paused. Documents keep their tags and nothing is counted against them; processing resumes by itself once the provider works again. Next attempt in %v (the wait doubles up to %v).", shortError(err), wait, backgroundMaxBackoff)
					} else {
						log.Infof("The LLM provider is still not usable; next attempt in %v", wait)
					}
				} else {
					log.Errorf("Error in background tagging: %v", err)
				}
				if !waitForBackgroundDelay(ctx, wait) {
					log.Infoln("Background tasks shutting down")
					return
				}

				// Exponential backoff logic
				backoffDuration = wait * 2
				if backoffDuration > backgroundMaxBackoff {
					log.Warnf("Max backoff duration reached. Using %v", backgroundMaxBackoff)
					backoffDuration = backgroundMaxBackoff
				}
			} else if err == nil {
				if providerDown {
					providerDown = false
					log.Info("The LLM provider works again; background processing resumed")
				}
				// Reset backoff when processing succeeds
				backoffDuration = backgroundMinBackoff
			}

			// If nothing was processed, pause before next cycle
			if processedCount == 0 {
				if !waitForBackgroundDelay(ctx, backgroundPollInterval) {
					log.Infoln("Background tasks shutting down")
					return
				}
			}
		}
	}()
	return done
}

// applyFailTagAfterPartialSuccess applies the fail tag to a document whose
// update succeeded only after paperless-gpt had to drop one or more fields
// rejected by paperless-ngx (see UpdateDocuments' strip-and-retry path).
//
// The document's tags in paperless-ngx have already been updated by the
// successful retry to whatever the LLM suggested (the auto tag is no longer
// present). To avoid clobbering those LLM-suggested tags, this function
// re-fetches the document's current state, then PATCHes only the tags field
// to append the fail tag.
//
// This is best-effort: if the re-fetch or the PATCH fails, the dropped-field
// information is logged but the document is left with no fail tag. The loop
// is still broken (the successful retry removed the auto tag) — only the
// user-visible marker is missing.
func applyFailTagAfterPartialSuccess(ctx context.Context, client ClientInterface, db *gorm.DB, documentID int, droppedFields []string) {
	docLogger := documentLogger(documentID)
	if failTag == "" {
		docLogger.Warnf("Document %d update succeeded after paperless-ngx rejected fields %v; no FAIL_TAG is configured, so the document is not marked for review.", documentID, droppedFields)
		return
	}
	currentDoc, err := client.GetDocument(ctx, documentID)
	if err != nil {
		docLogger.Errorf("Document %d update succeeded after dropping fields %v, but fetching current state to apply fail tag failed: %v", documentID, droppedFields, err)
		return
	}
	if containsTagCaseInsensitive(currentDoc.Tags, failTag) {
		docLogger.Warnf("Document %d update succeeded after dropping fields %v; fail tag %q is already present.", documentID, droppedFields, failTag)
		return
	}
	suggestion := DocumentSuggestion{
		ID:               documentID,
		OriginalDocument: currentDoc,
		SuggestedTags:    []string{failTag},
		KeepOriginalTags: true,
	}
	if err := client.UpdateDocuments(ctx, []DocumentSuggestion{suggestion}, db, false); err != nil {
		docLogger.Errorf("Document %d update succeeded after dropping fields %v, but applying fail tag %q failed: %v", documentID, droppedFields, failTag, err)
		return
	}
	docLogger.Warnf("Document %d update succeeded after paperless-ngx rejected fields %v; fail tag %q applied for user review.", documentID, droppedFields, failTag)
}

// markProcessingFailed performs a minimal tag-only PATCH that removes the
// trigger tag a document was picked up by (so the document is not
// re-processed on every poll cycle, which can cost real money on paid
// LLM/OCR providers) and, if failTag is configured, adds it as a marker so
// the user can find and review failed documents.
//
// The PATCH only manipulates tags and therefore should succeed even when the
// failure that led here was a field-validation rejection (e.g. an
// LLM-suggested date that is not a real calendar date). The reason string is
// used in log output only (e.g. "update failed", "OCR failed 3 times").
func markProcessingFailed(ctx context.Context, client ClientInterface, db *gorm.DB, document Document, removeTag string, reason string) error {
	docLogger := documentLogger(document.ID)
	recoveryFields := DocumentSuggestion{
		ID:               document.ID,
		OriginalDocument: document,
		RemoveTags:       []string{removeTag},
	}
	if failTag != "" {
		recoveryFields.SuggestedTags = []string{failTag}
		recoveryFields.KeepOriginalTags = true
	}
	if err := client.UpdateDocuments(ctx, []DocumentSuggestion{recoveryFields}, db, false); err != nil {
		return err
	}
	if failTag != "" {
		docLogger.Warnf("Document %d %s; %q tag removed and %q tag applied to break the processing loop.", document.ID, reason, removeTag, failTag)
	} else {
		docLogger.Warnf("Document %d %s; %q tag removed to break the processing loop (no failTag configured).", document.ID, reason, removeTag)
	}
	return nil
}

// recoverFromFailedUpdate is called when an UpdateDocuments call has failed for
// a document picked up by the auto-tagging or auto-OCR poll.
//
// On its own failure, this function logs at error level but does not return
// the error to the caller — the caller has already recorded the original
// update failure and the recovery is best-effort.
func recoverFromFailedUpdate(ctx context.Context, client ClientInterface, db *gorm.DB, document Document, removeTag string) {
	if err := markProcessingFailed(ctx, client, db, document, removeTag, "update failed"); err != nil {
		documentLogger(document.ID).Errorf("Recovery update for failed document %d also failed: %v. The %q tag may still be present and the document may be re-processed on the next poll cycle.", document.ID, err, removeTag)
	}
}

// classifyDocument generates metadata suggestions shared by auto-tagging and
// the optional OCR-then-classify path.
func (app *App) classifyDocument(ctx context.Context, document Document, logger *logrus.Entry) (*DocumentSuggestion, error) {
	request := globalAutoProcessingRequest(document)
	request.IsAutoProcessing = true
	suggestions, err := app.generateDocumentSuggestions(ctx, request, logger)
	if err != nil {
		return nil, fmt.Errorf("error generating suggestions: %w", err)
	}
	if len(suggestions) == 0 {
		return nil, fmt.Errorf("no suggestions generated")
	}
	return &suggestions[0], nil
}

// processAutoTagDocuments handles the background auto-tagging of documents.
// It polls every tag the workflow router lists: the workflow trigger tags,
// then the global AUTO_TAG.
func (app *App) processAutoTagDocuments(ctx context.Context) (int, error) {
	totalProcessed := 0
	var allErrs []error
	for _, tag := range app.workflowRouter().PollTags() {
		n, err := app.processTagDocuments(ctx, tag)
		totalProcessed += n
		if err != nil {
			allErrs = append(allErrs, err)
		}
	}
	if len(allErrs) > 0 {
		return totalProcessed, errors.Join(allErrs...)
	}
	return totalProcessed, nil
}

// logTagProcessingStart logs which kind of processing a tagged document gets.
func logTagProcessingStart(docLogger *logrus.Entry, workflow *WorkflowConfig, triggerTag string) {
	if workflow != nil {
		docLogger.Infof("Processing document for workflow %q (trigger tag: %s)", workflow.ID, triggerTag)
		return
	}
	docLogger.Info("Processing document for auto-tagging")
}

// processTagDocuments fetches documents with the given tag and runs the
// suggestion pipeline for each of them, with the workflow the router picks
// for the document or the global settings.
func (app *App) processTagDocuments(ctx context.Context, triggerTag string) (int, error) {
	documents, err := app.Client.GetDocumentsByTag(ctx, triggerTag, 25)
	if err != nil {
		return 0, fmt.Errorf("error fetching documents with tag %q: %w", triggerTag, err)
	}

	if len(documents) == 0 {
		log.Debugf("No documents with tag %s found", triggerTag)
		return 0, nil // No documents to process
	}

	// Refresh the custom fields cache before processing, as we have documents
	refreshCustomFieldsCache(ctx, app.Client)

	log.Debugf("Found at least %d remaining documents with tag %s", len(documents), triggerTag)

	var errs []error
	processedCount := 0

	for _, docSummary := range documents {
		docCtx, cancel := withBackgroundDocumentTimeout(ctx)

		// Get the full document details, including custom fields
		document, err := app.Client.GetDocument(docCtx, docSummary.ID)
		if err != nil {
			cancel()
			err = fmt.Errorf("error fetching full details for document %d: %w", docSummary.ID, err)
			documentLogger(docSummary.ID).Error(err.Error())
			errs = append(errs, err)
			continue
		}

		// Skip documents that have the autoOcrTag
		if containsTagCaseInsensitive(document.Tags, autoOcrTag) {
			cancel()
			log.Debugf("Skipping document %d as it has the OCR tag %s", document.ID, autoOcrTag)
			continue
		}

		docLogger := documentLogger(document.ID)
		workflow := app.workflowRouter().WorkflowFor(document, triggerTag)
		logTagProcessingStart(docLogger, workflow, triggerTag)

		// Optional per-workflow OCR before metadata generation.
		if workflow != nil {
			if wf := *workflow; workflowWantsOCR(wf) {
				if !app.isOcrEnabled() {
					// Retrying cannot help until the configuration changes, so
					// take the document out of the loop right away instead of
					// fetching it again on every poll.
					err = fmt.Errorf("workflow %q has enable_ocr but no OCR provider is configured", wf.ID)
					docLogger.Error(err.Error())
					if recErr := markProcessingFailed(ctx, app.Client, app.Database, document, triggerTag, "workflow OCR is enabled but no OCR provider is configured"); recErr != nil {
						errs = append(errs, fmt.Errorf("%w (removing the %q tag failed: %v)", err, triggerTag, recErr))
					}
					cancel()
					continue
				}
				updatedDoc, ocrErr := app.runWorkflowDocumentOCR(docCtx, document, wf, triggerTag, docLogger)
				if ocrErr != nil {
					errs = append(errs, ocrErr)
					cancel()
					if isProviderOutage(ocrErr) {
						// The provider is not usable: the remaining documents
						// would fail the same way.
						break
					}
					continue
				}
				if updatedDoc == nil {
					// OCR skipped or document left the queue (e.g. max retries).
					cancel()
					continue
				}
				document = *updatedDoc
			}
		}

		suggestionRequest := globalAutoProcessingRequest(document)
		suggestionRequest.IsAutoProcessing = true
		suggestionRequest.Workflow = workflow
		suggestionRequest.TriggerTag = triggerTag

		suggestions, err := app.generateDocumentSuggestions(docCtx, suggestionRequest, docLogger)
		if err != nil {
			cancel()
			err = fmt.Errorf("error generating suggestions for document %d: %w", document.ID, err)
			docLogger.Error(err.Error())

			// Without a loop-break here the auto tag stays on the document and
			// it is picked up again every poll cycle, forever. A permanent LLM
			// error (a prompt that cannot fit the context, a model that no
			// longer exists) therefore re-bills the same request indefinitely,
			// and because GetDocumentsByTag fetches one unordered page, enough
			// such documents fill that page and starve every document behind
			// them — silently, since the container stays healthy. See #1071.
			//
			// A canceled poll-loop context is a shutdown, not a document
			// problem, so it must never count against the document. Same
			// reasoning as the auto-OCR poll below. Neither is a provider or
			// paperless-ngx that can't be reached (isUnreachable): the
			// document waits until it can.
			if isProviderOutage(err) && ctx.Err() == nil {
				// No credit, an invalid key, a rate limit, a service that is
				// down: nothing about this document. It keeps its tag and its
				// count, and the remaining documents are left for the next
				// cycle, since they would fail the same way.
				errs = append(errs, err)
				break
			}
			if autoTagMaxRetries > 0 && ctx.Err() == nil && !isUnreachable(err) {
				attempts := app.recordDocumentFailure(failureKindSuggestion, document.ID, "", err)
				if attempts >= autoTagMaxRetries {
					reason := fmt.Sprintf("suggestion generation failed %d times", attempts)
					if recErr := markProcessingFailed(ctx, app.Client, app.Database, document, triggerTag, reason); recErr != nil {
						// Keep the failure count so the tag removal is retried
						// on the next poll cycle.
						docLogger.Errorf("Removing %q tag after repeated suggestion failures also failed: %v. The document will be retried on the next poll cycle.", triggerTag, recErr)
						errs = append(errs, err)
						continue
					}
					app.resetDocumentFailures(failureKindSuggestion, document.ID)
					// The document is out of the queue now; don't let its
					// handled error keep the whole loop in backoff.
					continue
				}
			}
			errs = append(errs, err)
			continue
		}
		// Suggestions came back — a previous failure streak is over, whatever
		// the update below does.
		app.resetDocumentFailures(failureKindSuggestion, document.ID)

		if workflow != nil && workflow.RequireApproval && len(suggestions) == 1 {
			if err := app.holdForApproval(ctx, document, suggestions[0], *workflow, triggerTag, docLogger); err != nil {
				docLogger.Error(err.Error())
				errs = append(errs, err)
				app.Database.Delete(&PendingReview{}, document.ID)
				recoverFromFailedUpdate(ctx, app.Client, app.Database, document, triggerTag)
				continue
			}
			processedCount++
			continue
		}

		err = app.Client.UpdateDocuments(docCtx, suggestions, app.Database, false)
		if err != nil {
			var partial *PartialUpdateError
			if errors.As(err, &partial) {
				cancel()
				// Update went through but paperless-ngx rejected some fields,
				// which UpdateDocuments dropped in order to land the rest.
				// The auto tag is already gone (it was part of the successful
				// retry's tag update). Apply the fail tag so the user sees
				// that this document needs review.
				applyFailTagAfterPartialSuccess(ctx, app.Client, app.Database, partial.DocumentID, partial.DroppedFields)
				processedCount++
				continue
			}
			err = fmt.Errorf("error updating document %d: %w", document.ID, err)
			docLogger.Error(err.Error())
			errs = append(errs, err)
			recoverFromFailedUpdate(ctx, app.Client, app.Database, document, triggerTag)
			cancel()
			continue
		}

		cancel()
		docLogger.Info("Successfully processed document")
		processedCount++
	}

	if len(errs) > 0 {
		return processedCount, errors.Join(errs...)
	}

	return processedCount, nil
}

// runWorkflowDocumentOCR runs OCR for a workflow-tagged document, writes the
// extracted text back, and leaves the workflow trigger tag in place so the
// caller can continue with metadata generation. Returns nil,nil when the
// document should be skipped for this cycle (already complete / max retries).
func (app *App) runWorkflowDocumentOCR(ctx context.Context, document Document, wf WorkflowConfig, triggerTag string, docLogger *logrus.Entry) (*Document, error) {
	if app.pdfOCRTagging {
		for _, tag := range document.Tags {
			if tag == app.pdfOCRCompleteTag {
				docLogger.Infof("Document already has OCR complete tag '%s', skipping workflow OCR", app.pdfOCRCompleteTag)
				return &document, nil
			}
		}
	}

	options := app.effectiveOCROptionsForWorkflow(wf)
	options.ExistingContent = document.Content

	jobID := generateJobID()
	jobStore.addJob(&Job{
		ID:         jobID,
		DocumentID: document.ID,
		Status:     "in_progress",
		CreatedAt:  time.Now(),
		UpdatedAt:  time.Now(),
		Options:    options,
	})
	trigger := "workflow:" + wf.ID
	if err := CreateOCRRun(app.Database, &OCRRun{
		JobID:           jobID,
		DocumentID:      document.ID,
		DocumentTitle:   document.Title,
		Trigger:         trigger,
		LimitPages:      options.LimitPages,
		ProcessMode:     options.ProcessMode,
		UploadPDF:       options.UploadPDF,
		ReplaceOriginal: options.ReplaceOriginal,
		CopyMetadata:    options.CopyMetadata,
		PromptOverride:  options.PromptOverride,
		Provider:        app.getOCRProviderLabel(),
		PDFAction:       "none",
	}); err != nil {
		docLogger.Warnf("Failed to persist workflow OCR run: %v", err)
	}

	var processedDoc *ProcessedDocument
	var err error
	if app.docProcessor != nil {
		processedDoc, err = app.docProcessor.ProcessDocumentOCR(ctx, document.ID, options, jobID)
	} else {
		processedDoc, err = app.ProcessDocumentOCR(ctx, document.ID, options, jobID)
	}

	pagesDone, totalPages := jobStore.progress(jobID)
	if err != nil {
		docLogger.Errorf("Workflow OCR processing failed: %v", err)
		jobStore.updateJobStatus(jobID, "failed", err.Error())
		finishOCRRunLogged(app, jobID, "failed", err.Error(), pagesDone, totalPages, "", "")
		// Attempts against an unreachable provider don't count toward
		// OCR_MAX_RETRIES, so a long outage records a failed run every poll
		// cycle; prune them as the success path does.
		if pruneErr := PruneOCRRuns(app.Database, document.ID); pruneErr != nil {
			docLogger.Warnf("Failed to prune OCR runs: %v", pruneErr)
		}

		// Same rules as the auto-OCR poll (see accountOCRFailure).
		if app.ocrTimedOutWithProgress(ctx, jobID, err) {
			docLogger.Infof("The document's time (BACKGROUND_DOCUMENT_TIMEOUT) ran out after %d new pages were stored; the next cycle continues with the remaining pages", app.ocrRunNewPages(jobID))
			return nil, nil
		}
		if gaveUp := app.accountOCRFailure(ctx, document, triggerTag, jobID, err, docLogger); gaveUp {
			return nil, nil
		}
		return nil, fmt.Errorf("document %d workflow OCR error: %w", document.ID, err)
	}

	if processedDoc == nil {
		app.resetDocumentFailures(failureKindOCR, document.ID)
		docLogger.Info("Workflow OCR processing skipped for document")
		jobStore.updateJobStatus(jobID, "completed", "Skipped (already processed)")
		finishOCRRunLogged(app, jobID, "completed", "", pagesDone, totalPages, "none", "Skipped (already processed)")
		return &document, nil
	}
	jobStore.updateJobStatus(jobID, "completed", processedDoc.Text)
	finishOCRRunLogged(app, jobID, "completed", "", pagesDone, totalPages, processedDoc.PDFAction, processedDoc.PDFDetail)
	if err := PruneOCRRuns(app.Database, document.ID); err != nil {
		docLogger.Warnf("Failed to prune OCR runs: %v", err)
	}

	// The one gate for writing OCR text and the OCR-complete tag: an
	// incomplete result is not written, and the workflow does not go on to
	// generate metadata from a part of the document.
	suggestion, gateErr := app.ocrWriteBack(document, processedDoc, nil)
	if gateErr != nil {
		docLogger.Warnf("Workflow OCR did not cover the whole document (%s); nothing is written to paperless-ngx", processedDoc.IncompleteReason)
		if gaveUp := app.accountIncompleteOCR(ctx, document, triggerTag, jobID, processedDoc, docLogger); gaveUp {
			return nil, nil
		}
		return nil, fmt.Errorf("document %d workflow OCR error: %w", document.ID, gateErr)
	}
	app.resetDocumentFailures(failureKindOCR, document.ID)

	writeCtx, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), backgroundWriteTimeout)
	defer cancelWrite()
	if err := app.Client.UpdateDocuments(writeCtx, []DocumentSuggestion{suggestion}, app.Database, false); err != nil {
		var partial *PartialUpdateError
		if errors.As(err, &partial) {
			markOCRRunApplied(app.Database, jobID)
			applyFailTagAfterPartialSuccess(ctx, app.Client, app.Database, partial.DocumentID, partial.DroppedFields)
			document.Content = processedDoc.Text
			return &document, nil
		}
		docLogger.Errorf("Update after workflow OCR failed: %v", err)
		recoverFromFailedUpdate(ctx, app.Client, app.Database, document, triggerTag)
		return nil, fmt.Errorf("document %d update after workflow OCR error: %w", document.ID, err)
	}
	markOCRRunApplied(app.Database, jobID)

	document.Content = processedDoc.Text
	if app.pdfOCRTagging && app.pdfOCRCompleteTag != "" && !slices.Contains(document.Tags, app.pdfOCRCompleteTag) {
		document.Tags = append(document.Tags, app.pdfOCRCompleteTag)
	}
	docLogger.Info("Successfully processed workflow OCR")
	return &document, nil
}

// ocrRunFileChecksum returns the checksum of the file a run worked on, when
// the run got far enough to know it.
func (app *App) ocrRunFileChecksum(jobID string) string {
	if app.Database == nil || jobID == "" {
		return ""
	}
	ocrDBMu.Lock()
	defer ocrDBMu.Unlock()
	var run OCRRun
	if err := app.Database.Where("job_id = ?", jobID).First(&run).Error; err != nil {
		return ""
	}
	return run.FileChecksum
}

// ocrRunNewPages returns how many pages a run stored itself.
func (app *App) ocrRunNewPages(jobID string) int {
	if app.Database == nil || jobID == "" {
		return 0
	}
	ocrDBMu.Lock()
	defer ocrDBMu.Unlock()
	var run OCRRun
	if err := app.Database.Where("job_id = ?", jobID).First(&run).Error; err != nil {
		return 0
	}
	return run.PagesStored - run.PagesReused
}

// accountOCRFailure applies the failure rules of the background queues to a
// failed OCR run and reports whether the document was given up on (trigger
// tag removed, FAIL_TAG applied).
//
// A failure counts against the document unless it says nothing about it: a
// shutdown, an unreachable or unusable provider (see isProviderOutage), or a
// document deadline that passed while the run was still storing new pages
// (the next run goes on from there). OCR_SKIP_FAILED_DOCUMENTS gives up on
// the first failure that counts; otherwise the document is given up on after
// OCR_MAX_RETRIES of them, or at once for degenerate output.
func (app *App) accountOCRFailure(ctx context.Context, document Document, triggerTag, jobID string, err error, docLogger *logrus.Entry) (gaveUp bool) {
	switch {
	case ctx.Err() != nil:
		// A canceled poll-loop context is a shutdown, not a document problem.
		// Deliberately checked on ctx rather than via errors.Is on err:
		// providers wrap their calls in their own timeout contexts, and those
		// per-document timeouts must count toward the limit.
		return false
	case isProviderOutage(err):
		docLogger.Infof("The failure is not about this document (%s); it keeps its tags and nothing is counted against it", shortError(err))
		return false
	case app.ocrTimedOutWithProgress(ctx, jobID, err):
		return false
	}

	if ocrSkipFailedDocuments {
		reason := "OCR failed and OCR_SKIP_FAILED_DOCUMENTS is enabled"
		if recErr := markProcessingFailed(ctx, app.Client, app.Database, document, triggerTag, reason); recErr != nil {
			docLogger.Errorf("Removing %q tag after OCR failure also failed: %v", triggerTag, recErr)
			return false
		}
		app.resetDocumentFailures(failureKindOCR, document.ID)
		return true
	}

	if !ocrFailureCounts(ctx, err) {
		return false
	}
	attempts := app.recordDocumentFailure(failureKindOCR, document.ID, app.ocrRunFileChecksum(jobID), err)
	reason, giveUp := ocrGiveUpReason(err, attempts)
	if !giveUp {
		return false
	}
	if recErr := markProcessingFailed(ctx, app.Client, app.Database, document, triggerTag, reason); recErr != nil {
		// Keep the failure count so the tag removal is retried on the next
		// poll cycle.
		docLogger.Errorf("Removing %q tag after repeated OCR failures also failed: %v. The document will be retried on the next poll cycle.", triggerTag, recErr)
		return false
	}
	app.resetDocumentFailures(failureKindOCR, document.ID)
	return true
}

// ocrTimedOutWithProgress reports whether a run ended because the document's
// time ran out (BACKGROUND_DOCUMENT_TIMEOUT, not a shutdown) after it had
// stored new pages. Such a run is not a failure: the next one continues with
// the remaining pages.
func (app *App) ocrTimedOutWithProgress(ctx context.Context, jobID string, err error) bool {
	return ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) && app.ocrRunNewPages(jobID) > 0
}

// accountIncompleteOCR applies the failure rules to a run that finished
// without covering the whole document. A document cut by OCR_LIMIT_PAGES is
// given up on at once: another run would end the same way. Failed pages count
// like a failed run, and the next run only processes those pages.
func (app *App) accountIncompleteOCR(ctx context.Context, document Document, triggerTag, jobID string, processed *ProcessedDocument, docLogger *logrus.Entry) (gaveUp bool) {
	if processed.PageLimited {
		reason := fmt.Sprintf("OCR is incomplete (%s by OCR_LIMIT_PAGES); the text was not written", processed.IncompleteReason)
		if recErr := markProcessingFailed(ctx, app.Client, app.Database, document, triggerTag, reason); recErr != nil {
			docLogger.Errorf("Removing %q tag from a page-limited document also failed: %v", triggerTag, recErr)
			return false
		}
		app.resetDocumentFailures(failureKindOCR, document.ID)
		return true
	}
	return app.accountOCRFailure(ctx, document, triggerTag, jobID, fmt.Errorf("%w: %s", errOCRIncomplete, processed.IncompleteReason), docLogger)
}

// processAutoOcrTagDocuments handles the background auto-tagging of OCR documents
func (app *App) processAutoOcrTagDocuments(ctx context.Context) (int, error) {
	documents, err := app.Client.GetDocumentsByTag(ctx, autoOcrTag, 25)
	if err != nil {
		return 0, fmt.Errorf("error fetching documents with autoOcrTag: %w", err)
	}

	if len(documents) == 0 {
		log.Debugf("No documents with tag %s found", autoOcrTag)
		return 0, nil
	}

	log.Debugf("Found %d documents with tag %s", len(documents), autoOcrTag)

	successCount := 0
	var errs []error

	for _, document := range documents {
		processed, err := app.processAutoOcrDocument(ctx, document)
		if processed {
			successCount++
		}
		if err != nil {
			errs = append(errs, err)
			if isProviderOutage(err) {
				// The provider is not usable: the remaining documents would
				// fail the same way. They keep their tags for the next cycle.
				break
			}
		}
	}

	if len(errs) > 0 {
		return successCount, fmt.Errorf("one or more errors occurred: %w", errors.Join(errs...))
	}

	return successCount, nil
}

// processAutoOcrDocument runs auto OCR for one document. processed says the
// document was handled and left the queue as intended; a non-nil error is
// what the poll loop reports (and backs off on).
func (app *App) processAutoOcrDocument(ctx context.Context, document Document) (processed bool, err error) {
	docCtx, cancel := withBackgroundDocumentTimeout(ctx)
	defer cancel()
	docLogger := documentLogger(document.ID)
	docLogger.Info("Processing document for OCR")

	// Skip OCR if the document already has the OCR complete tag and tagging is enabled
	if app.pdfOCRTagging {
		if containsTagCaseInsensitive(document.Tags, app.pdfOCRCompleteTag) {
			docLogger.Infof("Document already has OCR complete tag '%s', skipping OCR processing", app.pdfOCRCompleteTag)

			// Remove only the autoOcrTag to take it out of the processing queue
			// while preserving the OCR complete tag
			err = app.Client.UpdateDocuments(docCtx, []DocumentSuggestion{
				{
					ID:               document.ID,
					OriginalDocument: document,
					RemoveTags:       []string{autoOcrTag},
				},
			}, app.Database, false)

			if err != nil {
				docLogger.Errorf("Update to remove autoOcrTag failed: %v", err)
				return false, fmt.Errorf("document %d update error: %w", document.ID, err)
			}

			docLogger.Info("Successfully removed auto OCR tag")
			return true, nil
		}
	}

	options := app.effectiveOCRDefaults()
	options.ExistingContent = document.Content

	// Whether metadata is generated after OCR: the global setting, unless a
	// re-transcription request for this document says otherwise.
	classifyAfterOCR := autoOcrThenClassify
	requeue := lookupOCRRequeue(app.Database, document.ID)
	if requeue != nil {
		classifyAfterOCR = requeue.Classify
		docLogger.Infof("Re-transcription was requested for this document (generate metadata afterwards: %v)", requeue.Classify)
	}

	// Every auto run is tracked exactly like a manual one: registered in
	// the in-memory job store (live progress) and persisted as an OCR Run
	// (Activity log), so hands-off users can audit what happened.
	jobID := generateJobID()
	jobStore.addJob(&Job{
		ID:         jobID,
		DocumentID: document.ID,
		Status:     "in_progress",
		CreatedAt:  time.Now(),
		UpdatedAt:  time.Now(),
		Options:    options,
	})
	if err := CreateOCRRun(app.Database, &OCRRun{
		JobID:           jobID,
		DocumentID:      document.ID,
		DocumentTitle:   document.Title,
		Trigger:         "auto",
		LimitPages:      options.LimitPages,
		ProcessMode:     options.ProcessMode,
		UploadPDF:       options.UploadPDF,
		UploadMode:      options.UploadMode,
		ReplaceOriginal: options.ReplaceOriginal,
		CopyMetadata:    options.CopyMetadata,
		Provider:        app.getOCRProviderLabel(),
		PDFAction:       "none",
	}); err != nil {
		docLogger.Warnf("Failed to persist auto OCR run: %v", err)
	}

	// Use the DocumentProcessor interface instead of calling the method directly
	var processedDoc *ProcessedDocument
	if app.docProcessor != nil {
		// Use injected processor if available
		processedDoc, err = app.docProcessor.ProcessDocumentOCR(docCtx, document.ID, options, jobID)
	} else {
		// Use the app's own implementation if no processor is injected
		processedDoc, err = app.ProcessDocumentOCR(docCtx, document.ID, options, jobID)
	}

	pagesDone, totalPages := jobStore.progress(jobID)
	if err != nil {
		docLogger.Errorf("OCR processing failed: %v", err)
		jobStore.updateJobStatus(jobID, "failed", err.Error())
		finishOCRRunLogged(app, jobID, "failed", err.Error(), pagesDone, totalPages, "", "")
		// Failed runs are pruned too (see the workflow OCR path).
		if pruneErr := PruneOCRRuns(app.Database, document.ID); pruneErr != nil {
			docLogger.Warnf("Failed to prune OCR runs: %v", pruneErr)
		}

		if app.ocrTimedOutWithProgress(ctx, jobID, err) {
			// Not a failure and not an error for the loop to back off on: the
			// document simply needs more than one cycle.
			docLogger.Infof("The document's time (BACKGROUND_DOCUMENT_TIMEOUT) ran out after %d new pages were stored; the next cycle continues with the remaining pages", app.ocrRunNewPages(jobID))
			return false, nil
		}
		if gaveUp := app.accountOCRFailure(ctx, document, autoOcrTag, jobID, err, docLogger); gaveUp {
			// The document is out of the queue now; don't let its handled
			// error keep the whole loop in backoff.
			return ocrSkipFailedDocuments, nil
		}
		return false, fmt.Errorf("document %d OCR error: %w", document.ID, err)
	}
	if processedDoc == nil {
		app.resetDocumentFailures(failureKindOCR, document.ID)
		docLogger.Info("OCR processing skipped for document")
		jobStore.updateJobStatus(jobID, "completed", "Skipped (already processed)")
		finishOCRRunLogged(app, jobID, "completed", "", pagesDone, totalPages, "none", "Skipped (already processed)")
		return false, nil
	}
	jobStore.updateJobStatus(jobID, "completed", processedDoc.Text)
	finishOCRRunLogged(app, jobID, "completed", "", pagesDone, totalPages, processedDoc.PDFAction, processedDoc.PDFDetail)
	if err := PruneOCRRuns(app.Database, document.ID); err != nil {
		docLogger.Warnf("Failed to prune OCR runs: %v", err)
	}
	docLogger.Debug("OCR processing completed")

	// The one gate for writing OCR text and the OCR-complete tag. A result
	// that does not cover every page leaves the document in paperless-ngx
	// untouched: no content, no complete tag, no classification from a part
	// of the text.
	documentSuggestion, gateErr := app.ocrWriteBack(document, processedDoc, []string{autoOcrTag})
	if gateErr != nil {
		docLogger.Warnf("OCR did not cover the whole document (%s); nothing is written to paperless-ngx", processedDoc.IncompleteReason)
		if gaveUp := app.accountIncompleteOCR(ctx, document, autoOcrTag, jobID, processedDoc, docLogger); gaveUp {
			return false, nil
		}
		return false, fmt.Errorf("document %d OCR error: %w", document.ID, gateErr)
	}
	// OCR itself succeeded — a previous failure streak is over, whatever the
	// update below does.
	app.resetDocumentFailures(failureKindOCR, document.ID)
	if len(documentSuggestion.AddTags) > 0 {
		docLogger.Infof("Adding OCR complete tag '%s'", app.pdfOCRCompleteTag)
	}

	// A provider problem during classification is reported after the OCR
	// text is safely written, so the loop pauses without losing the OCR.
	var outageErr error
	if classifyAfterOCR {
		docLogger.Info("Chaining into classification after OCR")
		classifyErr := app.classifyAfterOCR(docCtx, document, processedDoc, &documentSuggestion, docLogger)
		switch {
		case classifyErr == nil:
			docLogger.Info("Classification after OCR completed successfully")
		case ctx.Err() != nil || docCtx.Err() != nil || isProviderOutage(classifyErr) || errors.Is(classifyErr, errClassifyFetch):
			// Not this document's fault: the provider is not usable, the
			// document's time ran out during OCR, or paperless-ngx did not
			// answer. The OCR text is saved, and the document goes into the
			// classification queue instead of being left without metadata.
			docLogger.Warnf("Classification after OCR could not run (%s); the OCR text is saved and the document is queued for classification with the %q tag", shortError(classifyErr), autoTag)
			if autoTag != "" {
				documentSuggestion.AddTags = append(documentSuggestion.AddTags, autoTag)
			}
			if isProviderOutage(classifyErr) {
				outageErr = fmt.Errorf("document %d classification after OCR: %w", document.ID, classifyErr)
			}
		default:
			// The document's OCR is complete and saved, but it has no
			// generated metadata. Mark it so that it is not silently left
			// unclassified.
			docLogger.Errorf("Classification after OCR failed; the OCR text is saved and the document is marked with %q: %v", failTag, classifyErr)
			if failTag != "" {
				documentSuggestion.AddTags = append(documentSuggestion.AddTags, failTag)
			}
		}
	}

	// Skip updating the original document if it was actually replaced (deleted) during OCR.
	// The replacement document will be processed as a new document on the next cycle.
	if options.ReplaceOriginal && processedDoc.ReplacedOriginal {
		docLogger.Info("Skipping tag update for replaced document (original was deleted)")
	} else {
		// The write runs on its own clock: a document that used up its
		// deadline on OCR and classification must still be stored.
		writeCtx, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), backgroundWriteTimeout)
		err = app.Client.UpdateDocuments(writeCtx, []DocumentSuggestion{documentSuggestion}, app.Database, false)
		cancelWrite()
		if err != nil {
			var partial *PartialUpdateError
			if errors.As(err, &partial) {
				markOCRRunApplied(app.Database, jobID)
				deleteOCRRequeue(app.Database, document.ID)
				applyFailTagAfterPartialSuccess(ctx, app.Client, app.Database, partial.DocumentID, partial.DroppedFields)
				// Treat as a (partial) success: tag was removed, fail tag applied.
				docLogger.Info("Successfully processed document OCR (with partial-update fail-tag marker)")
				return true, outageErr
			}
			docLogger.Errorf("Update after OCR failed: %v", err)
			recoverFromFailedUpdate(ctx, app.Client, app.Database, document, autoOcrTag)
			return false, fmt.Errorf("document %d update error: %w", document.ID, err)
		}
	}
	markOCRRunApplied(app.Database, jobID)
	deleteOCRRequeue(app.Database, document.ID)

	docLogger.Info("Successfully processed document OCR")
	return true, outageErr
}

// errClassifyFetch marks a classification that could not start because the
// document could not be read back from paperless-ngx.
var errClassifyFetch = errors.New("could not fetch the document for classification")

// classifyAfterOCR generates metadata from the fresh OCR text and merges it
// into the update that writes the OCR result. The classification itself is
// classifyDocument; this only orchestrates it.
func (app *App) classifyAfterOCR(ctx context.Context, document Document, processedDoc *ProcessedDocument, documentSuggestion *DocumentSuggestion, docLogger *logrus.Entry) error {
	classifyDoc, fetchErr := app.Client.GetDocument(ctx, document.ID)
	if fetchErr != nil {
		return fmt.Errorf("%w: %w", errClassifyFetch, fetchErr)
	}
	classifyDoc.Content = processedDoc.Text
	refreshCustomFieldsCache(ctx, app.Client)

	classifySuggestion, classifyErr := app.classifyDocument(ctx, classifyDoc, docLogger)
	if classifyErr != nil {
		return classifyErr
	}
	documentSuggestion.SuggestedTitle = classifySuggestion.SuggestedTitle
	documentSuggestion.SuggestedCorrespondent = classifySuggestion.SuggestedCorrespondent
	documentSuggestion.SuggestedDocumentType = classifySuggestion.SuggestedDocumentType
	documentSuggestion.SuggestedCreatedDate = classifySuggestion.SuggestedCreatedDate
	documentSuggestion.SuggestedCustomFields = classifySuggestion.SuggestedCustomFields
	documentSuggestion.SuggestedSummary = classifySuggestion.SuggestedSummary
	documentSuggestion.CustomFieldsWriteMode = classifySuggestion.CustomFieldsWriteMode
	documentSuggestion.CustomFieldsEnable = classifySuggestion.CustomFieldsEnable
	documentSuggestion.FailedFields = classifySuggestion.FailedFields

	for _, tag := range classifySuggestion.SuggestedTags {
		if !containsTagCaseInsensitive(documentSuggestion.SuggestedTags, tag) {
			documentSuggestion.SuggestedTags = append(documentSuggestion.SuggestedTags, tag)
		}
	}
	documentSuggestion.KeepOriginalTags = true

	for _, tag := range append(classifySuggestion.RemoveTags, autoTag) {
		if !containsTagCaseInsensitive(documentSuggestion.RemoveTags, tag) {
			documentSuggestion.RemoveTags = append(documentSuggestion.RemoveTags, tag)
		}
	}
	for _, tag := range classifySuggestion.AddTags {
		if !containsTagCaseInsensitive(documentSuggestion.AddTags, tag) {
			documentSuggestion.AddTags = append(documentSuggestion.AddTags, tag)
		}
	}
	return nil
}

// lookupOCRRequeue returns the pending re-transcription request of a
// document, or nil.
func lookupOCRRequeue(db *gorm.DB, documentID int) *OCRRequeue {
	if db == nil {
		return nil
	}
	ocrDBMu.Lock()
	defer ocrDBMu.Unlock()
	var requeue OCRRequeue
	if err := db.Where("document_id = ?", documentID).First(&requeue).Error; err != nil {
		return nil
	}
	return &requeue
}

// deleteOCRRequeue removes the re-transcription request of a document once
// it has been served.
func deleteOCRRequeue(db *gorm.DB, documentID int) {
	if db == nil {
		return
	}
	ocrDBMu.Lock()
	defer ocrDBMu.Unlock()
	if err := db.Where("document_id = ?", documentID).Delete(&OCRRequeue{}).Error; err != nil {
		log.Debugf("Could not remove the re-transcription request of document %d: %v", documentID, err)
	}
}
