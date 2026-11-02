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

func TestDeploymentDispatchDrainsDeepUpgradeBacklogWithoutBlocking(t *testing.T) {
	dataDir := createV9BrainFixture(t)
	old, err := sql.Open("sqlite", filepath.Join(dataDir, databaseFileName))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec("PRAGMA foreign_keys = ON"); err != nil {
		t.Fatal(err)
	}
	const backlog = 130
	// Seed through the pre-cap schema to represent an actual upgrade backlog.
	for i := backlog - 1; i >= 0; i-- {
		source, ref := jobSourceTypeRepo, "https://example.invalid/app.git"
		if i%2 == 1 {
			source, ref = jobSourceTypeImage, "registry.example.invalid/app:v1"
		}
		project := fmt.Sprintf("upgrade-%03d", i)
		if _, err := old.Exec(`INSERT INTO projects(name,status,created_at) VALUES(?,'deploying','2026-01-01T00:00:00Z')`, project); err != nil {
			t.Fatal(err)
		}
		repoURL := ""
		if source == jobSourceTypeRepo {
			repoURL = ref
		}
		if _, err := old.Exec(`INSERT INTO jobs(id,project_name,repo_url,source_type,source_ref,status,phase,created_at) VALUES(?,?,?,?,?,'queued','queued','2026-01-01T00:00:00Z')`, fmt.Sprintf("legacy-%03d", i), project, repoURL, source, ref); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := openBrainDB(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	started := make(chan job, backlog)
	release := make(chan struct{})
	manager := newJobManager(db, processorFunc(func(ctx context.Context, current job) (deploymentResult, error) {
		started <- current
		select {
		case <-ctx.Done():
			return deploymentResult{}, ctx.Err()
		case <-release:
		}
		result := successfulDeploymentResult(current)
		if current.SourceType == jobSourceTypeImage {
			result.ImageRef = current.SourceRef
		}
		return result, nil
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returned := make(chan error, 1)
	go func() { returned <- manager.Start(ctx) }()
	select {
	case err := <-returned:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("startup blocked on upgrade backlog")
	}
	select {
	case first := <-started:
		if first.ID != "legacy-000" {
			t.Fatalf("wrong first claim: %+v", first)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker never started")
	}
	notified := make(chan struct{})
	go func() {
		var callers sync.WaitGroup
		for i := 0; i < 200; i++ {
			callers.Add(1)
			go func() { defer callers.Done(); manager.Enqueue("duplicate") }()
		}
		callers.Wait()
		close(notified)
	}()
	select {
	case <-notified:
	case <-time.After(3 * time.Second):
		t.Fatal("wake-ups blocked on active job")
	}
	close(release)
	for i := 1; i < backlog; i++ {
		select {
		case current := <-started:
			if current.ID != fmt.Sprintf("legacy-%03d", i) {
				t.Fatalf("claim duplicated/skipped/reordered work: %+v", current)
			}
			want := jobSourceTypeRepo
			if i%2 == 1 {
				want = jobSourceTypeImage
			}
			if current.SourceType != want {
				t.Fatal("source metadata changed")
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("backlog stranded at %d", i)
		}
	}
	waitForJobStatus(t, db, "legacy-129", jobStatusSucceeded)
	if count := queryCount(t, db, "SELECT COUNT(1) FROM deployments WHERE id LIKE 'legacy-%'"); count != backlog {
		t.Fatalf("promoted %d of %d jobs", count, backlog)
	}
	if getProjectCurrentDeploymentID(t, db, "upgrade-129") != "legacy-129" {
		t.Fatal("last deployment not promoted")
	}
}

func TestDeploymentAdmissionCapIsAtomicAndRollsBack(t *testing.T) {
	db := newTestDB(t)
	for i := 0; i < defaultDeploymentQueueCap-1; i++ {
		if _, err := createQueuedJob(db, "queued-app", "https://example.invalid/app.git"); err != nil {
			t.Fatal(err)
		}
	}
	var callers sync.WaitGroup
	results := make(chan error, 20)
	for i := 0; i < 20; i++ {
		callers.Add(1)
		go func(i int) {
			defer callers.Done()
			var err error
			if i%2 == 0 {
				_, err = createQueuedRunJob(db, fmt.Sprintf("new-%d", i), "registry.example.invalid/app:v1")
			} else {
				_, err = createQueuedDeploymentJob(db, fmt.Sprintf("new-%d", i), "https://example.invalid/app.git")
			}
			results <- err
		}(i)
	}
	callers.Wait()
	close(results)
	accepted := 0
	for err := range results {
		if err == nil {
			accepted++
		} else if !errors.Is(err, errDeploymentQueueFull) {
			t.Fatal(err)
		}
	}
	if accepted != 1 || queryCount(t, db, "SELECT COUNT(1) FROM jobs") != defaultDeploymentQueueCap || queryCount(t, db, "SELECT COUNT(1) FROM projects") != 2 {
		t.Fatal("queue capacity race or rejected project persisted")
	}
	for _, image := range []bool{true, false} {
		request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"repoUrl":"https://example.invalid/app.git"}`))
		if image {
			request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"capsuleRef":"registry.example.invalid/app:v1"}`))
		}
		request.SetPathValue("projectName", "rejected-app")
		response := httptest.NewRecorder()
		enqueuer := &recordingEnqueuer{}
		if image {
			handleCreateRun(db, enqueuer)(response, request)
		} else {
			handleCreateDeployment(db, enqueuer)(response, request)
		}
		assertAPIError(t, response, http.StatusTooManyRequests, errorCodeDeploymentQueueFull, errDeploymentQueueFull.Error())
		if len(enqueuer.jobIDs) != 0 {
			t.Fatal("rejected deployment was notified")
		}
	}
	if queryCount(t, db, "SELECT COUNT(1) FROM projects WHERE name='rejected-app'") != 0 || queryCount(t, db, "SELECT COUNT(1) FROM deployments") != 0 {
		t.Fatal("queue-full left partial deployment state")
	}
	_, err := createQueuedRunJob(db, "queued-app", "registry.example.invalid/app:v2")
	var active activeDeploymentJobError
	if !errors.As(err, &active) {
		t.Fatalf("existing project conflict changed at capacity: %v", err)
	}
	if _, found, err := claimNextQueuedJob(context.Background(), db); err != nil || !found {
		t.Fatal("could not release a queued slot")
	}
	if _, err := createQueuedRunJob(db, "after-slot", "registry.example.invalid/app:v1"); err != nil {
		t.Fatalf("running job incorrectly consumes queued capacity: %v", err)
	}
}

func TestDeploymentAndWorkflowDispatchRunIndependently(t *testing.T) {
	db := newTestDB(t)
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "joint-app", Name: "daily", SourceImageRef: "registry.example.invalid/workflow:v1"})
	run, err := createQueuedWorkflowRun(context.Background(), db, "joint-app", "daily", workflowRunTriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	workflow := &gatedWorkflowProcessor{started: make(chan string, 1), release: make(chan struct{})}
	wfManager := newWorkflowManager(db, workflow)
	jobStarted := make(chan job, 2)
	jobRelease := make(chan struct{})
	manager := newJobManager(db, processorFunc(func(ctx context.Context, current job) (deploymentResult, error) {
		jobStarted <- current
		select {
		case <-ctx.Done():
			return deploymentResult{}, ctx.Err()
		case <-jobRelease:
			return successfulDeploymentResult(current), nil
		}
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wfManager.Start(ctx, &fakeWorkflowRecoveryRuntime{}); err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(ctx); err != nil {
		t.Fatal(err)
	}
	// Omit notification to exercise periodic discovery while the workflow runs.
	deployment, err := createQueuedRunJob(db, "joint-app", "registry.example.invalid/app:v1")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-workflow.started:
	case <-time.After(3 * time.Second):
		t.Fatal("workflow blocked by deployment worker")
	}
	select {
	case <-jobStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("deployment blocked by workflow worker")
	}
	for _, image := range []bool{true, false} {
		body := `{"repoUrl":"https://example.invalid/app.git"}`
		project := "repo-app"
		if image {
			body = `{"capsuleRef":"registry.example.invalid/app:v1"}`
			project = "image-app"
		}
		request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		request.SetPathValue("projectName", project)
		response := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			if image {
				handleCreateRun(db, manager)(response, request)
			} else {
				handleCreateDeployment(db, manager)(response, request)
			}
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("admission blocked on an executing job")
		}
		if response.Code != http.StatusAccepted {
			t.Fatalf("unexpected admission: %d %s", response.Code, response.Body.String())
		}
	}
	close(jobRelease)
	close(workflow.release)
	waitForJobStatus(t, db, deployment.ID, jobStatusSucceeded)
	deadline := time.After(3 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		current, err := getWorkflowRunByID(ctx, db, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.Status == workflowRunStatusSucceeded {
			break
		}
		select {
		case <-deadline:
			t.Fatal("workflow completion stranded")
		case <-ticker.C:
		}
	}
}

type jobClaimErrorObserver struct{ seen chan struct{} }

func (observer *jobClaimErrorObserver) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "failed to claim queued deployment job") && strings.Contains(string(p), "locked") {
		select {
		case observer.seen <- struct{}{}:
		default:
		}
	}
	return len(p), nil
}

func TestDeploymentDispatchRetriesDatabaseErrorsAndCancels(t *testing.T) {
	db := newTestDB(t)
	created, err := createQueuedRunJob(db, "test-app", "registry.example.invalid/app:v1")
	if err != nil {
		t.Fatal(err)
	}
	var sequence int
	var name, filename string
	if err := db.QueryRow("PRAGMA database_list").Scan(&sequence, &name, &filename); err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", filename)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.Exec("BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	defer other.Exec("ROLLBACK")
	observer := &jobClaimErrorObserver{seen: make(chan struct{}, 1)}
	previous := log.Writer()
	log.SetOutput(io.MultiWriter(previous, observer))
	defer log.SetOutput(previous)
	started := make(chan string, 1)
	manager := newJobManager(db, processorFunc(func(_ context.Context, current job) (deploymentResult, error) {
		started <- current.ID
		return successfulDeploymentResult(current), nil
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); manager.run(ctx) }()
	select {
	case <-observer.seen:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not encounter the real DB lock")
	}
	if _, err := other.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-started:
		if id != created.ID {
			t.Fatal("wrong job")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("job stranded after DB recovery")
	}
	waitForJobStatus(t, db, created.ID, jobStatusSucceeded)
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("worker ignored cancellation")
	}
}

func TestDeploymentClaimIsAtomicAndCancellationLeavesQueuedWork(t *testing.T) {
	db := newTestDB(t)
	created, err := createQueuedRunJob(db, "first-app", "registry.example.invalid/app:v1")
	if err != nil {
		t.Fatal(err)
	}
	claimed := make(chan string, 20)
	failures := make(chan error, 20)
	var callers sync.WaitGroup
	for i := 0; i < 20; i++ {
		callers.Add(1)
		go func() {
			defer callers.Done()
			id, found, err := claimNextQueuedJob(context.Background(), db)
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
	if len(claimed) != 1 || <-claimed != created.ID {
		t.Fatal("competing workers claimed the same row or lost it")
	}
	current, err := getJob(db, created.ID)
	if err != nil || current.Status != jobStatusRunning || current.Phase != jobPhaseStarting {
		t.Fatalf("invalid claim state: %+v %v", current, err)
	}
	pending, err := createQueuedRunJob(db, "second-app", "registry.example.invalid/app:v1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := claimNextQueuedJob(ctx, db); !errors.Is(err, context.Canceled) {
		t.Fatalf("claim ignored cancellation: %v", err)
	}
	unchanged, err := getJob(db, pending.ID)
	if err != nil || unchanged.Status != jobStatusQueued {
		t.Fatal("canceled claim consumed backlog")
	}
}

func TestDeploymentCancellationStopsClaimsAfterActiveWork(t *testing.T) {
	db := newTestDB(t)
	first, err := createQueuedRunJob(db, "first-app", "registry.example.invalid/app:v1")
	if err != nil {
		t.Fatal(err)
	}
	pending, err := createQueuedRunJob(db, "second-app", "registry.example.invalid/app:v1")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan string, 2)
	manager := newJobManager(db, processorFunc(func(ctx context.Context, current job) (deploymentResult, error) {
		started <- current.ID
		<-ctx.Done()
		return deploymentResult{}, ctx.Err()
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); manager.run(ctx) }()
	select {
	case id := <-started:
		if id != first.ID {
			t.Fatal("wrong first claim")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker never started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("canceled worker never exited")
	}
	current, err := getJob(db, pending.ID)
	if err != nil || current.Status != jobStatusQueued {
		t.Fatal("worker claimed more work after cancellation")
	}
}

func TestDeploymentQueueFullPreservesExistingRuntime(t *testing.T) {
	db, err := openBrainDB(createV9BrainFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i := 0; i < defaultDeploymentQueueCap; i++ {
		if _, err := createQueuedJob(db, "queued-app", "https://example.invalid/app.git"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := createQueuedRunJob(db, "fixture-app", "registry.example.invalid/replacement:v2"); !errors.Is(err, errDeploymentQueueFull) {
		t.Fatalf("unexpected rejection: %v", err)
	}
	if getProjectCurrentDeploymentID(t, db, "fixture-app") != "fixture-deploy" || getProjectStatus(t, db, "fixture-app") != projectStatusRunning {
		t.Fatal("queue-full changed the working deployment")
	}
	if queryCount(t, db, "SELECT COUNT(1) FROM deployments") != 1 || queryCount(t, db, "SELECT COUNT(1) FROM project_config_revisions") != 1 {
		t.Fatal("rejection left partial runtime/config state")
	}
}
