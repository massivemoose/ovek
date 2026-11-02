package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

type fakeWorkflowRecoveryRuntime struct {
	containers                  []workflowContainerRuntime
	listErr, stopErr, removeErr error
	stopped, removed            []string
	deadline                    time.Time
}

func (runtime *fakeWorkflowRecoveryRuntime) ListWorkflowContainers(ctx context.Context) ([]workflowContainerRuntime, error) {
	runtime.deadline, _ = ctx.Deadline()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return append([]workflowContainerRuntime(nil), runtime.containers...), runtime.listErr
}
func (runtime *fakeWorkflowRecoveryRuntime) StopWorkflowContainer(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if runtime.stopErr != nil {
		return runtime.stopErr
	}
	runtime.stopped = append(runtime.stopped, id)
	return nil
}
func (runtime *fakeWorkflowRecoveryRuntime) RemoveWorkflowContainer(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if runtime.removeErr != nil {
		return runtime.removeErr
	}
	runtime.removed = append(runtime.removed, id)
	for i, container := range runtime.containers {
		if container.ID == id {
			runtime.containers = append(runtime.containers[:i], runtime.containers[i+1:]...)
			break
		}
	}
	return nil
}

func recoveryContainer(id, project, workflow, run string, running bool) workflowContainerRuntime {
	return workflowContainerRuntime{ID: id, Running: running, Labels: managedLabels(managedResourceMetadata{ProjectName: project, WorkflowName: workflow, WorkflowRunID: run, Role: resourceRoleWorkflow})}
}

func TestWorkflowRecoveryHandlesCrashWindowsWithoutReplay(t *testing.T) {
	for _, status := range []string{workflowRunStatusQueued, workflowRunStatusPreparing, workflowRunStatusRunning, workflowRunStatusSucceeded, workflowRunStatusFailed} {
		for _, running := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/running=%v", status, running), func(t *testing.T) {
				db := newTestDB(t)
				seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example.invalid/workflow:v1", Enabled: true})
				exit := 7
				run, err := createWorkflowRunRecord(context.Background(), db, workflowRun{ProjectName: "demo-app", WorkflowName: "daily", SourceImageRef: "example.invalid/workflow:v1", Status: status, LogPath: "/synthetic/log", ExitCode: &exit})
				if err != nil {
					t.Fatal(err)
				}
				runtime := &fakeWorkflowRecoveryRuntime{containers: []workflowContainerRuntime{
					recoveryContainer("first", "demo-app", "daily", run.ID, running),
					recoveryContainer("duplicate", "demo-app", "daily", run.ID, running),
					recoveryContainer("orphan", "other-project", "daily", "missing-run", running),
				}}
				for attempt := 0; attempt < 2; attempt++ {
					if err := reconcileWorkflowContainers(context.Background(), db, runtime); err != nil {
						t.Fatal(err)
					}
				}
				got, err := getWorkflowRunByID(context.Background(), db, run.ID)
				if err != nil {
					t.Fatal(err)
				}
				want := status
				if status == workflowRunStatusQueued || status == workflowRunStatusPreparing || status == workflowRunStatusRunning {
					want = workflowRunStatusFailed
				}
				if got.Status != want || got.LogPath != run.LogPath || got.ExitCode == nil || *got.ExitCode != exit {
					t.Fatalf("recovery lost status/history: %+v", got)
				}
				if len(runtime.removed) != 3 || (running && len(runtime.stopped) != 3) || len(runtime.containers) != 0 {
					t.Fatalf("owned containers not cleaned: %+v", runtime)
				}
			})
		}
	}
}

func TestWorkflowRecoveryRejectsAmbiguousOwnership(t *testing.T) {
	for _, key := range []string{managedLabelKey, roleLabelKey, projectLabelKey, workflowLabelKey, workflowRunLabelKey} {
		t.Run(key, func(t *testing.T) {
			db := newTestDB(t)
			container := recoveryContainer("container", "demo-app", "daily", "unknown", true)
			delete(container.Labels, key)
			runtime := &fakeWorkflowRecoveryRuntime{containers: []workflowContainerRuntime{container}}
			if err := reconcileWorkflowContainers(context.Background(), db, runtime); err == nil {
				t.Fatal("accepted ambiguous ownership")
			}
			if len(runtime.stopped) != 0 || len(runtime.removed) != 0 {
				t.Fatal("touched unverified container")
			}
		})
	}
	db := newTestDB(t)
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example.invalid/workflow:v1"})
	run, err := createWorkflowRunRecord(context.Background(), db, workflowRun{ProjectName: "demo-app", WorkflowName: "daily", SourceImageRef: "example.invalid/workflow:v1", Status: workflowRunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	runtime := &fakeWorkflowRecoveryRuntime{containers: []workflowContainerRuntime{recoveryContainer("container", "other-project", "daily", run.ID, true)}}
	if err := reconcileWorkflowContainers(context.Background(), db, runtime); err == nil || len(runtime.removed) != 0 {
		t.Fatal("touched mismatched run ownership")
	}
}

func TestWorkflowRecoveryFailureBlocksDispatchAndCanRetry(t *testing.T) {
	for _, failure := range []string{"list", "stop", "remove", "timeout"} {
		t.Run(failure, func(t *testing.T) {
			db := newTestDB(t)
			seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example.invalid/workflow:v1"})
			run, err := createWorkflowRunRecord(context.Background(), db, workflowRun{ProjectName: "demo-app", WorkflowName: "daily", SourceImageRef: "example.invalid/workflow:v1", Status: workflowRunStatusRunning})
			if err != nil {
				t.Fatal(err)
			}
			runtime := &fakeWorkflowRecoveryRuntime{containers: []workflowContainerRuntime{recoveryContainer("container", "demo-app", "daily", run.ID, true)}}
			sentinel := errors.New("runtime failure")
			if failure == "timeout" {
				sentinel = context.DeadlineExceeded
			}
			switch failure {
			case "list", "timeout":
				runtime.listErr = sentinel
			case "stop":
				runtime.stopErr = sentinel
			case "remove":
				runtime.removeErr = sentinel
			}
			waiting, err := createWorkflowRunRecord(context.Background(), db, workflowRun{ProjectName: "demo-app", WorkflowName: "daily", SourceImageRef: "example.invalid/workflow:v1", Status: workflowRunStatusQueued})
			if err != nil {
				t.Fatal(err)
			}
			// A nil processor would panic if Start dispatched despite cleanup failure.
			manager := newWorkflowManager(db, nil)
			if err := manager.Start(context.Background(), runtime); !errors.Is(err, sentinel) {
				t.Fatalf("startup did not fail closed: %v", err)
			}
			got, _ := getWorkflowRunByID(context.Background(), db, run.ID)
			if got.Status != workflowRunStatusRunning {
				t.Fatalf("premature terminal result: %+v", got)
			}
			queued, _ := getWorkflowRunByID(context.Background(), db, waiting.ID)
			if queued.Status != workflowRunStatusQueued {
				t.Fatal("startup failure claimed queued work")
			}
			runtime.listErr, runtime.stopErr, runtime.removeErr = nil, nil, nil
			if err := reconcileWorkflowContainers(context.Background(), db, runtime); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWorkflowRecoveryQuarantinesQueuedContainerBeforeCleanup(t *testing.T) {
	db := newTestDB(t)
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example.invalid/workflow:v1"})
	run, err := createQueuedWorkflowRun(context.Background(), db, "demo-app", "daily", workflowRunTriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &fakeWorkflowRecoveryRuntime{
		containers: []workflowContainerRuntime{recoveryContainer("container", "demo-app", "daily", run.ID, true)},
		removeErr:  errors.New("cleanup failed"),
	}
	if err := reconcileWorkflowContainers(context.Background(), db, runtime); err == nil {
		t.Fatal("cleanup failure ignored")
	}
	got, _ := getWorkflowRunByID(context.Background(), db, run.ID)
	if got.Status != workflowRunStatusPreparing {
		t.Fatalf("ambiguous queued work could replay: %+v", got)
	}
	// Simulate a crash after container removal but before recording failure.
	runtime.containers, runtime.removeErr = nil, nil
	if err := reconcileWorkflowContainers(context.Background(), db, runtime); err != nil {
		t.Fatal(err)
	}
	got, _ = getWorkflowRunByID(context.Background(), db, run.ID)
	if got.Status != workflowRunStatusFailed {
		t.Fatal("lost quarantine across restart")
	}
}

func TestWorkflowRecoveryPreservesQueuedWorkAndCleansAfterCancellation(t *testing.T) {
	db := newTestDB(t)
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "daily", SourceImageRef: "example.invalid/workflow:v1"})
	for _, status := range []string{workflowRunStatusQueued, workflowRunStatusPreparing, workflowRunStatusRunning} {
		if _, err := createWorkflowRunRecord(context.Background(), db, workflowRun{ID: status, ProjectName: "demo-app", WorkflowName: "daily", SourceImageRef: "example.invalid/workflow:v1", Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runtime := &fakeWorkflowRecoveryRuntime{containers: []workflowContainerRuntime{recoveryContainer("orphan", "demo-app", "daily", "unknown", true)}}
	manager := newWorkflowManager(db, nil)
	if err := manager.Start(ctx, runtime); !errors.Is(err, context.Canceled) {
		t.Fatalf("started canceled worker: %v", err)
	}
	if len(runtime.removed) != 1 || runtime.deadline.IsZero() || time.Until(runtime.deadline) > workflowRecoveryTimeout {
		t.Fatal("cleanup did not use independent bounded context")
	}
	queued, _ := getWorkflowRunByID(context.Background(), db, workflowRunStatusQueued)
	if queued.Status != workflowRunStatusQueued {
		t.Fatal("recovery discarded queued work with no container")
	}
	for _, id := range []string{workflowRunStatusPreparing, workflowRunStatusRunning} {
		run, _ := getWorkflowRunByID(context.Background(), db, id)
		if run.Status != workflowRunStatusFailed {
			t.Fatalf("missing-container run not failed: %+v", run)
		}
	}
}
