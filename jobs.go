package main

import (
	"context"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// jobRetention is how long terminal (completed/failed/cancelled) jobs are kept
// in memory before being pruned, so the in-memory job store doesn't grow without
// bound (each completed job otherwise retains the full OCR text forever).
const jobRetention = 1 * time.Hour

// Cancellation registries. jobCancellers maps a queued OCR job ID to the cancel
// func for its in-flight context; reOcrCancellers does the same for interactive
// re-OCR requests keyed by document. The HTTP cancel handlers look up and invoke
// these to abort work. Each map has its own mutex and must only be accessed while
// holding it.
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

// JobStore is the in-memory registry of OCR jobs and their statuses. It embeds an
// sync.RWMutex that guards the jobs map; every method takes the appropriate lock,
// and the read accessors (getJob, GetAllJobs) hand back copies of the Job structs
// so callers can never observe a Job while a worker goroutine mutates it in place.
type JobStore struct {
	sync.RWMutex
	jobs map[string]*Job
}

var (
	// logger is this package's own logrus instance, separate from main's `log`.
	logger = logrus.New()

	// jobStore holds every known OCR job; jobs are pruned once terminal and aged
	// out (see pruneLocked / jobRetention).
	jobStore = &JobStore{
		jobs: make(map[string]*Job),
	}
	// jobQueue hands jobs to the worker pool. It is buffered (capacity 100) so the
	// HTTP enqueue path does not block while workers are busy; a full queue blocks
	// the sender until a worker drains a slot.
	jobQueue = make(chan *Job, 100)
)

// init configures this package's logger (stdout, full timestamps, info level).
func init() {
	logger.SetOutput(os.Stdout)
	logger.SetFormatter(&logrus.TextFormatter{
		FullTimestamp: true,
	})
	logger.SetLevel(logrus.InfoLevel)
}

// generateJobID returns a fresh, unique job identifier (a random UUID).
func generateJobID() string {
	return uuid.New().String()
}

// addJob stores a new job (resetting its PagesDone to 0), then prunes aged-out
// terminal jobs. Safe for concurrent use.
func (store *JobStore) addJob(job *Job) {
	store.Lock()
	defer store.Unlock()
	job.PagesDone = 0 // Initialize PagesDone to 0
	store.jobs[job.ID] = job
	store.pruneLocked()
	logger.Infof("Job added: id=%s document=%d", job.ID, job.DocumentID)
}

// pruneLocked removes terminal jobs older than jobRetention. Caller must hold the
// write lock.
func (store *JobStore) pruneLocked() {
	cutoff := time.Now().Add(-jobRetention)
	for id, job := range store.jobs {
		switch job.Status {
		case "completed", "failed", "cancelled":
			if job.UpdatedAt.Before(cutoff) {
				delete(store.jobs, id)
			}
		}
	}
}

// getJob returns a snapshot copy of the job so callers can read its fields
// without racing the worker goroutine that mutates the stored job under lock.
func (store *JobStore) getJob(jobID string) (*Job, bool) {
	store.RLock()
	defer store.RUnlock()
	job, exists := store.jobs[jobID]
	if !exists {
		return nil, false
	}
	jobCopy := *job
	return &jobCopy, true
}

// GetAllJobs returns snapshot copies of every job (see getJob).
func (store *JobStore) GetAllJobs() []*Job {
	store.RLock()
	defer store.RUnlock()

	jobs := make([]*Job, 0, len(store.jobs))
	for _, job := range store.jobs {
		jobCopy := *job
		jobs = append(jobs, &jobCopy)
	}

	sort.Slice(jobs, func(i, j int) bool {
		return jobs[i].CreatedAt.After(jobs[j].CreatedAt)
	})

	return jobs
}

// updateJobStatus transitions a job to the given status and refreshes UpdatedAt. A
// non-empty result replaces the job's Result (OCR text or error message); an empty
// result leaves the existing value untouched. Unknown job IDs are ignored. Safe for
// concurrent use.
func (store *JobStore) updateJobStatus(jobID, status, result string) {
	store.Lock()
	defer store.Unlock()
	if job, exists := store.jobs[jobID]; exists {
		job.Status = status
		if result != "" {
			job.Result = result
		}
		job.UpdatedAt = time.Now()
		logger.Infof("Job status updated: id=%s status=%s", job.ID, job.Status)
	}
}

// updatePagesDone records OCR progress (pages completed) for a job and refreshes
// UpdatedAt. Unknown job IDs are ignored. Safe for concurrent use.
func (store *JobStore) updatePagesDone(jobID string, pagesDone int) {
	store.Lock()
	defer store.Unlock()
	if job, exists := store.jobs[jobID]; exists {
		job.PagesDone = pagesDone
		job.UpdatedAt = time.Now()
		logger.Infof("Job pages done updated: id=%s pages=%d/%d", job.ID, job.PagesDone, job.TotalPages)
	}
}

// setTotalPages records the document's total page count under lock.
func (store *JobStore) setTotalPages(jobID string, totalPages int) {
	store.Lock()
	defer store.Unlock()
	if job, exists := store.jobs[jobID]; exists {
		job.TotalPages = totalPages
		job.UpdatedAt = time.Now()
	}
}

// startWorkerPool launches numWorkers goroutines that each drain jobQueue and run
// processJob for every job received. The workers run until jobQueue is closed.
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

// processJob runs a single OCR job end to end: it marks the job in_progress,
// registers a cancel func so the job can be aborted via jobCancellers, clears any
// stale page results, runs OCR, and records the terminal status (completed, failed,
// or cancelled). A panic during processing is recovered and recorded as a failure
// so it cannot bring down the worker or daemon.
func processJob(app *App, job *Job) {
	// A panic in OCR processing (e.g. a nil vision provider) must not take down
	// the whole worker/daemon — recover and mark the job failed instead.
	defer func() {
		if r := recover(); r != nil {
			logger.Errorf("Recovered from panic processing OCR job %s: %v", job.ID, r)
			jobStore.updateJobStatus(job.ID, "failed", fmt.Sprintf("internal error: %v", r))
		}
	}()

	jobStore.updateJobStatus(job.ID, "in_progress", "")

	jobCtx, cancel := context.WithCancel(context.Background())
	jobCancellersMu.Lock()
	jobCancellers[job.ID] = cancel
	jobCancellersMu.Unlock()
	defer func() {
		cancel()
		jobCancellersMu.Lock()
		delete(jobCancellers, job.ID)
		jobCancellersMu.Unlock()
	}()

	// Delete old OCR page results for this document before starting new OCR
	if err := DeleteOcrPageResults(app.Database, job.DocumentID); err != nil {
		logger.Errorf("Failed to delete old OCR page results for document %d: %v", job.DocumentID, err)
		// Continue processing even if deletion fails
	}

	// Create OCR options from job options or app defaults
	options := job.Options
	if (options == OCROptions{}) {
		// Use app defaults if job options are not set
		options = OCROptions{
			UploadPDF:       app.pdfUpload,
			ReplaceOriginal: app.pdfReplace,
			CopyMetadata:    app.pdfCopyMetadata,
			LimitPages:      limitOcrPages,
		}
	}

	processedDoc, err := app.ProcessDocumentOCR(jobCtx, job.DocumentID, options, job.ID)
	if err != nil {
		if jobCtx.Err() == context.Canceled {
			jobStore.updateJobStatus(job.ID, "cancelled", "Job cancelled by user")
			logger.Infof("Job cancelled: %s", job.ID)
		} else {
			logger.Errorf("Error processing document OCR for job %s: %v", job.ID, err)
			jobStore.updateJobStatus(job.ID, "failed", err.Error())
		}
		return
	}
	if processedDoc == nil {
		logger.Infof("OCR processing skipped for job %s (document %d)", job.ID, job.DocumentID)
		jobStore.updateJobStatus(job.ID, "completed", "Skipped (already processed or other reason)")
		return
	}

	jobStore.updateJobStatus(job.ID, "completed", processedDoc.Text)
	logger.Infof("Job completed: %s", job.ID)
}
