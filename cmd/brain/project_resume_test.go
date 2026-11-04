package main

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type recordingProjectResume struct {
	calls   []string
	failure error
}

func (runtime *recordingProjectResume) EnsureProjectPocketBase(ctx context.Context, name, image, path string) (string, error) {
	runtime.calls = append(runtime.calls, "database:"+name)
	return "pb", runtime.failure
}
func (runtime *recordingProjectResume) WaitForProjectPocketBaseReady(ctx context.Context, name string) error {
	runtime.calls = append(runtime.calls, "database-ready:"+name)
	return nil
}
func (runtime *recordingProjectResume) StartProjectApp(ctx context.Context, deployment deploymentRecord) error {
	runtime.calls = append(runtime.calls, "app:"+deployment.ID)
	return nil
}
func (runtime *recordingProjectResume) WaitForProjectAppReady(ctx context.Context, job job) error {
	runtime.calls = append(runtime.calls, "app-ready:"+job.ID)
	return nil
}

func TestResumeRunningProjectsPreservesStoppedIntent(t *testing.T) {
	db := newTestDB(t)
	for _, name := range []string{"deploying-app", "running-app", "stopped-app"} {
		seedCurrentDeployment(t, db, deploymentRecord{ID: name + "-deployment", ProjectName: name, ImageRef: "synthetic:v1", AppContainerName: name, NetworkName: name + "-net", PocketBaseContainerName: name + "-pb", Status: deploymentStatusSucceeded, CreatedAt: "2026-11-03T00:00:00Z"})
	}
	if err := setProjectStatus(db, "stopped-app", projectStatusStopped); err != nil {
		t.Fatal(err)
	}
	if err := setProjectStatus(db, "deploying-app", projectStatusDeploying); err != nil {
		t.Fatal(err)
	}
	runtime := &recordingProjectResume{}
	if err := resumeRunningProjects(context.Background(), db, runtime, "synthetic-pb", "/synthetic/projects"); err != nil {
		t.Fatal(err)
	}
	want := []string{"database:deploying-app", "database-ready:deploying-app", "app:deploying-app-deployment", "app-ready:deploying-app-deployment", "database:running-app", "database-ready:running-app", "app:running-app-deployment", "app-ready:running-app-deployment"}
	if !reflect.DeepEqual(runtime.calls, want) {
		t.Fatalf("incorrect resume order or stopped app revived: %v", runtime.calls)
	}
	if queryCount(t, db, `SELECT COUNT(*) FROM workflow_runs`) != 0 {
		t.Fatal("resume created workflow execution")
	}
}

func TestResumeRunningProjectsReportsFailureBeforeStartingApp(t *testing.T) {
	db := newTestDB(t)
	seedCurrentDeployment(t, db, deploymentRecord{ID: "deployment", ProjectName: "demo-app", ImageRef: "synthetic:v1", AppContainerName: "app", NetworkName: "net", PocketBaseContainerName: "pb", Status: deploymentStatusSucceeded, CreatedAt: "2026-11-03T00:00:00Z"})
	failure := errors.New("synthetic database start failure")
	runtime := &recordingProjectResume{failure: failure}
	if err := resumeRunningProjects(context.Background(), db, runtime, "synthetic-pb", "/synthetic/projects"); !errors.Is(err, failure) {
		t.Fatalf("resume error hidden: %v", err)
	}
	if len(runtime.calls) != 1 {
		t.Fatalf("app started before database recovery: %v", runtime.calls)
	}
}
