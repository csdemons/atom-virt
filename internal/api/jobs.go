package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	"atom-virt/internal/store"
)

// jobFunc is the work a background job performs. progress is called with a
// percentage and a short stage; it is safe to call from the worker goroutine.
type jobFunc func(ctx context.Context, progress func(percent int, stage string)) error

// taskIDKey carries the current task ID inside a job context.
type taskIDKey struct{}

// taskIDFrom returns the task ID a job is running under, or " outside a job.
func taskIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(taskIDKey{}).(string)
	return id
}

// jobs owns the cancellation handles of the running background jobs.
type jobs struct {
	mu      sync.Mutex
	cancels map[string]context.CancelFunc
}

func newJobs() *jobs {
	return &jobs{cancels: make(map[string]context.CancelFunc)}
}

// startJob records a task and runs fn in the background.
func (s *Server) startJob(kind, target, actor string, fn jobFunc) (store.Task, error) {
	task, err := s.st.StartTask(kind, target, actor)
	if err != nil {
		return store.Task{}, err
	}
	if err := s.st.MarkTaskCancellable(task.ID); err != nil {
		return store.Task{}, err
	}
	task.Cancellable = true
	ctx, cancel := context.WithCancel(context.Background())
	// The task ID travels in the context so a handler can attach warnings to the
	// job it belongs to without knowing the job machinery.
	ctx = context.WithValue(ctx, taskIDKey{}, task.ID)
	s.jobs.mu.Lock()
	s.jobs.cancels[task.ID] = cancel
	s.jobs.mu.Unlock()

	go func() {
		defer func() {
			s.jobs.mu.Lock()
			delete(s.jobs.cancels, task.ID)
			s.jobs.mu.Unlock()
			cancel()
		}()

		var lastReport time.Time
		progress := func(percent int, stage string) {
			// Writing to state.json on every step would turn progress into a
			// bottleneck; once a second is enough for a human.
			if time.Since(lastReport) < time.Second && percent < 100 {
				return
			}
			lastReport = time.Now()
			_ = s.st.UpdateTask(task.ID, percent, stage)
		}

		err := fn(ctx, progress)
		if ctx.Err() == context.Canceled {
			_ = s.st.CancelTask(task.ID)
			return
		}
		_ = s.st.FinishTask(task.ID, err)
	}()

	return *task, nil
}

// runAsync executes an existing handler as a background job.
//
// The handler keeps writing its normal HTTP response into a recorder, so there
// is exactly one implementation of each operation; the caller gets a task id
// instead of a body. This is how import, backup and restore became background
// jobs without duplicating their logic.
func (s *Server) runAsync(w http.ResponseWriter, r *http.Request, kind, target string, handler http.HandlerFunc) {
	actor := PrincipalFrom(r.Context()).Name
	// The body is read now: the server closes r.Body when the handler returns,
	// so a cloned request that still pointed at it would fail with "invalid Read
	// on closed Body" inside the job.
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
	}
	req := r.Clone(context.Background())
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	// The handler checks the same query again; without stripping it the inner
	// call would start another job, and another, forever.
	if q := req.URL.Query(); q.Has("async") {
		q.Del("async")
		req.URL.RawQuery = q.Encode()
	}

	task, err := s.startJob(kind, target, actor, func(ctx context.Context, progress func(int, string)) error {
		progress(5, "начало")
		rec := httptest.NewRecorder()
		handler(rec, req.WithContext(ctx))
		if rec.Code >= 400 {
			return errors.New(errorMessage(rec.Body.Bytes(), rec.Code))
		}
		// A warning is not a failure, but a background run that swallows it looks
		// cleaner than the operation really was.
		var payload struct {
			Warnings []string `json:"warnings"`
		}
		if jsonErr := json.Unmarshal(rec.Body.Bytes(), &payload); jsonErr == nil {
			if len(payload.Warnings) > 0 {
				if warnErr := s.st.AddTaskWarnings(taskIDFrom(ctx), payload.Warnings); warnErr != nil {
					log.Printf("не удалось сохранить предупреждения задачи: %v", warnErr)
				}
			}
		}
		progress(100, "готово")
		return nil
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]interface{}{
		"async": true,
		"task":  task,
	})
}

// errorMessage digs the human-readable message out of our error envelope.
func errorMessage(body []byte, code int) string {
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil && envelope.Error.Message != "" {
		return envelope.Error.Message
	}
	return "операция завершилась с кодом " + strconv.Itoa(code)
}

// WaitJobs waits until no background job is running, up to the timeout. It is
// used on shutdown and by tests: killing the process mid-write leaves the
// metadata half-saved.
func (s *Server) WaitJobs(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		s.jobs.mu.Lock()
		n := len(s.jobs.cancels)
		s.jobs.mu.Unlock()
		if n == 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// CancelJobs asks every running job to stop.
func (s *Server) CancelJobs() {
	s.jobs.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.jobs.cancels))
	for _, c := range s.jobs.cancels {
		cancels = append(cancels, c)
	}
	s.jobs.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

// cancelJob stops a running job. The worker notices at its next checkpoint.
func (s *Server) cancelJob(id string) error {
	s.jobs.mu.Lock()
	cancel, ok := s.jobs.cancels[id]
	s.jobs.mu.Unlock()
	if !ok {
		return store.ErrNotFound
	}
	cancel()
	return nil
}

// wantsAsync reports whether the request asked for a background job.
func wantsAsync(r *http.Request) bool {
	switch strings.ToLower(r.URL.Query().Get("async")) {
	case "1", "true", "yes":
		return true
	}
	return false
}

// handleTask serves one task or cancels it.
func (s *Server) handleTask(w http.ResponseWriter, r *http.Request, id string) {
	task, ok := s.st.GetTask(id)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "задача не найдена")
		return
	}
	writeJSON(w, http.StatusOK, task)
}

// handleTaskCancel stops a running job.
func (s *Server) handleTaskCancel(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	if err := s.cancelJob(id); err != nil {
		writeError(w, http.StatusConflict, "invalid_state", "задача не выполняется или уже завершена")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]interface{}{"id": id, "cancelling": true})
}
