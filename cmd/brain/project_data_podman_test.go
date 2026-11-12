package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/massivemoose/ovek/internal/brainapi"
)

// prepare intentionally leaves one harmless app for the host reboot; resume verifies and removes it.
func TestProjectDataPodmanAcceptance(t *testing.T) {
	phase := os.Getenv("OVEK_DATA_ACCEPTANCE_PHASE")
	if phase == "" {
		t.Skip("requires isolated Linux rootful Podman fixture and actual host reboot")
	}
	if phase != "prepare" && phase != "resume" {
		t.Fatal("phase must be prepare or resume")
	}
	hostRoot := os.Getenv("OVEK_DATA_ACCEPTANCE_HOST_DIR")
	if err := validateStorageRoot(hostRoot); err != nil {
		t.Fatal(err)
	}
	// The caller binds the control-plane state at a different container path on purpose.
	stateDir := "/control"
	projects := filepath.Join(hostRoot, "non-default-projects")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	runtime, err := newPodmanRuntime("unix:///run/podman/podman.sock", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	runtime.projectsHostDataDir = projects
	runtime.puller = cachedAcceptancePuller{runtime}
	db, err := openBrainDB(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	configStore := newTestProjectConfigStore(t, db)
	settings := projectSettingsService{db: db, runtime: runtime, projectsHostDataDir: projects}
	cleaner := newManagedProjectCleaner(db, runtime, stateDir)
	cleaner.projectsHostDataDir = projects
	readApp := func(project, version string, counter int) {
		t.Helper()
		deployment, found, err := getProjectCurrentDeployment(db, project)
		if err != nil || !found {
			t.Fatalf("current deployment %v %v", found, err)
		}
		target, err := runtime.ResolveProjectAppReadinessTarget(ctx, project, deployment.ID)
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Timeout: 5 * time.Second}
		response, err := client.Get(target.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var value struct {
			UID          int    `json:"uid"`
			GID          int    `json:"gid"`
			Counter      int    `json:"counter"`
			WorkflowFile bool   `json:"workflowFile"`
			Version      string `json:"version"`
		}
		if err := json.NewDecoder(response.Body).Decode(&value); err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != 200 || value.UID != 65532 || value.GID != 65532 || value.Counter != counter || value.Version != version || value.WorkflowFile != (counter == 2) {
			t.Fatalf("unexpected app state: %#v", value)
		}
	}
	if phase == "resume" {
		old, err := os.ReadFile(filepath.Join(stateDir, "boot-id-before"))
		if err != nil {
			t.Fatal(err)
		}
		now, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err != nil {
			t.Fatal(err)
		}
		if string(old) == string(now) {
			t.Fatal("host did not reboot")
		}
		if err := resumeRunningProjects(ctx, db, runtime, defaultPocketBaseImage, projects); err != nil {
			t.Fatal(err)
		}
		readApp("h03-shared", "replacement", 2)
		if err := cleaner.RemoveRuntime(ctx, "h03-shared", projectRuntimeRemovalOptions{RemoveDatabase: true}); err != nil {
			t.Fatal(err)
		}
		if value, err := os.ReadFile(filepath.Join(projects, "h03-shared", "data", "from-workflow")); err != nil || string(value) != "workflow-wrote" {
			t.Fatal("app removal lost data", err)
		}
		fmt.Println("actual host reboot, non-root app recovery and retained shared data passed")
		return
	}
	if exists, err := projectExists(db, "h03-shared"); err != nil || exists {
		t.Fatal("prepare requires fresh isolated state", err)
	}
	deploy := func(project, id, image string) {
		t.Helper()
		builder := processorFunc(func(context.Context, job) (deploymentResult, error) {
			return deploymentResult{ImageRef: image, LogPath: filepath.Join(stateDir, id+".log")}, nil
		})
		processor := newManagedDeploymentProcessor(db, builder, runtime, projects, defaultPocketBaseImage, configStore)
		result, err := processor.Process(ctx, job{ID: id, ProjectName: project})
		if err != nil {
			t.Fatal(err)
		}
		seedCurrentDeployment(t, db, deploymentRecord{ID: id, ProjectName: project, ImageRef: image, AppContainerName: result.AppContainerName, NetworkName: result.NetworkName, Status: deploymentStatusSucceeded, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)})
		if err := processor.FinalizeDeployment(ctx, job{ID: id, ProjectName: project}, result); err != nil {
			t.Fatal(err)
		}
	}
	for _, project := range []string{"h03-shared", "h03-other"} {
		if _, err := settings.Set(ctx, project, brainapi.SetProjectSettingsRequest{DatabaseMode: "none", Create: true}, "acceptance"); err != nil {
			t.Fatal(err)
		}
	}
	deploy("h03-shared", "h03-initial", "localhost/ovek-h03-app:initial")
	readApp("h03-shared", "initial", 1)
	workflow := newManagedWorkflowProcessor(db, runtime, stateDir, projects, defaultPocketBaseImage, configStore)
	workflow.hostDataDir = filepath.Join(hostRoot, "state")
	result, err := workflow.Process(ctx, workflowRun{ID: "h03-workflow", ProjectName: "h03-shared", WorkflowName: "probe", SourceImageRef: "localhost/ovek-h03-workflow:test", Payload: []byte(`{"synthetic":true}`)})
	if err != nil {
		t.Fatal(err)
	}
	logs, err := os.ReadFile(result.LogPath)
	if err != nil || !strings.Contains(string(logs), "shared-data workflow passed; payload read-only; uid=65532") {
		t.Fatalf("workflow proof missing: %v %s", err, logs)
	}
	readApp("h03-shared", "initial", 2)
	deploy("h03-other", "h03-other-initial", "localhost/ovek-h03-app:initial")
	readApp("h03-other", "initial", 1)
	deploy("h03-shared", "h03-replacement", "localhost/ovek-h03-app:replacement")
	readApp("h03-shared", "replacement", 2)
	if _, err := runtime.client.ContainerInspect(ctx, appContainerName("h03-shared", "h03-initial")); !cerrdefs.IsNotFound(err) {
		t.Fatalf("old app not replaced: %v", err)
	}
	deployment, _, err := getProjectCurrentDeployment(db, "h03-shared")
	if err != nil {
		t.Fatal(err)
	}
	inspected, err := runtime.client.ContainerInspect(ctx, deployment.AppContainerName)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateProjectDataMount(inspected, filepath.Join(projects, "h03-shared", "data")); err != nil {
		t.Fatal(err)
	}
	for _, mount := range inspected.Mounts {
		if strings.Contains(mount.Source, "h03-other") || strings.Contains(mount.Source, workflowPayloadsDirName) {
			t.Fatal("app exposed another project or workflow payload", mount.Source)
		}
	}
	lifecycle := newManagedProjectRuntimeService(db, runtime)
	if _, err := lifecycle.StopRuntime(ctx, "h03-shared"); err != nil {
		t.Fatal(err)
	}
	if _, err := lifecycle.StartRuntime(ctx, "h03-shared"); err != nil {
		t.Fatal(err)
	}
	readApp("h03-shared", "replacement", 2)
	if err := cleaner.RemoveRuntime(ctx, "h03-other", projectRuntimeRemovalOptions{RemoveDatabase: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(projects, "h03-other", "data", "state.db")); err != nil {
		t.Fatal("removal lost another project's data", err)
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "boot-id-before"), boot, 0600); err != nil {
		t.Fatal(err)
	}
	fmt.Println("non-root app/workflow SQLite + file sharing, isolated project, replacement, private payload, lifecycle and removal passed; harmless app retained for reboot")
}
