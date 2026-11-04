package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"sync"
	"time"
)

const brainDrainTimeout = 30 * time.Second
const brainForcedCleanupTimeout = 10 * time.Second

var errBrainShutdownIncomplete = errors.New("Brain shutdown cleanup did not complete")

type drainingHandler struct {
	next     http.Handler
	mu       sync.Mutex
	draining bool
	active   sync.WaitGroup
}

func (handler *drainingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	handler.mu.Lock()
	if handler.draining {
		handler.mu.Unlock()
		writeJSONError(w, http.StatusServiceUnavailable, "brain_draining", "Brain is shutting down")
		return
	}
	handler.active.Add(1)
	handler.mu.Unlock()
	defer handler.active.Done()
	if r.URL.Path == "/readyz" {
		w.WriteHeader(http.StatusOK)
		return
	}
	handler.next.ServeHTTP(w, r)
}

type brainLifecycle struct {
	server          *http.Server
	listener        net.Listener
	jobs            *jobManager
	workflows       *workflowManager
	scheduler       *workflowScheduler
	cancelClaims    context.CancelFunc
	cancelExecution context.CancelFunc
	cancelHTTP      context.CancelFunc
	drainTimeout    time.Duration
	cleanupTimeout  time.Duration
}

func (lifecycle brainLifecycle) serve(ctx context.Context) error {
	handler := &drainingHandler{next: lifecycle.server.Handler}
	lifecycle.server.Handler = handler
	served := make(chan error, 1)
	go func() { served <- lifecycle.server.Serve(lifecycle.listener) }()
	var serveErr error
	select {
	case <-ctx.Done():
	case <-lifecycle.workflows.done:
		serveErr = lifecycle.workflows.runError
	case <-lifecycle.jobs.done:
	case serveErr = <-served:
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
	}
	log.Printf("brain draining: allowing up to %s for active work", lifecycle.drainTimeout)
	handler.mu.Lock()
	handler.draining = true
	handler.mu.Unlock()
	lifecycle.cancelClaims()
	schedulesDone := lifecycle.scheduler.Stop()
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), lifecycle.drainTimeout)
	defer cancelDrain()
	done := make(chan struct{})
	var shutdownErr, workErr error
	go func() {
		defer close(done)
		shutdownErr = lifecycle.server.Shutdown(drainCtx)
		workErr = errors.Join(workErr, lifecycle.jobs.Wait(context.Background()))
		workErr = errors.Join(workErr, lifecycle.workflows.Wait(context.Background()))
		<-schedulesDone.Done()
		handler.active.Wait()
	}()
	select {
	case <-done:
		return errors.Join(serveErr, shutdownErr, workErr)
	case <-drainCtx.Done():
	}
	log.Printf("brain drain expired: canceling execution and HTTP; cleanup budget %s", lifecycle.cleanupTimeout)
	lifecycle.cancelExecution()
	lifecycle.cancelHTTP()
	closeErr := lifecycle.server.Close()
	timer := time.NewTimer(lifecycle.cleanupTimeout)
	defer timer.Stop()
	select {
	case <-done:
		// Expiration is expected when forced cancellation was necessary.
		if errors.Is(shutdownErr, context.DeadlineExceeded) {
			shutdownErr = nil
		}
		return errors.Join(serveErr, shutdownErr, closeErr, workErr)
	case <-timer.C:
		return errors.Join(serveErr, closeErr, errBrainShutdownIncomplete)
	}
}
