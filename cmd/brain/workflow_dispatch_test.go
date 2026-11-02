package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type gatedWorkflowProcessor struct {
	started chan string
	release chan struct{}
}

func (processor *gatedWorkflowProcessor) Process(ctx context.Context, run workflowRun) (workflowRunResult, error) {
	processor.started <- run.ID
	select {
	case <-ctx.Done():
		return workflowRunResult{}, ctx.Err()
	case <-processor.release:
		return workflowRunResult{}, nil
	}
}

func TestWorkflowDispatchStartsDeepBacklogWithoutBlockingAndProcessesOnce(t *testing.T) {
	db := newTestDB(t)
	for _, name := range []string{"first", "second"} {
		seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: name, SourceImageRef: "example.invalid/workflow:v1", QueueCap: 100, Enabled: true})
	}
	const backlog = 130
	for i := backlog - 1; i >= 0; i-- {
		name := "first"
		if i%2 == 1 {
			name = "second"
		}
		if _, err := createWorkflowRunRecord(context.Background(), db, workflowRun{ID: fmt.Sprintf("run-%03d", i), ProjectName: "demo-app", WorkflowName: name, SourceImageRef: "example.invalid/workflow:v1", CreatedAt: "2026-01-01T00:00:00Z"}); err != nil {
			t.Fatal(err)
		}
	}
	processor := &gatedWorkflowProcessor{started: make(chan string, backlog+2), release: make(chan struct{})}
	manager := newWorkflowManager(db, processor)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan error, 1)
	go func() { started <- manager.Start(ctx, &fakeWorkflowRecoveryRuntime{}) }()
	select {
	case err := <-started:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("startup blocked on deep backlog")
	}
	select {
	case id := <-processor.started:
		if id != "run-000" {
			t.Fatalf("claim did not use stable ID tiebreaker: %s", id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not start")
	}
	// The worker is blocked, but duplicate wake-ups and API admission must return.
	notified := make(chan struct{})
	go func() {
		var workers sync.WaitGroup
		for i := 0; i < 200; i++ {
			workers.Add(1)
			go func() { defer workers.Done(); manager.Enqueue("unused-id") }()
		}
		workers.Wait()
		close(notified)
	}()
	select {
	case <-notified:
	case <-time.After(3 * time.Second):
		t.Fatal("wake-up channel blocked callers")
	}
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
	request.SetPathValue("projectName", "demo-app")
	request.SetPathValue("workflowName", "first")
	request.Header.Set(headerAPIKey, "test-key")
	response := httptest.NewRecorder()
	admitted := make(chan struct{})
	go func() {
		handleCreateWorkflowRun(config{BrainAPIKey: "test-key"}, db, manager)(response, request)
		close(admitted)
	}()
	select {
	case <-admitted:
	case <-time.After(3 * time.Second):
		t.Fatal("API blocked on running work")
	}
	if response.Code != http.StatusAccepted {
		t.Fatalf("admission failed: %d %s", response.Code, response.Body.String())
	}
	close(processor.release)
	seen := map[string]bool{"run-000": true}
	for i := 1; i < backlog+1; i++ {
		select {
		case id := <-processor.started:
			if i < backlog && id != fmt.Sprintf("run-%03d", i) {
				t.Fatalf("backlog processed out of order: %s", id)
			}
			if seen[id] {
				t.Fatalf("run processed twice: %s", id)
			}
			seen[id] = true
		case <-time.After(3 * time.Second):
			t.Fatalf("backlog stranded after %d runs", i)
		}
	}
	if len(seen) != backlog+1 {
		t.Fatal("lost work")
	}
	deadline := time.After(3 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for queryCount(t, db, "SELECT COUNT(1) FROM workflow_runs WHERE status = 'succeeded'") != backlog+1 {
		select {
		case <-deadline:
			t.Fatal("claimed backlog did not finish")
		case <-ticker.C:
		}
	}
}

func TestWorkflowDispatchFindsCommittedWorkWithoutNotification(t *testing.T) {
	db := newTestDB(t)
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example.invalid/workflow:v1"})
	processor := &gatedWorkflowProcessor{started: make(chan string, 1), release: make(chan struct{})}
	close(processor.release)
	manager := newWorkflowManager(db, processor)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := manager.Start(ctx, &fakeWorkflowRecoveryRuntime{}); err != nil {
		t.Fatal(err)
	}
	run, err := createQueuedWorkflowRun(ctx, db, "demo-app", "daily", workflowRunTriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	// Deliberately omit Enqueue: a crash/cancellation between commit and signal
	// must not strand a committed row in a still-running Brain.
	select {
	case id := <-processor.started:
		if id != run.ID {
			t.Fatal("wrong run")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("periodic discovery lost committed work")
	}
}

func TestWorkflowClaimIsAtomicAndHonorsCancellation(t *testing.T) {
	db := newTestDB(t)
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example.invalid/workflow:v1"})
	run, err := createQueuedWorkflowRun(context.Background(), db, "demo-app", "daily", workflowRunTriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	var callers sync.WaitGroup
	claimed := make(chan string, 20)
	failures := make(chan error, 20)
	for i := 0; i < 20; i++ {
		callers.Add(1)
		go func() {
			defer callers.Done()
			id, found, err := claimNextQueuedWorkflowRun(context.Background(), db)
			if err != nil {
				failures <- err
			}
			if found {
				claimed <- id
			}
		}()
	}
	callers.Wait()
	close(claimed)
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	if len(claimed) != 1 {
		t.Fatalf("expected one claim, got %d", len(claimed))
	}
	if id := <-claimed; id != run.ID {
		t.Fatal("claimed wrong row")
	}
	pending, err := createQueuedWorkflowRun(context.Background(), db, "demo-app", "daily", workflowRunTriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := claimNextQueuedWorkflowRun(ctx, db); !errors.Is(err, context.Canceled) {
		t.Fatalf("claim ignored cancellation: %v", err)
	}
	unchanged, err := getWorkflowRunByID(context.Background(), db, pending.ID)
	if err != nil || unchanged.Status != workflowRunStatusQueued {
		t.Fatal("canceled claim consumed queued work")
	}
}

func TestWorkflowDispatchCancellationLeavesBacklogQueued(t *testing.T) {
	db := newTestDB(t)
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example.invalid/workflow:v1"})
	for _, id := range []string{"first", "second"} {
		if _, err := createWorkflowRunRecord(context.Background(), db, workflowRun{ID: id, ProjectName: "demo-app", WorkflowName: "daily", SourceImageRef: "example.invalid/workflow:v1", CreatedAt: "2026-01-01T00:00:00Z"}); err != nil {
			t.Fatal(err)
		}
	}
	processor := &gatedWorkflowProcessor{started: make(chan string, 2), release: make(chan struct{})}
	manager := newWorkflowManager(db, processor)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); manager.run(ctx) }()
	select {
	case id := <-processor.started:
		if id != "first" {
			t.Fatal("wrong first claim")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker never started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("canceled worker did not exit")
	}
	pending, err := getWorkflowRunByID(context.Background(), db, "second")
	if err != nil || pending.Status != workflowRunStatusQueued {
		t.Fatalf("cancellation consumed remaining backlog: %+v %v", pending, err)
	}
}

func TestWorkflowDispatchRetriesAfterDatabaseError(t *testing.T) {
	db := newTestDB(t)
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example.invalid/workflow:v1"})
	run, err := createQueuedWorkflowRun(context.Background(), db, "demo-app", "daily", workflowRunTriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	var filename string
	// Find this test DB's path without introducing a driver wrapper or production hook.
	var sequence int
	var name string
	if err := db.QueryRow("PRAGMA database_list").Scan(&sequence, &name, &filename); err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", filepath.Clean(filename))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.Exec("BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	defer other.Exec("ROLLBACK")
	if _, _, err := claimNextQueuedWorkflowRun(context.Background(), db); err == nil {
		t.Fatal("fixture did not cause a real database error")
	}
	processor := &gatedWorkflowProcessor{started: make(chan string, 1), release: make(chan struct{})}
	close(processor.release)
	manager := newWorkflowManager(db, processor)
	observer := &workflowClaimErrorObserver{seen: make(chan struct{}, 1)}
	previousOutput := log.Writer()
	log.SetOutput(io.MultiWriter(previousOutput, observer))
	defer log.SetOutput(previousOutput)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Start only the dispatcher: startup recovery is separately tested and cannot
	// complete while the database is deliberately locked.
	done := make(chan struct{})
	go func() { defer close(done); manager.run(ctx) }()
	select {
	case <-observer.seen:
	case <-time.After(3 * time.Second):
		t.Fatal("dispatcher did not encounter the locked database")
	}
	if _, err := other.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-processor.started:
		if id != run.ID {
			t.Fatal("lost queued work")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("database recovery stranded work")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("dispatcher did not cancel")
	}
}

type workflowClaimErrorObserver struct{ seen chan struct{} }

func (observer *workflowClaimErrorObserver) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "failed to claim queued workflow run") && strings.Contains(string(p), "locked") {
		select {
		case observer.seen <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

func TestWorkflowAdmissionCapIsAtomicAndIdempotentAtCapacity(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example.invalid/workflow:v1", QueueCap: 2})
	first, _, err := createQueuedWorkflowRunWithOptions(ctx, db, "demo-app", "daily", createWorkflowRunOptions{IdempotencyKey: "first-action"})
	if err != nil {
		t.Fatal(err)
	}
	var callers sync.WaitGroup
	results := make(chan error, 20)
	for i := 0; i < 20; i++ {
		callers.Add(1)
		go func() {
			defer callers.Done()
			_, err := createQueuedWorkflowRun(ctx, db, "demo-app", "daily", workflowRunTriggerManual)
			results <- err
		}()
	}
	callers.Wait()
	close(results)
	accepted := 0
	for err := range results {
		if err == nil {
			accepted++
		} else if !errors.Is(err, errWorkflowQueueFull) {
			t.Fatal(err)
		}
	}
	if accepted != 1 || queryCount(t, db, "SELECT COUNT(1) FROM workflow_runs") != 2 {
		t.Fatal("concurrent callers exceeded queue capacity")
	}
	duplicate, created, err := createQueuedWorkflowRunWithOptions(ctx, db, "demo-app", "daily", createWorkflowRunOptions{IdempotencyKey: "first-action"})
	if err != nil || created || duplicate.ID != first.ID {
		t.Fatalf("idempotent retry rejected at capacity: %+v %v", duplicate, err)
	}
}
