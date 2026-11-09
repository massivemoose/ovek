package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/massivemoose/ovek/internal/brainapi"
)

// Fixture capsules are built locally; production registry pulling is tested separately.
type cachedAcceptancePuller struct{ runtime *podmanRuntime }

func (p cachedAcceptancePuller) PullImage(ctx context.Context, ref string, _ bool, _ *registryCredentialSecret) error {
	_, err := p.runtime.client.ImageInspect(ctx, ref)
	return err
}

func TestProjectDatabasePodmanAcceptance(t *testing.T) {
	if os.Getenv("OVEK_DATABASE_PODMAN_ACCEPTANCE") != "1" {
		t.Skip("requires isolated Linux rootful Podman fixtures")
	}
	root := os.Getenv("OVEK_DATABASE_ACCEPTANCE_DIR")
	if root == "" {
		t.Fatal("OVEK_DATABASE_ACCEPTANCE_DIR required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	runtime, err := newPodmanRuntime("unix:///run/podman/podman.sock", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	runtime.puller = cachedAcceptancePuller{runtime}
	runtime.projectsHostDataDir = filepath.Join(root, "projects")
	if err := os.MkdirAll(runtime.projectsHostDataDir, 0755); err != nil {
		t.Fatal(err)
	}
	db, err := openBrainDB(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	configStore := newTestProjectConfigStore(t, db)
	svc := projectSettingsService{db: db, runtime: runtime, projectsHostDataDir: filepath.Join(root, "projects")}
	cleaner := newManagedProjectCleaner(db, runtime, root)
	cleaner.projectsHostDataDir = svc.projectsHostDataDir
	for _, project := range []string{"h02-no-db", "h02-signup"} {
		exists, err := projectExists(db, project)
		if err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Fatal("acceptance requires fresh isolated state")
		}
	}
	for _, mode := range []string{"none", "pocketbase"} {
		t.Run(mode, func(t *testing.T) {
			project := "h02-no-db"
			image := "localhost/ovek-h02-app:test"
			if mode == "pocketbase" {
				project = "h02-signup"
				image = "ghcr.io/massivemoose/ovek-signup-example:latest"
			}
			_, err := svc.Set(ctx, project, brainapi.SetProjectSettingsRequest{DatabaseMode: mode, Create: true}, "acceptance")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := cleaner.RemoveRuntime(context.Background(), project, projectRuntimeRemovalOptions{RemoveDatabase: true, DeleteDatabaseData: true}); err != nil {
					t.Error(err)
				}
			})
			revision := ""
			if mode == "pocketbase" {
				pb := newManagedProjectPocketBaseService(db, runtime, svc.projectsHostDataDir, defaultPocketBaseImage, newProjectPocketBaseStore(db, configStore.cipher), configStore)
				status, err := pb.Init(ctx, project, brainapi.InitProjectPocketBaseRequest{AppSecrets: true}, "acceptance")
				if err != nil {
					t.Fatal(err)
				}
				if !status.Initialized || !status.Running || !status.AppSecretsConfigured {
					t.Fatalf("%#v", status)
				}
				revision = status.AppSecretsRevisionID
			}
			builder := processorFunc(func(context.Context, job) (deploymentResult, error) {
				return deploymentResult{ImageRef: image, LogPath: filepath.Join(root, project+"-deploy.log")}, nil
			})
			processor := newManagedDeploymentProcessor(db, builder, runtime, svc.projectsHostDataDir, defaultPocketBaseImage, configStore)
			deploymentID := project + "-deployment"
			result, err := processor.Process(ctx, job{ID: deploymentID, ProjectName: project, ConfigRevisionID: revision})
			if err != nil {
				t.Fatal(err)
			}
			seedCurrentDeployment(t, db, deploymentRecord{ID: deploymentID, ProjectName: project, ImageRef: image, AppContainerName: result.AppContainerName, NetworkName: result.NetworkName, PocketBaseContainerName: result.PocketBaseContainerName, Status: deploymentStatusSucceeded, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)})
			target, err := runtime.ResolveProjectAppReadinessTarget(ctx, project, deploymentID)
			if err != nil {
				t.Fatal(err)
			}
			response, err := http.Get(target.URL)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(response.Body)
			response.Body.Close()
			if response.StatusCode != 200 {
				t.Fatalf("app status%d", response.StatusCode)
			}
			if mode == "none" {
				if !strings.Contains(string(body), "no-database app passed") {
					t.Fatal("wrong fixture app")
				}
				inspected, err := runtime.client.ContainerInspect(ctx, result.AppContainerName)
				if err != nil {
					t.Fatal(err)
				}
				if slices.Contains(inspected.Config.Env, appPocketBaseURLEnv) {
					t.Fatal("injected PocketBase env")
				}
				if _, err := runtime.client.ContainerInspect(ctx, pocketBaseContainerName(project)); !cerrdefs.IsNotFound(err) {
					t.Fatalf("unexpected database container %v", err)
				}
				workflow := newManagedWorkflowProcessor(db, runtime, root, svc.projectsHostDataDir, defaultPocketBaseImage, configStore)
				result, err := workflow.Process(ctx, workflowRun{ID: "acceptance-run", ProjectName: project, WorkflowName: "probe", SourceImageRef: "localhost/ovek-h02-workflow:test"})
				if err != nil {
					t.Fatal(err)
				}
				logs, err := os.ReadFile(result.LogPath)
				if err != nil || !strings.Contains(string(logs), "no-database workflow passed") {
					t.Fatalf("workflow logs missing: %v", err)
				}
				if queryCount(t, db, "SELECT COUNT(*) FROM project_pocketbase_credentials WHERE project_name='h02-no-db'") != 0 {
					t.Fatal("created credentials")
				}
			} else {
				// The canonical capsule's signup form must still write successfully through PocketBase.
				action := "/signup"
				html := string(body)
				if i := strings.Index(html, "action=\""); i >= 0 {
					action = strings.SplitN(html[i+8:], "\"", 2)[0]
				}
				client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
				response, err := client.PostForm(target.URL+action, url.Values{"email": {"h02-acceptance@example.invalid"}})
				if err != nil {
					t.Fatal(err)
				}
				io.Copy(io.Discard, response.Body)
				response.Body.Close()
				if (response.StatusCode != 302 && response.StatusCode != 303) || response.Header.Get("Location") != "/success" {
					t.Fatalf("signup status%d location%q", response.StatusCode, response.Header.Get("Location"))
				}
			}
			lifecycle := newManagedProjectRuntimeService(db, runtime)
			for _, operation := range []func(context.Context, string) (projectRuntimeView, error){lifecycle.StopRuntime, lifecycle.StartRuntime, lifecycle.RestartRuntime} {
				if _, err := operation(ctx, project); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "none" {
				if err := resumeRunningProjects(ctx, db, runtime, defaultPocketBaseImage, svc.projectsHostDataDir); err != nil {
					t.Fatal(err)
				}
			}
			if err := cleaner.RemoveRuntime(ctx, project, projectRuntimeRemovalOptions{}); err != nil {
				t.Fatal(err)
			}
			_, found, err := runtime.GetProjectPocketBaseRuntime(ctx, project)
			if err != nil {
				t.Fatal(err)
			}
			if found != (mode == "pocketbase") {
				t.Fatal("ordinary app removal changed database")
			}
			if mode == "pocketbase" {
				if _, err := svc.Set(ctx, project, brainapi.SetProjectSettingsRequest{DatabaseMode: "none"}, "acceptance"); !errors.Is(err, errProjectSettingsConflict) {
					t.Fatalf("database not protected: %v", err)
				}
			}
		})
	}
}
