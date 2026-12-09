package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	mobyterm "github.com/moby/term"
)

const listenAddr = ":8081"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runBrainCommand(ctx, os.Args[1:]); err != nil {
		log.Printf("brain failed: %v", err)
		os.Exit(1)
	}
}

func runBrainCommand(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return runBrain(ctx)
	}
	if len(args) != 1 || args[0] != "reset-owner-password" {
		return errors.New("usage: brain [reset-owner-password]")
	}
	if os.Geteuid() != 0 {
		return errors.New("owner password reset requires root")
	}
	if mobyterm.IsTerminal(os.Stdin.Fd()) {
		return errors.New("pipe the new owner password to stdin without a terminal")
	}
	if err := resetOwnerPassword(ctx, defaultDataDir, os.Stdin); err != nil {
		return err
	}
	fmt.Println("Owner password reset.")
	return nil
}

func runBrain(ctx context.Context) (resultErr error) {
	cfg, err := loadConfig()
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	db, err := openBrainDB(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("failed to open brain database: %w", err)
	}
	resourcesSafe := true
	defer func() {
		if !resourcesSafe {
			return
		}
		if err := db.Close(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close brain database: %w", err))
		}
	}()

	recovery, err := requireRecovery(ctx, db, cfg.RecoveryMode)
	if err != nil {
		return fmt.Errorf("read recovery state: %w", err)
	}
	if recovery {
		return serveRecovery(ctx, cfg, db)
	}

	secretCipher, err := loadSecretCipher(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("failed to load secret key: %v", err)
	}
	projectConfigStore := newProjectConfigStore(db, secretCipher)
	projectPocketBaseStore := newProjectPocketBaseStore(db, secretCipher)
	registryCredentialStore := newRegistryCredentialStore(db, secretCipher)

	runtime, err := newRuntimeFromConfig(cfg, registryCredentialStore)
	if err != nil {
		return fmt.Errorf("failed to create runtime: %v", err)
	}
	defer func() {
		if resourcesSafe {
			if closer, ok := runtime.(interface{ Close() error }); ok {
				if err := closer.Close(); err != nil {
					resultErr = errors.Join(resultErr, err)
				}
			}
		}
	}()
	ingress := newTraefikFileIngress(db, runtime, cfg.TraefikDynamicConfigDir, cfg)
	if err := ingress.RemoveBrainRoute(); err != nil {
		return fmt.Errorf("failed to remove legacy public Brain route: %v", err)
	}
	if err := newStartupDeploymentReconciler(db, runtime).Reconcile(ctx); err != nil {
		return fmt.Errorf("failed to reconcile startup deployment state: %v", err)
	}
	if err := resumeRunningProjects(ctx, db, runtime, cfg.PocketBaseImage, cfg.ProjectsHostDataDir); err != nil {
		log.Printf("warning: project startup restoration incomplete: %v", err)
	}
	if err := reconcileAllProjectStatuses(db); err != nil {
		return fmt.Errorf("failed to reconcile startup project status state: %v", err)
	}
	if err := ingress.SyncAll(ctx); err != nil {
		log.Printf("warning: failed to fully reconcile startup ingress state: %v", err)
	}
	processor := newManagedDeploymentProcessor(
		db,
		sourceDispatchProcessor{
			repo: newBuildProcessor(
				cfg.DataDir,
				cfg.BuildKitHost,
				cfg.BuildRegistryPublishHost,
				cfg.RuntimeRegistryHost,
				cfg.RailpackFrontendImage,
				cfg.RegistryInsecure,
				systemCommandRunner{},
				projectConfigStore,
			),
			image: newImageProcessor(cfg.DataDir, projectConfigStore),
		},
		runtime,
		cfg.ProjectsHostDataDir,
		cfg.PocketBaseImage,
		projectConfigStore,
	)
	processor.appBrainURL = cfg.AppBrainURL
	artifactCleaner := newRegistryArtifactCleaner(
		cfg.RuntimeRegistryHost,
		cfg.RegistryAPIBaseURL,
		nil,
	)
	cleaner := newManagedProjectCleaner(db, runtime, cfg.DataDir, artifactCleaner)
	cleaner.ingress = ingress
	cleaner.projectsHostDataDir = cfg.ProjectsHostDataDir
	projectRuntimeService := newManagedProjectRuntimeService(db, runtime, ingress)
	projectPocketBaseService := newManagedProjectPocketBaseService(db, runtime, cfg.ProjectsHostDataDir, cfg.PocketBaseImage, projectPocketBaseStore, projectConfigStore)
	jobManager := newJobManager(db, processor, artifactCleaner)
	jobManager.ingress = ingress
	claimsContext, cancelClaims := context.WithCancel(ctx)
	executionContext, cancelExecution := context.WithCancel(context.Background())
	httpContext, cancelHTTP := context.WithCancel(context.Background())
	defer cancelClaims()
	defer cancelExecution()
	defer cancelHTTP()
	jobManager.executionContext = executionContext
	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen for Brain: %w", err)
	}
	defer listener.Close()
	var jobsStarted, workflowsStarted bool
	var workflowScheduler *workflowScheduler

	workflowProcessor := newManagedWorkflowProcessor(db, runtime, cfg.DataDir, cfg.ProjectsHostDataDir, cfg.PocketBaseImage, projectConfigStore, cfg.WorkflowRunTimeout)
	workflowProcessor.hostDataDir = cfg.HostDataDir
	workflowManager := newWorkflowManager(db, workflowProcessor)
	defer func() {
		cancelClaims()
		cancelExecution()
		cancelHTTP()
		if errors.Is(resultErr, errBrainShutdownIncomplete) {
			resourcesSafe = false
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(), brainForcedCleanupTimeout)
		defer cancel()
		if workflowScheduler != nil {
			select {
			case <-workflowScheduler.Stop().Done():
			case <-cleanupCtx.Done():
				resourcesSafe = false
				resultErr = errors.Join(resultErr, errBrainShutdownIncomplete)
				return
			}
		}
		if workflowsStarted {
			if err := workflowManager.Wait(cleanupCtx); err != nil {
				if errors.Is(err, context.DeadlineExceeded) {
					resourcesSafe = false
					resultErr = errors.Join(resultErr, errBrainShutdownIncomplete)
				} else {
					resultErr = errors.Join(resultErr, err)
				}
			}
		}
		if jobsStarted {
			if err := jobManager.Wait(cleanupCtx); err != nil {
				if errors.Is(err, context.DeadlineExceeded) {
					resourcesSafe = false
					resultErr = errors.Join(resultErr, errBrainShutdownIncomplete)
				} else {
					resultErr = errors.Join(resultErr, err)
				}
			}
		}
	}()
	workflowManager.executionContext = executionContext
	if err := workflowManager.Start(claimsContext, runtime); err != nil {
		return fmt.Errorf("failed to start workflow manager: %w", err)
	}
	workflowsStarted = true
	if err := jobManager.Start(claimsContext); err != nil {
		return fmt.Errorf("failed to start job manager: %w", err)
	}
	jobsStarted = true
	workflowScheduler = newWorkflowScheduler(db, workflowManager, cfg.WorkflowRunTimeout)
	if err := workflowScheduler.Start(claimsContext); err != nil {
		return fmt.Errorf("failed to start workflow scheduler: %w", err)
	}

	server := newBrainHTTPServer(newHandlerWithRegistryStore(
		cfg,
		db,
		jobManager,
		cleaner,
		projectRuntimeService,
		projectPocketBaseService,
		runtime,
		workflowManager,
		workflowScheduler,
		registryCredentialStore,
		projectConfigStore,
	))

	log.Printf("brain listening on %s", listenAddr)

	server.BaseContext = func(net.Listener) context.Context { return httpContext }
	resultErr = (brainLifecycle{server: server, listener: listener, jobs: jobManager, workflows: workflowManager, scheduler: workflowScheduler, cancelClaims: cancelClaims, cancelExecution: cancelExecution, cancelHTTP: cancelHTTP, drainTimeout: brainDrainTimeout, cleanupTimeout: brainForcedCleanupTimeout}).serve(ctx)
	if errors.Is(resultErr, errBrainShutdownIncomplete) {
		resourcesSafe = false
	}
	return resultErr
}

func newHandler(cfg config, db *sql.DB, enqueuer deploymentEnqueuer, cleaner projectCleanupService, projectRuntimeService projectRuntimeService, projectPocketBaseService managedProjectPocketBaseService, configStores ...projectConfigStore) http.Handler {
	return newHandlerWithRegistryStore(cfg, db, enqueuer, cleaner, projectRuntimeService, projectPocketBaseService, passthroughWorkflowImageResolver{}, nil, nil, registryCredentialStore{}, configStores...)
}

func newHandlerWithRegistryStore(cfg config, db *sql.DB, enqueuer deploymentEnqueuer, cleaner projectCleanupService, projectRuntimeService projectRuntimeService, projectPocketBaseService managedProjectPocketBaseService, workflowImages workflowImageResolver, workflowRuns workflowRunEnqueuer, workflowSchedules workflowScheduleController, registryStore registryCredentialStore, configStores ...projectConfigStore) http.Handler {
	var projectConfigStore projectConfigStore
	if len(configStores) > 0 {
		projectConfigStore = configStores[0]
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	apiMux := http.NewServeMux()
	apiMux.HandleFunc("GET /v1/ping", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("pong"))
	})
	apiMux.HandleFunc("POST /v1/auth/reauth", handleReauth(db))
	apiMux.HandleFunc("GET /v1/auth/api-keys", handleListAPIKeys(db))
	apiMux.HandleFunc("POST /v1/auth/api-keys", requireCriticalReauth(cfg, db, "auth.api_key_create.authorized", handleCreateAPIKey(db)))
	apiMux.HandleFunc("DELETE /v1/auth/api-keys/{keyID}", requireCriticalReauth(cfg, db, "auth.api_key_revoke.authorized", handleRevokeAPIKey(db)))
	apiMux.HandleFunc("POST /v1/auth/password", requireCriticalReauth(cfg, db, "auth.password_change.authorized", handleChangePassword(db)))
	settingsService := projectSettingsService{db: db, runtime: projectPocketBaseService.runtime, projectsHostDataDir: cfg.ProjectsHostDataDir}
	apiMux.HandleFunc("GET /v1/projects/{projectName}/tokens", handleProjectTokens(db))
	apiMux.HandleFunc("POST /v1/projects/{projectName}/tokens", requireCriticalReauth(cfg, db, "project.token_create.authorized", handleProjectTokens(db)))
	apiMux.HandleFunc("DELETE /v1/projects/{projectName}/tokens/{tokenID}", requireCriticalReauth(cfg, db, "project.token_revoke.authorized", handleProjectTokens(db)))
	apiMux.HandleFunc("GET /v1/projects/{projectName}/settings", handleProjectSettings(settingsService))
	apiMux.HandleFunc("PUT /v1/projects/{projectName}/settings", requireCriticalReauth(cfg, db, "project_settings.authorized", handleProjectSettings(settingsService)))
	apiMux.HandleFunc("GET /v1/projects", handleListProjects(db))
	apiMux.HandleFunc("GET /v1/projects/{projectName}", handleGetProject(db))
	apiMux.HandleFunc("GET /v1/projects/{projectName}/deployments", handleListProjectDeployments(db))
	apiMux.HandleFunc("GET /v1/projects/{projectName}/deployments/{deploymentID}", handleGetProjectDeployment(db))
	apiMux.HandleFunc("GET /v1/projects/{projectName}/jobs", handleListProjectJobs(db))
	apiMux.HandleFunc("GET /v1/projects/{projectName}/workflows", handleListWorkflowDefinitions(db))
	apiMux.HandleFunc("PUT /v1/projects/{projectName}/workflows/{workflowName}", requireCriticalReauth(cfg, db, "workflow.set.authorized", handleUpsertWorkflowDefinition(db, workflowImages, workflowSchedules)))
	apiMux.HandleFunc("GET /v1/projects/{projectName}/workflows/{workflowName}", handleGetWorkflowDefinition(db))
	apiMux.HandleFunc("DELETE /v1/projects/{projectName}/workflows/{workflowName}", requireCriticalReauth(cfg, db, "workflow.delete.authorized", handleDeleteWorkflowDefinition(db, workflowSchedules)))
	apiMux.HandleFunc("GET /v1/projects/{projectName}/workflows/{workflowName}/tokens", handleListWorkflowTriggerTokens(db))
	apiMux.HandleFunc("POST /v1/projects/{projectName}/workflows/{workflowName}/tokens", requireCriticalReauth(cfg, db, "workflow.trigger_token_create.authorized", handleCreateWorkflowTriggerToken(db)))
	apiMux.HandleFunc("DELETE /v1/projects/{projectName}/workflows/{workflowName}/tokens/{tokenID}", requireCriticalReauth(cfg, db, "workflow.trigger_token_revoke.authorized", handleRevokeWorkflowTriggerToken(db)))
	apiMux.HandleFunc("GET /v1/projects/{projectName}/workflow-runs", handleListWorkflowRuns(db))
	apiMux.HandleFunc("GET /v1/projects/{projectName}/workflow-runs/{runID}", handleGetWorkflowRun(db))
	apiMux.HandleFunc("GET /v1/projects/{projectName}/workflow-runs/{runID}/logs", handleGetWorkflowRunLogs(db, cfg.DataDir))
	apiMux.HandleFunc("GET /v1/projects/{projectName}/workflow-runs/{runID}/logs/stream", handleGetWorkflowRunLogsStream(db, cfg.DataDir))
	apiMux.HandleFunc("GET /v1/projects/{projectName}/runtime", handleGetProjectRuntime(projectRuntimeService))
	apiMux.HandleFunc("POST /v1/projects/{projectName}/runtime/start", requireCriticalReauth(cfg, db, "runtime_start.authorized", handleStartProjectRuntime(projectRuntimeService)))
	apiMux.HandleFunc("POST /v1/projects/{projectName}/runtime/stop", requireCriticalReauth(cfg, db, "runtime_stop.authorized", handleStopProjectRuntime(projectRuntimeService)))
	apiMux.HandleFunc("POST /v1/projects/{projectName}/runtime/restart", requireCriticalReauth(cfg, db, "runtime_restart.authorized", handleRestartProjectRuntime(projectRuntimeService)))
	apiMux.HandleFunc("GET /v1/projects/{projectName}/runtime/logs", handleGetProjectRuntimeLogs(projectRuntimeService))
	apiMux.HandleFunc("GET /v1/projects/{projectName}/runtime/logs/stream", handleGetProjectRuntimeLogsStream(projectRuntimeService))
	apiMux.HandleFunc("GET /v1/projects/{projectName}/pocketbase", handleGetProjectPocketBase(projectPocketBaseService))
	apiMux.HandleFunc("POST /v1/projects/{projectName}/pocketbase/init", requireCriticalReauth(cfg, db, "project_pocketbase.authorized", handleInitProjectPocketBase(projectPocketBaseService)))
	apiMux.HandleFunc("/v1/projects/{projectName}/pocketbase/proxy", handleProxyProjectPocketBase(projectPocketBaseService))
	apiMux.HandleFunc("GET /v1/projects/{projectName}/env", handleListProjectEnvironment(projectConfigStore))
	apiMux.HandleFunc("PUT /v1/projects/{projectName}/env/{name}", requireCriticalReauth(cfg, db, "project_env.authorized", handleSetProjectEnvironment(projectConfigStore)))
	apiMux.HandleFunc("DELETE /v1/projects/{projectName}/env/{name}", requireCriticalReauth(cfg, db, "project_env.authorized", handleDeleteProjectEnvironment(projectConfigStore)))
	if registryStore.db != nil {
		apiMux.HandleFunc("GET /v1/registry/credentials", handleListRegistryCredentials(registryStore))
		apiMux.HandleFunc("PUT /v1/registry/credentials/{host}", requireCriticalReauth(cfg, db, "registry_credential.authorized", handleUpsertRegistryCredential(registryStore)))
		apiMux.HandleFunc("DELETE /v1/registry/credentials/{host}", requireCriticalReauth(cfg, db, "registry_credential.authorized", handleDeleteRegistryCredential(registryStore)))
	}
	apiMux.HandleFunc("POST /v1/projects/{projectName}/deployments", requireCriticalReauth(cfg, db, "deploy.authorized", handleCreateDeployment(db, enqueuer)))
	apiMux.HandleFunc("POST /v1/projects/{projectName}/runs", requireCriticalReauth(cfg, db, "run.authorized", handleCreateRun(db, enqueuer)))
	apiMux.HandleFunc("GET /v1/jobs/{jobID}", handleGetJob(db))
	apiMux.HandleFunc("GET /v1/jobs/{jobID}/logs", handleGetJobLogs(db, cfg.DataDir))
	apiMux.HandleFunc("GET /v1/jobs/{jobID}/logs/stream", handleGetJobLogsStream(db, cfg.DataDir))
	apiMux.HandleFunc("DELETE /v1/projects/{projectName}/runtime", requireCriticalReauth(cfg, db, "runtime_delete.authorized", handleDeleteProjectRuntime(cleaner)))
	apiMux.HandleFunc("DELETE /v1/projects/{projectName}/runtime/app", requireCriticalReauth(cfg, db, "runtime_remove.authorized", handleDeleteProjectAppRuntime(cleaner)))

	mux.HandleFunc("POST /v1/auth/bootstrap", handleBootstrapAuth(cfg, db))
	mux.HandleFunc("POST /v1/projects/{projectName}/workflows/{workflowName}/runs", handleCreateWorkflowRun(cfg, db, workflowRuns))
	for _, pattern := range []string{
		"GET /v1/projects/{projectName}/workflows",
		"GET /v1/projects/{projectName}/workflows/{workflowName}",
		"GET /v1/projects/{projectName}/workflow-runs",
		"GET /v1/projects/{projectName}/workflow-runs/{runID}",
		"GET /v1/projects/{projectName}/workflow-runs/{runID}/logs",
		"GET /v1/projects/{projectName}/workflow-runs/{runID}/logs/stream",
	} {
		mux.Handle(pattern, workflowReadAuth(cfg, db, apiMux))
	}
	mux.Handle("/v1/", authMiddleware(cfg, db, apiMux))

	return withRequestBodyBounds(apiMux, withAuthLimiter(&authLimiter{now: time.Now, auditFailure: func(source string) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = insertAuditLog(ctx, db, auditLogRecord{EventType: "auth.attempt_rejected", DetailsJSON: mustDetailsJSON(map[string]string{"source": source})})
	}}, withPublicAppDomain(cfg, withCredentialHeaderBounds(mux))), requestBodyReadTimeout)
}
