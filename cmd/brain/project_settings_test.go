package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/massivemoose/ovek/internal/brainapi"
)

func TestProjectSettingsCreationValidationAndVersions(t *testing.T) {
	db := newTestDB(t)
	ctx := context.Background()
	svc := projectSettingsService{db: db, projectsHostDataDir: t.TempDir()}
	for _, mode := range []string{"", "NONE", "sqlite", " none"} {
		if _, err := svc.Set(ctx, "demo", brainapi.SetProjectSettingsRequest{DatabaseMode: mode, Create: true}, "test"); err == nil {
			t.Fatalf("accepted %q", mode)
		}
	}
	if queryCount(t, db, "SELECT COUNT(*) FROM projects") != 0 {
		t.Fatal("invalid settings created project")
	}
	if _, err := svc.Set(ctx, "demo", brainapi.SetProjectSettingsRequest{DatabaseMode: "none"}, "test"); !errors.Is(err, errProjectNotFound) {
		t.Fatal(err)
	}
	s, err := svc.Set(ctx, "demo", brainapi.SetProjectSettingsRequest{DatabaseMode: "none", Create: true}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if s.DatabaseMode != "none" || s.Version != 2 {
		t.Fatal(s)
	}
	same, err := svc.Set(ctx, "demo", brainapi.SetProjectSettingsRequest{DatabaseMode: "none"}, "test")
	if err != nil || same != s {
		t.Fatalf("idempotent set: %v %v", same, err)
	}
	next, err := svc.Set(ctx, "demo", brainapi.SetProjectSettingsRequest{DatabaseMode: "pocketbase"}, "test")
	if err != nil || next.Version != 3 {
		t.Fatalf("%v %v", next, err)
	}
}

func TestProjectSettingsConflictsPreserveData(t *testing.T) {
	for _, kind := range []string{"queued-job", "active-job", "queued-run", "preparing-run", "running-run", "deployment", "data", "credentials", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			db := newTestDB(t)
			ctx := context.Background()
			root := t.TempDir()
			svc := projectSettingsService{db: db, projectsHostDataDir: root}
			if err := ensureProject(db, "demo", "now"); err != nil {
				t.Fatal(err)
			}
			var err error
			switch kind {
			case "queued-job", "active-job":
				status := "queued"
				if kind == "active-job" {
					status = "running"
				}
				_, err = db.Exec("INSERT INTO jobs(id,project_name,repo_url,status,created_at) VALUES('job','demo','',?,'now')", status)
			case "queued-run", "preparing-run", "running-run":
				_, err = db.Exec("INSERT INTO workflows(project_name,name,source_image_ref,queue_cap,enabled,created_at,updated_at) VALUES('demo','test','synthetic',64,0,'now','now')")
				if err != nil {
					t.Fatal(err)
				}
				_, err = db.Exec("INSERT INTO workflow_runs(id,project_name,workflow_name,trigger_type,status,source_image_ref,created_at) VALUES('run','demo','test','manual',?,'synthetic','now')", strings.TrimSuffix(kind, "-run"))
			case "deployment":
				_, err = db.Exec("UPDATE projects SET current_deployment_id='dep' WHERE name='demo'")
			case "credentials":
				_, err = db.Exec("INSERT INTO project_pocketbase_credentials VALUES('demo','synthetic','encrypted','now','now')")
			case "data", "symlink":
				path := pocketBaseDataDir(root, "demo")
				if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if kind == "data" {
					err = os.Mkdir(path, 0700)
				} else {
					err = os.Symlink(t.TempDir(), path)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.Set(ctx, "demo", brainapi.SetProjectSettingsRequest{DatabaseMode: "none"}, "test"); !errors.Is(err, errProjectSettingsConflict) {
				t.Fatalf("expected conflict: %v", err)
			}
			s, err := loadProjectSettings(ctx, db, "demo")
			if err != nil || s.DatabaseMode != "pocketbase" || s.Version != 1 {
				t.Fatalf("settings changed: %v %v", s, err)
			}
			if kind == "data" || kind == "symlink" {
				if _, err := os.Lstat(pocketBaseDataDir(root, "demo")); err != nil {
					t.Fatal("data removed", err)
				}
			}
		})
	}
}

func TestProjectSettingsMigrationDefaults(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, m := range migrations[:12] {
		if _, err := db.Exec(m.upSQL); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("INSERT INTO projects(name,status,created_at) VALUES('old','idle','then')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(migrations[12].upSQL); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"old", "fresh"} {
		if name == "fresh" {
			if err := ensureProject(db, name, "now"); err != nil {
				t.Fatal(err)
			}
		}
		s, err := loadProjectSettings(context.Background(), db, name)
		if err != nil || s.DatabaseMode != "pocketbase" || s.Version != 1 {
			t.Fatalf("%s %v %v", name, s, err)
		}
	}
	if _, err := db.Exec("UPDATE projects SET database_mode='invalid'"); err == nil {
		t.Fatal("schema accepted invalid mode")
	}
}

func noDatabaseProject(t *testing.T) (*sql.DB, projectSettingsService) {
	t.Helper()
	db := newTestDB(t)
	svc := projectSettingsService{db: db, projectsHostDataDir: t.TempDir()}
	_, err := svc.Set(context.Background(), "demo-app", brainapi.SetProjectSettingsRequest{DatabaseMode: "none", Create: true}, "test")
	if err != nil {
		t.Fatal(err)
	}
	return db, svc
}

func TestNoDatabaseDeployWorkflowResumeAndCleanup(t *testing.T) {
	db, svc := noDatabaseProject(t)
	ctx := context.Background()
	provisioner := &fakeProjectProvisioner{err: errors.New("PocketBase must not be called")}
	builder := processorFunc(func(context.Context, job) (deploymentResult, error) {
		return deploymentResult{ImageRef: "synthetic", LogPath: filepath.Join(t.TempDir(), "deploy.log")}, nil
	})
	processor := newManagedDeploymentProcessor(db, builder, provisioner, svc.projectsHostDataDir, "unused")
	result, err := processor.Process(ctx, job{ID: "deploy", ProjectName: "demo-app"})
	if err != nil {
		t.Fatal(err)
	}
	if provisioner.calls != 0 || result.PocketBaseContainerName != "" || provisioner.appJob.DatabaseMode != "none" {
		t.Fatalf("unexpected database: %#v %#v", provisioner, result)
	}
	spec := newAppContainerSpec(appSpec{ProjectName: "demo-app", DeploymentID: "deploy", DatabaseMode: provisioner.appJob.DatabaseMode, Env: provisioner.appEnv})
	if slices.Contains(spec.Config.Env, appPocketBaseURLEnv) {
		t.Fatal(spec.Config.Env)
	}
	runtime := &recordingWorkflowExecutionRuntime{}
	workflow := newManagedWorkflowProcessor(db, runtime, t.TempDir(), svc.projectsHostDataDir, "unused", projectConfigStore{})
	if _, err := workflow.Process(ctx, workflowRun{ID: "run", ProjectName: "demo-app", WorkflowName: "test", SourceImageRef: "synthetic"}); err != nil {
		t.Fatal(err)
	}
	if runtime.ensurePocketBaseProject != "" || runtime.createRun.DatabaseMode != "none" {
		t.Fatalf("workflow provisioned database: %#v", runtime)
	}
	if slices.Contains(workflowContainerEnv(runtime.createRun, runtime.createEnv), appPocketBaseURLEnv) {
		t.Fatal("workflow injected database URL")
	}
	seedCurrentDeployment(t, db, deploymentRecord{ID: "deploy", ProjectName: "demo-app", ImageRef: "synthetic", AppContainerName: "app", NetworkName: "net", Status: deploymentStatusSucceeded, CreatedAt: "now"})
	resume := &recordingProjectResume{}
	if err := resumeRunningProjects(ctx, db, resume, "unused", svc.projectsHostDataDir); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(resume.calls, []string{"app:deploy", "app-ready:deploy"}) {
		t.Fatal(resume.calls)
	}
	reader := fakeProjectRuntimeReader{pocketBaseErr: errors.New("database inspection must not run")}
	lifecycle := newManagedProjectRuntimeService(db, reader)
	for _, operation := range []func(context.Context, string) (projectRuntimeView, error){lifecycle.GetRuntime, lifecycle.StopRuntime, lifecycle.StartRuntime, lifecycle.RestartRuntime} {
		view, err := operation(ctx, "demo-app")
		if err != nil || view.DatabaseMode != "none" || view.PocketBase != nil {
			t.Fatalf("no-database lifecycle: %#v %v", view, err)
		}
	}
	cleanRuntime := &fakeProjectCleanupRuntime{}
	cleaner := newManagedProjectCleaner(db, cleanRuntime, t.TempDir())
	if err := cleaner.RemoveRuntime(ctx, "demo-app", projectRuntimeRemovalOptions{RemoveDatabase: true, DeleteDatabaseData: true}); err != nil {
		t.Fatal(err)
	}
	for _, step := range cleanRuntime.sequence {
		if strings.HasPrefix(step, "pocketbase:") {
			t.Fatal(cleanRuntime.sequence)
		}
	}
	if queryCount(t, db, "SELECT COUNT(*) FROM project_pocketbase_credentials") != 0 {
		t.Fatal("created database credential")
	}
}

func TestNoDatabaseStatusInitAndProxy(t *testing.T) {
	db, svc := noDatabaseProject(t)
	service := managedProjectPocketBaseService{db: db}
	s, err := service.Status(context.Background(), "demo-app")
	if err != nil || s.DatabaseMode != "none" || s.ContainerName != "" || s.Initialized {
		t.Fatalf("%v %v", s, err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/projects/{projectName}/pocketbase/init", handleInitProjectPocketBase(service))
	mux.HandleFunc("GET /v1/projects/{projectName}/pocketbase/proxy", handleProxyProjectPocketBase(service))
	mux.HandleFunc("PUT /v1/projects/{projectName}/settings", handleProjectSettings(svc))
	for _, path := range []string{"/pocketbase/init", "/pocketbase/proxy"} {
		method := "POST"
		if strings.HasSuffix(path, "proxy") {
			method = "GET"
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, "/v1/projects/demo-app"+path, nil))
		if w.Code != 409 || !strings.Contains(w.Body.String(), "not configured") {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
	for _, body := range []string{`{}`, `{"databaseMode":"sqlite"}`, `{"databaseMode":"none","unknown":true}`} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("PUT", "/v1/projects/demo-app/settings", strings.NewReader(body)))
		if w.Code != 400 {
			t.Fatalf("accepted invalid settings: %d %s", w.Code, w.Body.String())
		}
	}
}

func TestProjectSettingsProductionAuthentication(t *testing.T) {
	handler, db := newProdTestHandler(t)
	key, err := bootstrapAdminUser(db, "admin", "synthetic-secret-pass")
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"GET", "PUT"} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, "/v1/projects/demo/settings", strings.NewReader(`{"databaseMode":"none","create":true}`)))
		if w.Code != 401 {
			t.Fatalf("unauthenticated %s returned%d", method, w.Code)
		}
	}
	r := httptest.NewRequest("PUT", "/v1/projects/demo/settings", strings.NewReader(`{"databaseMode":"none","create":true}`))
	r.Header.Set(headerAPIKey, key)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	assertAPIError(t, w, 401, errorCodeReauthRequired, "reauth required")
	token, _, err := issueReauthToken(context.Background(), db, mustValidateAPIKey(t, db, key), "synthetic-secret-pass")
	if err != nil {
		t.Fatal(err)
	}
	r = httptest.NewRequest("PUT", "/v1/projects/demo/settings", strings.NewReader(`{"databaseMode":"none","create":true}`))
	r.Header.Set(headerAPIKey, key)
	r.Header.Set(headerReauthToken, token)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("authorized mutation%d %s", w.Code, w.Body.String())
	}
}

func TestRuntimeConfigRejectsLegacyReservedEnvironment(t *testing.T) {
	db := newTestDB(t)
	store := newTestProjectConfigStore(t, db)
	mutation, err := store.SetEnvironmentEntry(context.Background(), "demo", "EXAMPLE", "synthetic", false, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE project_config_entries SET name='POCKETBASE_URL' WHERE project_name='demo'"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ResolveRuntimeConfig(context.Background(), "demo", mutation.RevisionID); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("accepted conflicting env %v", err)
	}
}

func TestProjectDatabaseRemovalAllowsExplicitModeChange(t *testing.T) {
	db := newTestDB(t)
	root := t.TempDir()
	ctx := context.Background()
	if err := ensureProject(db, "demo", "now"); err != nil {
		t.Fatal(err)
	}
	data := pocketBaseDataDir(root, "demo")
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO project_pocketbase_credentials VALUES('demo','synthetic','encrypted','now','now')"); err != nil {
		t.Fatal(err)
	}
	cleaner := newManagedProjectCleaner(db, &fakeProjectCleanupRuntime{}, t.TempDir())
	cleaner.projectsHostDataDir = root
	if err := cleaner.RemoveRuntime(ctx, "demo", projectRuntimeRemovalOptions{RemoveDatabase: true}); err != nil {
		t.Fatal(err)
	}
	service := projectSettingsService{db: db, projectsHostDataDir: root}
	if _, err := service.Set(ctx, "demo", brainapi.SetProjectSettingsRequest{DatabaseMode: "none"}, "test"); !errors.Is(err, errProjectSettingsConflict) {
		t.Fatalf("preserved data unprotected: %v", err)
	}
	if err := cleaner.RemoveRuntime(ctx, "demo", projectRuntimeRemovalOptions{RemoveDatabase: true, DeleteDatabaseData: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Set(ctx, "demo", brainapi.SetProjectSettingsRequest{DatabaseMode: "none"}, "test"); err != nil {
		t.Fatal(err)
	}
	if queryCount(t, db, "SELECT COUNT(*) FROM project_pocketbase_credentials") != 0 {
		t.Fatal("managed credential retained after explicit deletion")
	}
}
