package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWorkflowNamedTimezoneDST(t *testing.T) {
	for _, test := range []struct{ name, spec, zone, from, want string }{
		{"UTC", "0 9 * * *", "UTC", "2026-03-07T00:00:00Z", "2026-03-07T09:00:00Z"},
		{"before spring", "0 9 * * *", "America/New_York", "2026-03-07T00:00:00Z", "2026-03-07T14:00:00Z"},
		{"after spring", "0 9 * * *", "America/New_York", "2026-03-08T00:00:00Z", "2026-03-08T13:00:00Z"},
		{"after fall", "0 9 * * *", "America/New_York", "2026-11-01T00:00:00Z", "2026-11-01T14:00:00Z"},
		{"missing civil time", "30 2 * * *", "America/New_York", "2026-03-08T06:59:00Z", "2026-03-09T06:30:00Z"},
		{"first repeated time", "30 1 * * *", "America/New_York", "2026-11-01T04:00:00Z", "2026-11-01T05:30:00Z"},
		{"second repeated time", "30 1 * * *", "America/New_York", "2026-11-01T05:30:00Z", "2026-11-01T06:30:00Z"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, zone, schedule, err := compileWorkflowSchedule(test.spec, test.zone)
			if err != nil {
				t.Fatal(err)
			}
			from, err := time.Parse(time.RFC3339, test.from)
			if err != nil {
				t.Fatal(err)
			}
			got := schedule.Next(from).UTC().Format(time.RFC3339)
			if got != test.want || zone != test.zone {
				t.Fatalf("%s %s", zone, got)
			}
		})
	}
	for _, spec := range []string{"TZ=America/New_York 0 9 * * *", "CRON_TZ=UTC 0 9 * * *", "TZ=UTC", "CRON_TZ=UTC"} {
		if _, _, _, err := compileWorkflowSchedule(spec, "UTC"); err == nil {
			t.Fatalf("accepted embedded timezone: %s", spec)
		}
	}
	for _, zone := range []string{"Local", "Mars/Nope", "/etc/passwd", "../UTC"} {
		if _, _, _, err := compileWorkflowSchedule("", zone); err == nil {
			t.Fatalf("accepted invalid zone %s", zone)
		}
	}
}

func TestWorkflowScheduleRestartReplacementAndQueuedHistory(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	timeout := "2s"
	definition, err := upsertWorkflowDefinition(ctx, db, workflowDefinition{ProjectName: "demo", Name: "task", SourceImageRef: "synthetic", Schedule: "0 9 * * 1-5", ScheduleTimezone: "America/New_York", Timeout: &timeout, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if definition.NextScheduledAt == "" {
		t.Fatal("missing next fire time")
	}
	run, _, err := createQueuedWorkflowRunWithOptions(ctx, db, "demo", "task", createWorkflowRunOptions{RunTimeout: 7 * time.Second})
	if err != nil || run.Timeout != "2s" {
		t.Fatalf("%#v %v", run, err)
	}
	old := "2020-01-01T00:00:00Z"
	if _, err := db.Exec("UPDATE workflow_runs SET created_at=? WHERE id=?", old, run.ID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		scheduler := newWorkflowScheduler(db, nil, 7*time.Second)
		runCtx, cancel := context.WithCancel(ctx)
		if err := scheduler.Start(runCtx); err != nil {
			cancel()
			t.Fatal(err)
		}
		id := scheduler.entries[workflowScheduleKey("demo", "task")]
		entry := scheduler.cron.Entry(id)
		if entry.Schedule == nil {
			t.Fatal("schedule not reconstructed")
		}
		from, _ := time.Parse(time.RFC3339, "2026-03-08T00:00:00Z")
		if got := entry.Schedule.Next(from).UTC().Format(time.RFC3339); got != "2026-03-09T13:00:00Z" {
			t.Fatal(got)
		}
		invalid := definition
		invalid.ScheduleTimezone = "bad/zone"
		if err := scheduler.Replace(invalid); err == nil {
			t.Fatal("accepted invalid replacement")
		}
		if scheduler.entries[workflowScheduleKey("demo", "task")] != id {
			t.Fatal("invalid replacement removed old entry")
		}
		cancel()
		<-scheduler.Stop().Done()
	}
	timeout = "9s"
	definition.Timeout = &timeout
	if _, err := upsertWorkflowDefinition(ctx, db, definition); err != nil {
		t.Fatal(err)
	}
	id, found, err := claimNextQueuedWorkflowRun(ctx, db)
	if err != nil || !found || id != run.ID {
		t.Fatalf("old queued run disappeared %s %t %v", id, found, err)
	}
	saved, err := getWorkflowRunByID(ctx, db, id)
	if err != nil || saved.Timeout != "2s" || saved.CreatedAt != old {
		t.Fatalf("queued snapshot changed: %#v %v", saved, err)
	}
	if count := queryCount(t, db, "SELECT COUNT(*) FROM workflow_runs"); count != 1 {
		t.Fatal("restart backfilled missed ticks", count)
	}
}

func TestWorkflowTimeoutInstallDefaultSnapshot(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	definition := workflowDefinition{ProjectName: "demo", Name: "task", SourceImageRef: "synthetic", Schedule: "@hourly", Enabled: true}
	if _, err := upsertWorkflowDefinition(ctx, db, definition); err != nil {
		t.Fatal(err)
	}
	run, _, err := createQueuedWorkflowRunWithOptions(ctx, db, "demo", "task", createWorkflowRunOptions{RunTimeout: 7 * time.Second})
	if err != nil || run.Timeout != "7s" {
		t.Fatalf("%#v %v", run, err)
	}
	skipped, err := createScheduledWorkflowRun(ctx, db, "demo", "task", 8*time.Second)
	if err != nil || skipped.Timeout != "8s" || skipped.Status != workflowRunStatusSkipped {
		t.Fatalf("%#v %v", skipped, err)
	}
	if _, err := db.Exec("UPDATE workflow_runs SET status='succeeded' WHERE id=?", run.ID); err != nil {
		t.Fatal(err)
	}
	scheduled, err := createScheduledWorkflowRun(ctx, db, "demo", "task", 11*time.Second)
	if err != nil || scheduled.Timeout != "11s" {
		t.Fatalf("%#v %v", scheduled, err)
	}
	saved, err := getWorkflowRunByID(ctx, db, run.ID)
	if err != nil || saved.Timeout != "7s" {
		t.Fatal("install default changed saved run", err)
	}
}

func TestWorkflowTimezoneMigrationPreservesLegacyIntent(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, m := range migrations[:14] {
		if _, err := db.Exec(m.upSQL); err != nil {
			t.Fatal(err)
		}
	}
	if err := ensureProject(db, "demo", "now"); err != nil {
		t.Fatal(err)
	}
	for _, schedule := range []string{"CRON_TZ=America/New_York 0 9 * * *", "TZ=Asia/Tokyo 0 9 * * *", "0 9 * * *"} {
		if _, err := db.Exec("INSERT INTO workflows(project_name,name,source_image_ref,schedule,queue_cap,enabled,created_at,updated_at) VALUES('demo',?,'synthetic',?,64,1,'now','now')", schedule, schedule); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(migrations[14].upSQL); err != nil {
		t.Fatal(err)
	}
	defs, err := listWorkflowDefinitions(context.Background(), db, "demo")
	if err != nil {
		t.Fatal(err)
	}
	for _, def := range defs {
		want := "UTC"
		if strings.HasPrefix(def.Name, "CRON_TZ=") {
			want = "America/New_York"
		}
		if strings.HasPrefix(def.Name, "TZ=") {
			want = "Asia/Tokyo"
		}
		if def.Schedule != "0 9 * * *" || def.ScheduleTimezone != want {
			t.Fatalf("legacy meaning lost: %#v", def)
		}
	}
}

func TestWorkflowScheduleAndTimeoutInvalidBeforeMutation(t *testing.T) {
	resolver := &recordingWorkflowImageResolver{}
	handler, db := newTestHandlerWithWorkflowImageResolver(t, resolver)
	for _, extra := range []string{`"scheduleTimezone":"Local"`, `"scheduleTimezone":"Mars/Nope"`, `"schedule":"TZ=UTC 0 9 * * *"`, `"timeout":"0"`, `"timeout":"-1s"`, `"timeout":"bad"`} {
		request := httptest.NewRequest(http.MethodPut, "/v1/projects/demo/workflows/task", strings.NewReader(`{"imageRef":"ghcr.io/example/probe:v1",`+extra+`}`))
		request.Header.Set(headerAPIKey, "test-key")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != 400 {
			t.Fatalf("%d %s", response.Code, response.Body.String())
		}
	}
	if len(resolver.calls) != 0 || queryCount(t, db, "SELECT COUNT(*) FROM projects") != 0 {
		t.Fatal("invalid metadata pulled image or created project")
	}
}

type deadlineRecordingWorkflow struct {
	*recordingWorkflowExecutionRuntime
	remaining time.Duration
}

func (runtime *deadlineRecordingWorkflow) WaitWorkflowContainer(ctx context.Context, id string) (int, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0, errors.New("missing execution deadline")
	}
	runtime.remaining = time.Until(deadline)
	return runtime.recordingWorkflowExecutionRuntime.WaitWorkflowContainer(ctx, id)
}
func TestWorkflowProcessorUsesSavedTimeout(t *testing.T) {
	runtime := &deadlineRecordingWorkflow{recordingWorkflowExecutionRuntime: &recordingWorkflowExecutionRuntime{}}
	processor := newManagedWorkflowProcessor(nil, runtime, t.TempDir(), "/synthetic", defaultPocketBaseImage, projectConfigStore{}, time.Hour)
	if _, err := processor.Process(context.Background(), workflowRun{ID: "budget", ProjectName: "demo", SourceImageRef: "synthetic", Timeout: "2s"}); err != nil {
		t.Fatal(err)
	}
	if runtime.remaining <= 0 || runtime.remaining > 2*time.Second {
		t.Fatalf("saved budget ignored: %v", runtime.remaining)
	}
}
