package main

import (
	"context"
	"errors"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

var (
	jobCancellersMu sync.Mutex
	jobCancellers   = make(map[string]context.CancelFunc)

	reOcrCancellersMu sync.Mutex
	reOcrCancellers   = make(map[string]context.CancelFunc)
)

// Job represents an OCR job
type Job struct {
	ID         string
	DocumentID int
	Status     string // "pending", "in_progress", "completed", "failed", "cancelled"
	Result     string // OCR result (combined text) or error message
	CreatedAt  time.Time
	UpdatedAt  time.Time
	PagesDone  int        // Number of pages processed
	TotalPages int        // Total number of pages in the document
	Options    OCROptions // OCR processing options
}

// JobStore manages jobs and their statuses
type JobStore struct {
	sync.RWMutex
	jobs map[string]*Job
}

var (
	logger = logrus.New()

	jobStore = &JobStore{
		jobs: make(map[string]*Job),
	}
	jobQueue = make(chan *Job, 100) // Buffered channel with capacity of 100 jobs
)

func init() {

	// Initialize logger
	logger.SetOutput(os.Stdout)
	logger.SetFormatter(&logrus.TextFormatter{
		FullTimestamp: true,
	})
	logger.SetLevel(logrus.InfoLevel)
	logger.WithField("prefix", "OCR_JOB")
}

// jobLogFields describes a job for the log without its content. A job
// carries the document's text (the OCR result, and any existing content
// passed in its options), which must not end up in the application log at
// the default level: only the length of the result is reported.
func jobLogFields(job *Job) logrus.Fields {
	return logrus.Fields{
		"job_id":        job.ID,
		"document_id":   job.DocumentID,
		"status":        job.Status,
		"pages_done":    job.PagesDone,
		"total_pages":   job.TotalPages,
		"result_length": len(job.Result),
	}
}

func generateJobID() string {
	return uuid.New().String()
}

// maxOCRJobs caps the in-memory OCR job store; terminal jobs are evicted
// oldest-first so a long-running server does not accumulate them without bound.
// (The durable record lives in the OCRRun table, which has its own pruning.)
const maxOCRJobs = 200

func (store *JobStore) addJob(job *Job) {
	store.Lock()
	defer store.Unlock()
	job.PagesDone = 0 // Initialize PagesDone to 0
	store.jobs[job.ID] = job
	store.evictOldestTerminalLocked()
	logger.WithFields(jobLogFields(job)).Info("Job added")
}

// evictOldestTerminalLocked drops the oldest finished jobs while over capacity.
// Callers must hold the write lock; in-flight jobs are never evicted.
func (store *JobStore) evictOldestTerminalLocked() {
	if len(store.jobs) <= maxOCRJobs {
		return
	}
	type terminal struct {
		id      string
		updated time.Time
	}
	var candidates []terminal
	for id, j := range store.jobs {
		switch j.Status {
		case "completed", "failed", "cancelled":
			candidates = append(candidates, terminal{id, j.UpdatedAt})
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].updated.Before(candidates[j].updated)
	})
	for _, c := range candidates {
		if len(store.jobs) <= maxOCRJobs {
			break
		}
		delete(store.jobs, c.id)
	}
}

func (store *JobStore) getJob(jobID string) (*Job, bool) {
	store.RLock()
	defer store.RUnlock()
	job, exists := store.jobs[jobID]
	return job, exists
}

func (store *JobStore) GetAllJobs() []*Job {
	store.RLock()
	defer store.RUnlock()

	jobs := make([]*Job, 0, len(store.jobs))
	for _, job := range store.jobs {
		jobs = append(jobs, job)
	}

	sort.Slice(jobs, func(i, j int) bool {
		return jobs[i].CreatedAt.After(jobs[j].CreatedAt)
	})

	return jobs
}

func (store *JobStore) updateJobStatus(jobID, status, result string) {
	store.Lock()
	defer store.Unlock()
	if job, exists := store.jobs[jobID]; exists {
		job.Status = status
		if result != "" {
			job.Result = result
		}
		job.UpdatedAt = time.Now()
		logger.WithFields(jobLogFields(job)).Info("Job status updated")
		if result != "" {
			logger.WithField("job_id", job.ID).Debugf("Job result: %s", result)
		}
	}
}

func (store *JobStore) updatePagesDone(jobID string, pagesDone int) {
	store.Lock()
	defer store.Unlock()
	if job, exists := store.jobs[jobID]; exists {
		job.PagesDone = pagesDone
		job.UpdatedAt = time.Now()
		logger.WithFields(jobLogFields(job)).Info("Job pages done updated")
	}
}

// setTotalPages records the document's page count on a job.
func (store *JobStore) setTotalPages(jobID string, totalPages int) {
	if jobID == "" {
		return
	}
	store.Lock()
	defer store.Unlock()
	if job, exists := store.jobs[jobID]; exists {
		job.TotalPages = totalPages
	}
}

// progress returns the current page counters of a job.
func (store *JobStore) progress(jobID string) (pagesDone, totalPages int) {
	store.RLock()
	defer store.RUnlock()
	if job, exists := store.jobs[jobID]; exists {
		return job.PagesDone, job.TotalPages
	}
	return 0, 0
}

// errOCRQueueFull is returned when no further manual OCR job can be queued.
var errOCRQueueFull = errors.New("the OCR job queue is full")

// ocrSubmitMu makes checking for a duplicate, checking for room and queueing
// one step. Only submitters add to the queue, so room found here is still
// there when the job is sent.
var ocrSubmitMu sync.Mutex

// activeJobForDocument returns the job of a document that is waiting or
// running, if there is one.
func (store *JobStore) activeJobForDocument(documentID int) *Job {
	store.RLock()
	defer store.RUnlock()
	for _, job := range store.jobs {
		if job.DocumentID == documentID && (job.Status == "pending" || job.Status == "in_progress") {
			return job
		}
	}
	return nil
}

// claimPendingJob moves a queued job to in_progress. It returns false when
// the job was cancelled while it waited, so the worker drops it.
func (store *JobStore) claimPendingJob(jobID string) bool {
	store.Lock()
	defer store.Unlock()
	job, exists := store.jobs[jobID]
	if !exists || job.Status != "pending" {
		return false
	}
	job.Status = "in_progress"
	job.UpdatedAt = time.Now()
	logger.WithFields(jobLogFields(job)).Info("Job status updated")
	return true
}

// cancelPendingJob marks a job that is still waiting as cancelled. It returns
// false when the job is not waiting (any more).
func (store *JobStore) cancelPendingJob(jobID string) bool {
	store.Lock()
	defer store.Unlock()
	job, exists := store.jobs[jobID]
	if !exists || job.Status != "pending" {
		return false
	}
	job.Status = "cancelled"
	job.Result = "Job cancelled by user"
	job.UpdatedAt = time.Now()
	logger.WithFields(jobLogFields(job)).Info("Job status updated")
	return true
}

// submitOCRJob queues a manual OCR run for a document and records it as an
// OCR run. It never blocks:
//
//   - a document that already has a job waiting or running (a manual one or
//     an automatic one) gets no second job; the existing job's id is returned
//     with duplicate set, so two requests cannot transcribe, and pay for, the
//     same document at the same time;
//   - when the queue is full it returns errOCRQueueFull instead of waiting
//     for room.
func (app *App) submitOCRJob(documentID int, documentTitle string, options OCROptions) (jobID string, duplicate bool, err error) {
	ocrSubmitMu.Lock()
	defer ocrSubmitMu.Unlock()

	if active := jobStore.activeJobForDocument(documentID); active != nil {
		return active.ID, true, nil
	}
	if len(jobQueue) >= cap(jobQueue) {
		return "", false, errOCRQueueFull
	}

	jobID = generateJobID()
	job := &Job{
		ID:         jobID,
		DocumentID: documentID,
		Status:     "pending",
		CreatedAt:  time.Now(),
		UpdatedAt:  time.Now(),
		Options:    options,
	}
	// The run record must exist before a worker can pick the job up.
	run := &OCRRun{
		JobID:            jobID,
		DocumentID:       documentID,
		DocumentTitle:    documentTitle,
		Trigger:          "manual",
		LimitPages:       options.LimitPages,
		ProcessMode:      options.ProcessMode,
		UploadPDF:        options.UploadPDF,
		UploadMode:       options.UploadMode,
		ReplaceOriginal:  options.ReplaceOriginal,
		CopyMetadata:     options.CopyMetadata,
		PromptOverridden: options.PromptOverride != "",
		PromptOverride:   options.PromptOverride,
		Provider:         app.getOCRProviderLabel(),
		PDFAction:        "none",
	}
	if err := CreateOCRRun(app.Database, run); err != nil {
		log.Warnf("Failed to persist OCR run for job %s: %v", jobID, err)
	}

	jobStore.addJob(job)
	jobQueue <- job
	return jobID, false, nil
}

// cancelOCRJob stops a manual OCR job: a running one through its context, a
// waiting one by marking it cancelled so that no worker starts it. It
// returns false when there is no such job to stop.
func (app *App) cancelOCRJob(jobID string) bool {
	jobCancellersMu.Lock()
	cancel, running := jobCancellers[jobID]
	jobCancellersMu.Unlock()
	if running {
		cancel()
		return true
	}
	if jobStore.cancelPendingJob(jobID) {
		finishOCRRunLogged(app, jobID, "cancelled", "Job cancelled by user before it started", 0, 0, "", "")
		logger.Infof("Job cancelled while waiting: %s", jobID)
		return true
	}
	// The worker may have claimed the job between the two checks.
	jobCancellersMu.Lock()
	cancel, running = jobCancellers[jobID]
	jobCancellersMu.Unlock()
	if running {
		cancel()
		return true
	}
	return false
}

// cancelRunningOCRJobs cancels every manual OCR job that is running, so a
// shutdown does not wait for, or cut off without notice, a job that may take
// many minutes. The pages a job already stored are kept and are reused when
// the document is transcribed again. It returns the number of jobs cancelled.
func cancelRunningOCRJobs() int {
	jobCancellersMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(jobCancellers))
	for _, cancel := range jobCancellers {
		cancels = append(cancels, cancel)
	}
	jobCancellersMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return len(cancels)
}

func startWorkerPool(app *App, numWorkers int) {
	for i := 0; i < numWorkers; i++ {
		go func(workerID int) {
			logger.Infof("Worker %d started", workerID)
			for job := range jobQueue {
				logger.Infof("Worker %d processing job: %s", workerID, job.ID)
				processJob(app, job)
			}
		}(i)
	}
}

func processJob(app *App, job *Job) {
	jobCtx, cancel := context.WithCancel(context.Background())
	// Register the canceller before the job counts as running, so a stop
	// request always finds either a waiting job or a canceller.
	jobCancellersMu.Lock()
	jobCancellers[job.ID] = cancel
	jobCancellersMu.Unlock()
	if !jobStore.claimPendingJob(job.ID) {
		cancel()
		jobCancellersMu.Lock()
		delete(jobCancellers, job.ID)
		jobCancellersMu.Unlock()
		logger.Infof("Job %s was cancelled before it started; skipping it", job.ID)
		return
	}
	defer func() {
		cancel()
		jobCancellersMu.Lock()
		delete(jobCancellers, job.ID)
		jobCancellersMu.Unlock()
	}()

	// Create OCR options from job options or the effective defaults
	// (settings-persisted values override env-derived ones).
	options := job.Options
	if (options == OCROptions{}) {
		options = app.effectiveOCRDefaults()
	}

	processedDoc, err := app.ProcessDocumentOCR(jobCtx, job.DocumentID, options, job.ID)
	pagesDone, totalPages := jobStore.progress(job.ID)
	if err != nil {
		if jobCtx.Err() == context.Canceled {
			jobStore.updateJobStatus(job.ID, "cancelled", "Job cancelled by user")
			finishOCRRunLogged(app, job.ID, "cancelled", "Job cancelled by user", pagesDone, totalPages, "", "")
			logger.Infof("Job cancelled: %s", job.ID)
		} else {
			logger.Errorf("Error processing document OCR for job %s: %v", job.ID, err)
			jobStore.updateJobStatus(job.ID, "failed", err.Error())
			finishOCRRunLogged(app, job.ID, "failed", err.Error(), pagesDone, totalPages, "", "")
		}
		return
	}
	if processedDoc == nil {
		logger.Infof("OCR processing skipped for job %s (document %d)", job.ID, job.DocumentID)
		jobStore.updateJobStatus(job.ID, "completed", "Skipped (already processed or other reason)")
		finishOCRRunLogged(app, job.ID, "completed", "", pagesDone, totalPages, "none", "Skipped (already processed)")
		return
	}

	jobStore.updateJobStatus(job.ID, "completed", processedDoc.Text)
	finishOCRRunLogged(app, job.ID, "completed", "", pagesDone, totalPages, processedDoc.PDFAction, processedDoc.PDFDetail)
	if err := PruneOCRRuns(app.Database, job.DocumentID); err != nil {
		logger.Warnf("Failed to prune OCR runs for document %d: %v", job.DocumentID, err)
	}
	if !processedDoc.Complete && !processedDoc.Skipped {
		logger.Warnf("Job %s finished, but the document is not complete (%s); its text cannot be applied to the document", job.ID, processedDoc.IncompleteReason)
	}
	logger.Infof("Job completed: %s", job.ID)
}

// finishOCRRunLogged persists the run outcome; persistence problems are
// logged, never fatal for the job itself.
func finishOCRRunLogged(app *App, jobID, status, errorMsg string, pagesDone, totalPages int, pdfAction, pdfDetail string) {
	if err := FinishOCRRun(app.Database, jobID, status, errorMsg, pagesDone, totalPages, pdfAction, pdfDetail); err != nil {
		logger.Warnf("Failed to persist OCR run outcome for job %s: %v", jobID, err)
	}
}
