package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestWorkflowRemovalPreservesHistoryAndRecreation(t *testing.T) {
	ctx := context.Background()
	db, err := openBrainDB(createV9BrainFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Complete the fixture's queued work before removing its definition.
	if _, err := db.Exec("UPDATE workflow_runs SET status = 'succeeded' WHERE id = 'fixture-queued'"); err != nil {
		t.Fatal(err)
	}
	before, err := listWorkflowRuns(ctx, db, "fixture-app", 20)
	if err != nil {
		t.Fatal(err)
	}
	token, err := createWorkflowTriggerToken(ctx, db, "fixture-app", "daily", "test", "test")
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := deleteWorkflowDefinition(ctx, db, "fixture-app", "daily"); err != nil {
			t.Fatal(err)
		}
	}
	for _, historical := range before {
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.SetPathValue("projectName", "fixture-app")
		request.SetPathValue("runID", historical.ID)
		recorder := httptest.NewRecorder()
		handleGetWorkflowRun(db)(recorder, request)
		if recorder.Code != http.StatusOK {
			t.Fatalf("historical run inaccessible after removal: %d %s", recorder.Code, recorder.Body.String())
		}
	}
	if _, err := getWorkflowDefinition(ctx, db, "fixture-app", "daily"); !errors.Is(err, errWorkflowNotFound) {
		t.Fatalf("deleted definition lookup: %v", err)
	}
	if definitions, err := listWorkflowDefinitions(ctx, db, "fixture-app"); err != nil || len(definitions) != 0 {
		t.Fatalf("deleted definition listed: %v, %v", definitions, err)
	}
	if scheduled, err := listScheduledWorkflowDefinitions(ctx, db); err != nil || len(scheduled) != 0 {
		t.Fatalf("deleted schedule listed: %v, %v", scheduled, err)
	}
	if _, err := createScheduledWorkflowRun(ctx, db, "fixture-app", "daily"); !errors.Is(err, errWorkflowNotFound) {
		t.Fatalf("stale schedule callback: %v", err)
	}
	if _, _, err := createQueuedWorkflowRunWithOptions(ctx, db, "fixture-app", "daily", createWorkflowRunOptions{IdempotencyKey: "fixture-idempotency"}); !errors.Is(err, errWorkflowNotFound) {
		t.Fatalf("deleted definition admitted run: %v", err)
	}
	if _, err := createWorkflowTriggerToken(ctx, db, "fixture-app", "daily", "new", "test"); !errors.Is(err, errWorkflowNotFound) {
		t.Fatalf("deleted definition admitted token: %v", err)
	}
	if _, err := listWorkflowTriggerTokens(ctx, db, "fixture-app", "daily"); !errors.Is(err, errWorkflowNotFound) {
		t.Fatalf("deleted definition listed tokens: %v", err)
	}
	recreated, err := upsertWorkflowDefinition(ctx, db, workflowDefinition{
		ProjectName: "fixture-app", Name: "daily", SourceImageRef: "registry.example.invalid/workflow:v2", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if recreated.CreatedAt != "2026-01-01T00:00:00Z" {
		t.Fatalf("recreation changed original creation time: %s", recreated.CreatedAt)
	}
	if _, err := validateWorkflowTriggerToken(ctx, db, "fixture-app", "daily", token.Token); !errors.Is(err, errInvalidWorkflowTriggerToken) {
		t.Fatalf("old token revived: %v", err)
	}
	if _, _, err := createQueuedWorkflowRunWithOptions(ctx, db, "fixture-app", "daily", createWorkflowRunOptions{TriggerTokenID: token.ID}); !errors.Is(err, errInvalidWorkflowTriggerToken) {
		t.Fatalf("in-flight token authentication survived removal/recreation: %v", err)
	}
	run, created, err := createQueuedWorkflowRunWithOptions(ctx, db, "fixture-app", "daily", createWorkflowRunOptions{IdempotencyKey: "fixture-idempotency"})
	if err != nil || created || run.ID != "fixture-queued" {
		t.Fatalf("reused key must identify historical run: %+v, %v, %v", run, created, err)
	}
	after, err := listWorkflowRuns(ctx, db, "fixture-app", 20)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("history changed: before=%+v after=%+v err=%v", before, after, err)
	}
	newRun, _, err := createQueuedWorkflowRunWithOptions(ctx, db, "fixture-app", "daily", createWorkflowRunOptions{IdempotencyKey: "new-action"})
	if err != nil || newRun.SourceImageRef != recreated.SourceImageRef {
		t.Fatalf("new action must use recreated definition: %+v, %v", newRun, err)
	}
}

func TestWorkflowRemovalAPIHidesDefinitionAndRemovesSchedule(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	definition := workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example.invalid/workflow:v1", Enabled: true, Schedule: "@hourly"}
	seedWorkflowDefinition(t, db, definition)
	scheduler := newWorkflowScheduler(db, nil)
	if err := scheduler.Replace(definition); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"daily", "daily", "missing"} {
		request := httptest.NewRequest(http.MethodDelete, "/", nil)
		request.SetPathValue("projectName", "demo-app")
		request.SetPathValue("workflowName", name)
		recorder := httptest.NewRecorder()
		handleDeleteWorkflowDefinition(db, scheduler)(recorder, request)
		want := http.StatusNoContent
		if name == "missing" {
			want = http.StatusNotFound
		}
		if recorder.Code != want || len(scheduler.entries) != 0 {
			t.Fatalf("remove %s: status=%d body=%s schedules=%v", name, recorder.Code, recorder.Body.String(), scheduler.entries)
		}
	}
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.SetPathValue("projectName", "demo-app")
	request.SetPathValue("workflowName", "daily")
	recorder := httptest.NewRecorder()
	handleGetWorkflowDefinition(db)(recorder, request)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("removed definition get: %d", recorder.Code)
	}
	if _, err := createScheduledWorkflowRun(ctx, db, "demo-app", "daily"); !errors.Is(err, errWorkflowNotFound) {
		t.Fatalf("removed schedule admitted a run: %v", err)
	}
}

func TestWorkflowRemovalConflictsWithoutSideEffects(t *testing.T) {
	for _, status := range []string{workflowRunStatusQueued, workflowRunStatusPreparing, workflowRunStatusRunning} {
		t.Run(status, func(t *testing.T) {
			ctx := context.Background()
			db := newTestDB(t)
			seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example.invalid/workflow:v1", Enabled: true, Schedule: "@hourly"})
			if _, err := createWorkflowRunRecord(ctx, db, workflowRun{ProjectName: "demo-app", WorkflowName: "daily", SourceImageRef: "example.invalid/workflow:v1", TriggerType: workflowRunTriggerManual, Status: status}); err != nil {
				t.Fatal(err)
			}
			token, err := createWorkflowTriggerToken(ctx, db, "demo-app", "daily", "test", "test")
			if err != nil {
				t.Fatal(err)
			}
			scheduler := newWorkflowScheduler(db, nil)
			definition, _ := getWorkflowDefinition(ctx, db, "demo-app", "daily")
			if err := scheduler.Replace(definition); err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodDelete, "/", nil)
			request.SetPathValue("projectName", "demo-app")
			request.SetPathValue("workflowName", "daily")
			recorder := httptest.NewRecorder()
			handleDeleteWorkflowDefinition(db, scheduler)(recorder, request)
			if recorder.Code != http.StatusConflict {
				t.Fatalf("expected 409, got %d: %s", recorder.Code, recorder.Body.String())
			}
			if _, err := validateWorkflowTriggerToken(ctx, db, "demo-app", "daily", token.Token); err != nil {
				t.Fatalf("conflict revoked token: %v", err)
			}
			if got, err := getWorkflowDefinition(ctx, db, "demo-app", "daily"); err != nil || !reflect.DeepEqual(definition, got) || len(scheduler.entries) != 1 {
				t.Fatalf("conflict changed definition or schedule: %+v, %v", got, err)
			}
		})
	}
}

func TestWorkflowRemovalRacesRunAdmission(t *testing.T) {
	ctx := context.Background()
	for attempt := 0; attempt < 20; attempt++ {
		db := newTestDB(t)
		seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example.invalid/workflow:v1", Enabled: true})
		start := make(chan struct{})
		deleted := make(chan error, 1)
		admitted := make(chan error, 1)
		go func() { <-start; deleted <- deleteWorkflowDefinition(ctx, db, "demo-app", "daily") }()
		go func() {
			<-start
			_, err := createQueuedWorkflowRun(ctx, db, "demo-app", "daily", workflowRunTriggerManual)
			admitted <- err
		}()
		close(start)
		deleteErr, runErr := <-deleted, <-admitted
		if deleteErr == nil {
			if !errors.Is(runErr, errWorkflowNotFound) {
				t.Fatalf("removal won but run admitted: %v", runErr)
			}
		} else if runErr != nil || !errors.Is(deleteErr, errWorkflowActive) {
			t.Fatalf("run won but removal was not a conflict: deletion=%v run=%v", deleteErr, runErr)
		}
	}
}

func TestScheduledWorkflowRunRechecksDisabledOrClearedSchedule(t *testing.T) {
	for _, definition := range []workflowDefinition{
		{Schedule: "@hourly", Enabled: false},
		{Schedule: "", Enabled: true},
	} {
		db := newTestDB(t)
		definition.ProjectName, definition.Name = "demo-app", "daily"
		definition.SourceImageRef = "example.invalid/workflow:v1"
		seedWorkflowDefinition(t, db, definition)
		if _, err := createScheduledWorkflowRun(context.Background(), db, "demo-app", "daily"); !errors.Is(err, errWorkflowNotFound) {
			t.Fatalf("stale callback admitted a run for %+v: %v", definition, err)
		}
		if count := queryCount(t, db, "SELECT COUNT(1) FROM workflow_runs"); count != 0 {
			t.Fatalf("stale callback created %d runs", count)
		}
	}
}
