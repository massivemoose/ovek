package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/massivemoose/ovek/internal/brainapi"
)

// Check the effective native config before the real app binary can start.
type executionAcceptanceRuntime struct{ *podmanRuntime }

func (runtime executionAcceptanceRuntime) StartWorkflowContainer(ctx context.Context, id string) error {
	container, err := runtime.client.ContainerInspect(ctx, id)
	if err != nil {
		return err
	}
	if container.Config == nil {
		return errors.New("missing workflow config")
	}
	if len(container.Config.Entrypoint) > 0 && container.Config.Entrypoint[0] == "/algo-moose" {
		if !reflect.DeepEqual([]string(container.Config.Entrypoint), []string{"/algo-moose"}) || !reflect.DeepEqual([]string(container.Config.Cmd), []string{"--version"}) {
			return errors.New("refusing to start Algo Moose except exact --version")
		}
	}
	return runtime.podmanRuntime.StartWorkflowContainer(ctx, id)
}

func TestWorkflowExecutionPodmanAcceptance(t *testing.T) {
	if os.Getenv("OVEK_EXECUTION_PODMAN_ACCEPTANCE") != "1" {
		t.Skip("requires isolated rootful Linux Podman command fixture")
	}
	root := os.Getenv("OVEK_EXECUTION_ACCEPTANCE_DIR")
	if err := validateStorageRoot(root); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	podman, err := newPodmanRuntime("unix:///run/podman/podman.sock", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = podman.Close() })
	podman.projectsHostDataDir = filepath.Join(root, "projects")
	if err := os.MkdirAll(podman.projectsHostDataDir, 0755); err != nil {
		t.Fatal(err)
	}
	podman.puller = cachedAcceptancePuller{podman}
	runtime := executionAcceptanceRuntime{podman}
	db, err := openBrainDB(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	configStore := newTestProjectConfigStore(t, db)
	project := "h04-commands"
	settings := projectSettingsService{db: db, runtime: podman, projectsHostDataDir: podman.projectsHostDataDir}
	if _, err := settings.Set(ctx, project, brainapi.SetProjectSettingsRequest{DatabaseMode: "none", Create: true}, "acceptance"); err != nil {
		t.Fatal(err)
	}
	cleaner := newManagedProjectCleaner(db, podman, filepath.Join(root, "state"))
	cleaner.projectsHostDataDir = podman.projectsHostDataDir
	t.Cleanup(func() {
		if err := cleaner.RemoveRuntime(context.Background(), project, projectRuntimeRemovalOptions{RemoveDatabase: true}); err != nil {
			t.Error(err)
		}
	})
	image := "localhost/ovek-h04-commands:test"
	inspected, err := podman.client.ImageInspect(ctx, image)
	if err != nil {
		t.Fatal(err)
	}
	processor := newManagedWorkflowProcessor(db, runtime, filepath.Join(root, "state"), podman.projectsHostDataDir, defaultPocketBaseImage, configStore)
	for _, test := range []struct {
		name    string
		command *string
		args    brainapi.WorkflowArgs
		want    []string
		mutate  bool
		version bool
	}{
		{name: "image-defaults", want: []string{"/probe", "image-default"}},
		{name: "command-only", command: executionCommand("/alternate"), want: []string{"/alternate", "image-default"}},
		{name: "args-only", args: brainapi.WorkflowArgs{"heartbeat", "", "λ", "quote\"", "$(touch /var/lib/ovek/project/unexpected)"}, want: []string{"/probe", "heartbeat", "", "λ", "quote\"", "$(touch /var/lib/ovek/project/unexpected)"}},
		{name: "clear-args", args: brainapi.WorkflowArgs{}, want: []string{"/probe"}},
		{name: "command-clear-args", command: executionCommand("/alternate"), args: brainapi.WorkflowArgs{}, want: []string{"/alternate"}},
		{name: "literal-command", command: executionCommand("/program with spaces"), args: brainapi.WorkflowArgs{"", "λ"}, want: []string{"/program with spaces", "", "λ"}},
		{name: "preview", args: brainapi.WorkflowArgs{"preview"}, want: []string{"/probe", "preview"}},
		{name: "execute-fake", args: brainapi.WorkflowArgs{"execute-fake"}, want: []string{"/probe", "execute-fake"}},
		{name: "queued-snapshot", command: executionCommand("/alternate"), args: brainapi.WorkflowArgs{"first", ""}, want: []string{"/alternate", "first", ""}, mutate: true},
		{name: "algo-moose-version", command: executionCommand("/algo-moose"), args: brainapi.WorkflowArgs{"--version"}, version: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			definition := workflowDefinition{ProjectName: project, Name: test.name, SourceImageRef: image, RuntimeImageID: inspected.ID, Command: test.command, Args: test.args}
			if _, err := upsertWorkflowDefinition(ctx, db, definition); err != nil {
				t.Fatal(err)
			}
			queued, err := createQueuedWorkflowRun(ctx, db, project, test.name, workflowRunTriggerManual)
			if err != nil {
				t.Fatal(err)
			}
			if test.mutate {
				definition.Command = executionCommand("/probe")
				definition.Args = brainapi.WorkflowArgs{"changed"}
				if _, err := upsertWorkflowDefinition(ctx, db, definition); err != nil {
					t.Fatal(err)
				}
			}
			id, found, err := claimNextQueuedWorkflowRun(ctx, db)
			if err != nil || !found || id != queued.ID {
				t.Fatalf("claim %s %t %v", id, found, err)
			}
			run, err := getWorkflowRunByID(ctx, db, id)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(run.Args, test.args) {
				t.Fatal("queued args changed or collapsed")
			}
			result, err := processor.Process(ctx, run)
			if err != nil {
				t.Fatal(err)
			}
			logs, err := os.ReadFile(result.LogPath)
			if err != nil {
				t.Fatal(err)
			}
			if test.version {
				if !strings.HasPrefix(string(logs), "Version:\t") {
					t.Fatalf("version-only output missing: %q", logs)
				}
			} else {
				var got []string
				if err := json.Unmarshal(logs, &got); err != nil {
					t.Fatalf("invalid probe output: %v %q", err, logs)
				}
				if !reflect.DeepEqual(got, test.want) {
					t.Fatalf("effective argv got%q want%q", got, test.want)
				}
			}
			if err := markWorkflowRunSucceeded(db, id, time.Now().UTC().Format(time.RFC3339Nano), result); err != nil {
				t.Fatal(err)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(podman.projectsHostDataDir, project, "data", "unexpected")); !os.IsNotExist(err) {
		t.Fatal("arguments were interpreted by a shell", err)
	}
	if queryCount(t, db, "SELECT COUNT(*) FROM workflow_runs WHERE status='succeeded'") != 10 {
		t.Fatal("not all accepted runs succeeded")
	}
}
