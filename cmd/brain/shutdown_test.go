package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

type shutdownWorkflowProcessor func(context.Context, workflowRun) (workflowRunResult, error)

func (processor shutdownWorkflowProcessor) Process(ctx context.Context, run workflowRun) (workflowRunResult, error) {
	return processor(ctx, run)
}

func testBrainLifecycle(t *testing.T, jobs deploymentProcessor, workflows workflowProcessor, handler http.Handler) (brainLifecycle, context.Context) {
	t.Helper()
	db := newTestDB(t)
	claims, cancelClaims := context.WithCancel(context.Background())
	execution, cancelExecution := context.WithCancel(context.Background())
	httpCtx, cancelHTTP := context.WithCancel(context.Background())
	jm := newJobManager(db, jobs)
	jm.executionContext = execution
	wm := newWorkflowManager(db, workflows)
	wm.executionContext = execution
	if err := jm.Start(claims); err != nil {
		t.Fatal(err)
	}
	if err := wm.Start(claims, &fakeWorkflowRecoveryRuntime{}); err != nil {
		t.Fatal(err)
	}
	scheduler := newWorkflowScheduler(db, wm)
	if err := scheduler.Start(claims); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := newBrainHTTPServer(handler)
	server.BaseContext = func(net.Listener) context.Context { return httpCtx }
	lifecycle := brainLifecycle{server: server, listener: listener, jobs: jm, workflows: wm, scheduler: scheduler, cancelClaims: cancelClaims, cancelExecution: cancelExecution, cancelHTTP: cancelHTTP, drainTimeout: time.Second, cleanupTimeout: time.Second}
	t.Cleanup(func() {
		cancelClaims()
		cancelExecution()
		cancelHTTP()
		_ = server.Close()
		_ = listener.Close()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = jm.Wait(ctx)
		_ = wm.Wait(ctx)
		<-scheduler.Stop().Done()
	})
	return lifecycle, claims
}

func waitShutdownResult(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(4 * time.Second):
		t.Fatal("shutdown exceeded test budget")
		return nil
	}
}

func TestBrainDrainFinishesActiveWorkAndPreservesBothQueues(t *testing.T) {
	jobStarted := make(chan struct{})
	workflowStarted := make(chan struct{})
	release := make(chan struct{})
	lifecycle, claims := testBrainLifecycle(t, processorFunc(func(ctx context.Context, _ job) (deploymentResult, error) {
		close(jobStarted)
		<-release
		if ctx.Err() != nil {
			t.Error("active deployment canceled during drain")
		}
		return deploymentResult{}, errors.New("synthetic deployment failure")
	}), shutdownWorkflowProcessor(func(ctx context.Context, _ workflowRun) (workflowRunResult, error) {
		close(workflowStarted)
		<-release
		if ctx.Err() != nil {
			t.Error("active workflow canceled during drain")
		}
		return workflowRunResult{}, nil
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	db := lifecycle.jobs.db
	first, err := createQueuedJob(db, "first-app", "https://example.invalid/source")
	if err != nil {
		t.Fatal(err)
	}
	lifecycle.jobs.Enqueue(first.ID)
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example/workflow:v1", RuntimeImageID: "sha256:test", QueueCap: 4, Enabled: true})
	run, err := createQueuedWorkflowRun(context.Background(), db, "demo-app", "daily", workflowRunTriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	lifecycle.workflows.Enqueue(run.ID)
	select {
	case <-jobStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("job did not start")
	}
	select {
	case <-workflowStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("workflow did not start")
	}
	queuedJob, err := createQueuedJob(db, "queued-app", "https://example.invalid/source")
	if err != nil {
		t.Fatal(err)
	}
	queuedRun, err := createQueuedWorkflowRun(context.Background(), db, "demo-app", "daily", workflowRunTriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- lifecycle.serve(ctx) }()
	cancel()
	<-claims.Done()
	close(release)
	if err := waitShutdownResult(t, done); err != nil {
		t.Fatal(err)
	}
	if got := queryCount(t, db, `SELECT COUNT(*) FROM jobs WHERE id=? AND status='queued'`, queuedJob.ID); got != 1 {
		t.Fatal("queued deployment was claimed during shutdown")
	}
	if got := queryCount(t, db, `SELECT COUNT(*) FROM workflow_runs WHERE id=? AND status='queued'`, queuedRun.ID); got != 1 {
		t.Fatal("queued workflow was claimed during shutdown")
	}
	if got := queryCount(t, db, `SELECT COUNT(*) FROM workflow_runs WHERE id=? AND status='succeeded'`, run.ID); got != 1 {
		t.Fatal("active workflow did not finish")
	}
}

func TestBrainForcedDrainCancelsActiveHTTPAndWork(t *testing.T) {
	started := make(chan struct{})
	httpStarted := make(chan struct{})
	lifecycle, _ := testBrainLifecycle(t, nil, shutdownWorkflowProcessor(func(ctx context.Context, _ workflowRun) (workflowRunResult, error) {
		close(started)
		<-ctx.Done()
		return workflowRunResult{}, ctx.Err()
	}), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(httpStarted)
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	lifecycle.drainTimeout = 40 * time.Millisecond
	db := lifecycle.jobs.db
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example/workflow:v1", RuntimeImageID: "sha256:test", QueueCap: 2, Enabled: true})
	run, err := createQueuedWorkflowRun(context.Background(), db, "demo-app", "daily", workflowRunTriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	lifecycle.workflows.Enqueue(run.ID)
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- lifecycle.serve(ctx) }()
	client := &http.Client{Timeout: time.Second}
	response, err := client.Get("http://" + lifecycle.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	<-httpStarted
	cancel()
	if err := waitShutdownResult(t, done); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(response.Body); err == nil {
		t.Fatal("SSE connection was not forcibly closed")
	}
	if queryCount(t, db, `SELECT COUNT(*) FROM workflow_runs WHERE id=? AND status='failed'`, run.ID) != 1 {
		t.Fatal("canceled workflow not terminal")
	}
}

func TestBrainUnexpectedServeErrorStillJoinsWorkers(t *testing.T) {
	lifecycle, _ := testBrainLifecycle(t, nil, nil, http.NotFoundHandler())
	_ = lifecycle.listener.Close()
	if err := lifecycle.serve(context.Background()); err == nil {
		t.Fatal("serve error lost")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := lifecycle.jobs.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if err := lifecycle.workflows.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestBrainHandlesSIGTERM(t *testing.T) {
	command := exec.Command(os.Args[0], "-test.run=^TestBrainSignalHelper$", "-test.timeout=10s")
	command.Env = append(os.Environ(), "OVEK_SHUTDOWN_TEST_HELPER=1")
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer command.Process.Kill()
	scanner := bufio.NewScanner(output)
	ready := false
	for scanner.Scan() {
		if scanner.Text() == "shutdown-helper-ready" {
			ready = true
			break
		}
	}
	if !ready {
		t.Fatal("signal helper never became ready")
	}
	if err := command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, output)
	if err := command.Wait(); err != nil {
		t.Fatalf("SIGTERM was not handled cleanly: %v", err)
	}
}

func TestBrainSignalHelper(t *testing.T) {
	if os.Getenv("OVEK_SHUTDOWN_TEST_HELPER") != "1" {
		t.Skip("subprocess only")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	lifecycle, _ := testBrainLifecycle(t, nil, nil, http.NotFoundHandler())
	fmt.Println("shutdown-helper-ready")
	if err := lifecycle.serve(ctx); err != nil {
		t.Fatal(err)
	}
}

type unconfirmedCleanupRuntime struct {
	recordingWorkflowExecutionRuntime
}

func (runtime *unconfirmedCleanupRuntime) RemoveWorkflowContainer(ctx context.Context, _ string) error {
	if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil {
		return errors.New("cleanup context missing independent budget")
	}
	return errors.New("synthetic runtime cleanup failure")
}

func TestWorkflowCleanupFailurePreservesRecoverableState(t *testing.T) {
	if time.Duration(workflowStopTimeoutSeconds)*time.Second >= workflowCleanupTimeout {
		t.Fatal("workflow stop must leave time for removal within the cleanup budget")
	}
	db := newTestDB(t)
	store := newTestProjectConfigStore(t, db)
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example/workflow:v1", RuntimeImageID: "sha256:test", QueueCap: 2, Enabled: true})
	run, err := createQueuedWorkflowRun(context.Background(), db, "demo-app", "daily", workflowRunTriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	id, found, err := claimNextQueuedWorkflowRun(context.Background(), db)
	if err != nil || !found || id != run.ID {
		t.Fatal("claim failed")
	}
	runtime := &unconfirmedCleanupRuntime{}
	processor := newManagedWorkflowProcessor(db, runtime, t.TempDir(), "/synthetic/projects", defaultPocketBaseImage, store)
	manager := newWorkflowManager(db, processor)
	manager.processClaimedRun(context.Background(), id)
	if !errors.Is(manager.runError, errWorkflowCleanupUnconfirmed) {
		t.Fatalf("cleanup failure hidden: %v", manager.runError)
	}
	if queryCount(t, db, `SELECT COUNT(*) FROM workflow_runs WHERE id=? AND status='running'`, id) != 1 {
		t.Fatal("unconfirmed cleanup incorrectly marked terminal")
	}
}

func TestBrainForcedCleanupDeadlineIsBounded(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	lifecycle, _ := testBrainLifecycle(t, nil, shutdownWorkflowProcessor(func(ctx context.Context, _ workflowRun) (workflowRunResult, error) {
		close(started)
		<-release
		return workflowRunResult{}, ctx.Err()
	}), http.NotFoundHandler())
	defer close(release)
	lifecycle.drainTimeout = 20 * time.Millisecond
	lifecycle.cleanupTimeout = 20 * time.Millisecond
	db := lifecycle.jobs.db
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example/workflow:v1", RuntimeImageID: "sha256:test", QueueCap: 2, Enabled: true})
	run, err := createQueuedWorkflowRun(context.Background(), db, "demo-app", "daily", workflowRunTriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	lifecycle.workflows.Enqueue(run.ID)
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := lifecycle.serve(ctx); !errors.Is(err, errBrainShutdownIncomplete) {
		t.Fatalf("uncooperative execution exceeded cleanup without error: %v", err)
	}
	if queryCount(t, db, `SELECT COUNT(*) FROM workflow_runs WHERE id=? AND status='running'`, run.ID) != 1 {
		t.Fatal("unconfirmed execution marked terminal")
	}
}
