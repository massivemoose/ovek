package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	dockercontainer "github.com/docker/docker/api/types/container"
	dockerimage "github.com/docker/docker/api/types/image"
	"github.com/massivemoose/ovek/internal/brainapi"
	dockeroci "github.com/moby/docker-image-spec/specs-go/v1"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func executionCommand(value string) *string { return &value }

func TestWorkflowExecutionSnapshotsSurviveUpdatesAndClaim(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	definition := workflowDefinition{ProjectName: "demo", Name: "task", SourceImageRef: "synthetic:v1", Command: executionCommand("/first"), Args: brainapi.WorkflowArgs{"", "λ", "literal;value"}, Schedule: "@hourly", Enabled: true}
	if _, err := upsertWorkflowDefinition(ctx, db, definition); err != nil {
		t.Fatal(err)
	}
	options := createWorkflowRunOptions{IdempotencyKey: "same", TriggerType: workflowRunTriggerAPI}
	queued, _, err := createQueuedWorkflowRunWithOptions(ctx, db, "demo", "task", options)
	if err != nil {
		t.Fatal(err)
	}
	// A skipped scheduled tick records the same accepted definition, too.
	skipped, err := createScheduledWorkflowRun(ctx, db, "demo", "task")
	if err != nil {
		t.Fatal(err)
	}
	if skipped.Status != workflowRunStatusSkipped || !reflect.DeepEqual(skipped.Args, definition.Args) {
		t.Fatal(skipped)
	}
	definition.Command = executionCommand("/changed")
	definition.Args = brainapi.WorkflowArgs{}
	if _, err := upsertWorkflowDefinition(ctx, db, definition); err != nil {
		t.Fatal(err)
	}
	id, found, err := claimNextQueuedWorkflowRun(ctx, db)
	if err != nil || !found || id != queued.ID {
		t.Fatalf("%s %t %v", id, found, err)
	}
	claimed, err := getWorkflowRunByID(ctx, db, id)
	if err != nil {
		t.Fatal(err)
	}
	if claimed.Command == nil || *claimed.Command != "/first" || !reflect.DeepEqual(claimed.Args, brainapi.WorkflowArgs{"", "λ", "literal;value"}) {
		t.Fatalf("queued execution mutated: %#v", claimed)
	}
	same, created, err := createQueuedWorkflowRunWithOptions(ctx, db, "demo", "task", options)
	if err != nil || created || same.ID != id || !reflect.DeepEqual(same.Args, claimed.Args) {
		t.Fatalf("idempotent snapshot changed: %#v %t %v", same, created, err)
	}
	definitions, err := listWorkflowDefinitions(ctx, db, "demo")
	if err != nil || definitions[0].Args == nil || len(definitions[0].Args) != 0 {
		t.Fatalf("lost explicit empty array: %#v %v", definitions, err)
	}
	scheduledDefinitions, err := listScheduledWorkflowDefinitions(ctx, db)
	if err != nil || scheduledDefinitions[0].Args == nil {
		t.Fatalf("scheduler lost fields: %#v %v", scheduledDefinitions, err)
	}
	if _, err := db.Exec("UPDATE workflow_runs SET status='succeeded' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	scheduled, err := createScheduledWorkflowRun(ctx, db, "demo", "task")
	if err != nil || scheduled.Command == nil || *scheduled.Command != "/changed" || scheduled.Args == nil {
		t.Fatalf("scheduled snapshot: %#v %v", scheduled, err)
	}
	listed, err := listWorkflowRuns(ctx, db, "demo", 20)
	if err != nil || len(listed) != 3 {
		t.Fatalf("run scans %d %v", len(listed), err)
	}
}

func TestWorkflowExecutionOldRowsKeepImageDefaults(t *testing.T) {
	db, err := openBrainDB(createV9BrainFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if _, err := upsertWorkflowDefinition(ctx, db, workflowDefinition{ProjectName: "fixture-app", Name: "daily", SourceImageRef: "synthetic:v2", Command: executionCommand("/changed"), Args: brainapi.WorkflowArgs{"new"}}); err != nil {
		t.Fatal(err)
	}
	run, err := getWorkflowRun(ctx, db, "fixture-app", "fixture-queued")
	if err != nil {
		t.Fatal(err)
	}
	if run.Command != nil || run.Args != nil {
		t.Fatalf("historical row inherited new definition: %#v", run)
	}
	assertMigrationRecorded(t, db, 14)
}

func TestWorkflowExecutionAPIRejectsBeforeMutationOrImagePull(t *testing.T) {
	resolver := &recordingWorkflowImageResolver{}
	handler, db := newTestHandlerWithWorkflowImageResolver(t, resolver)
	for _, body := range []string{`{"imageRef":"synthetic:v1","command":""}`, `{"imageRef":"synthetic:v1","args":[null]}`, `{"imageRef":"synthetic:v1","args":["a\u0000b"]}`, `{"imageRef":"synthetic:v1","args":"bad"}`} {
		request := httptest.NewRequest(http.MethodPut, "/v1/projects/demo/workflows/task", strings.NewReader(body))
		request.Header.Set(headerAPIKey, "test-key")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != 400 {
			t.Fatalf("accepted invalid execution: %d %s", response.Code, response.Body.String())
		}
	}
	if len(resolver.calls) != 0 || queryCount(t, db, "SELECT COUNT(*) FROM projects") != 0 {
		t.Fatal("invalid execution mutated or pulled image")
	}
	for _, args := range []string{"[]", "null", `["","λ"]`} {
		request := httptest.NewRequest(http.MethodPut, "/v1/projects/demo/workflows/task", strings.NewReader(`{"imageRef":"ghcr.io/example/test:v1","command":"/probe","args":`+args+`}`))
		request.Header.Set(headerAPIKey, "test-key")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != 200 {
			t.Fatalf("%d %s", response.Code, response.Body.String())
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if string(got["args"]) != args {
			t.Fatalf("response collapsed args: %s", response.Body.String())
		}
	}
}

func TestWorkflowExecutionOCIImageDefaults(t *testing.T) {
	for _, test := range []struct {
		name       string
		command    *string
		args       brainapi.WorkflowArgs
		entrypoint []string
		cmd        []string
	}{
		{name: "default"}, {name: "command only", command: executionCommand("/alternate"), entrypoint: []string{"/alternate"}, cmd: []string{"image-default"}},
		{name: "args only", args: brainapi.WorkflowArgs{"", "λ"}, entrypoint: []string{"/probe"}, cmd: []string{"", "λ"}},
		{name: "clear args", args: brainapi.WorkflowArgs{}, entrypoint: []string{"/probe"}, cmd: []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &fakeDockerClient{imageInspectResponse: dockerimage.InspectResponse{Config: &dockeroci.DockerOCIImageConfig{ImageConfig: ocispec.ImageConfig{Entrypoint: []string{"/probe"}, Cmd: []string{"image-default"}}}}}
			runtime := newDockerRuntime(client)
			config := &dockercontainer.Config{Image: "synthetic"}
			if err := runtime.resolveWorkflowExecution(context.Background(), workflowRun{Command: test.command, Args: test.args}, config); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual([]string(config.Entrypoint), test.entrypoint) || !reflect.DeepEqual([]string(config.Cmd), test.cmd) {
				t.Fatalf("%#v", config)
			}
			encoded, err := json.Marshal(config)
			if err != nil {
				t.Fatal(err)
			}
			if test.name == "clear args" && !strings.Contains(string(encoded), `"Cmd":[]`) {
				t.Fatal("empty Cmd disappeared in SDK JSON")
			}
		})
	}
	client := &fakeDockerClient{imageInspectResponse: dockerimage.InspectResponse{Config: &dockeroci.DockerOCIImageConfig{ImageConfig: ocispec.ImageConfig{Cmd: []string{"/program"}}}}}
	if err := newDockerRuntime(client).resolveWorkflowExecution(context.Background(), workflowRun{Args: brainapi.WorkflowArgs{}}, &dockercontainer.Config{Image: "synthetic"}); err == nil {
		t.Fatal("cleared args resurrected image Cmd executable")
	}
}
