package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/massivemoose/ovek/internal/brainapi"
)

type projectProvisioner interface {
	EnsureProjectPocketBase(ctx context.Context, projectName string, image string, projectsHostDataDir string) (string, error)
	EnsureProjectApp(ctx context.Context, job job, imageRef string, env []string) (string, error)
	WaitForProjectAppReady(ctx context.Context, job job) error
	RemoveProjectApp(ctx context.Context, deployment deploymentRecord) error
}

type managedDeploymentProcessor struct {
	db                  *sql.DB
	builder             deploymentProcessor
	provisioner         projectProvisioner
	projectsHostDataDir string
	pocketBaseImage     string
	configStore         projectConfigStore
	appBrainURL         string
}

func newManagedDeploymentProcessor(db *sql.DB, builder deploymentProcessor, provisioner projectProvisioner, projectsHostDataDir string, pocketBaseImage string, stores ...projectConfigStore) managedDeploymentProcessor {
	var configStore projectConfigStore
	if len(stores) > 0 {
		configStore = stores[0]
	}

	return managedDeploymentProcessor{
		db:                  db,
		builder:             builder,
		provisioner:         provisioner,
		projectsHostDataDir: projectsHostDataDir,
		pocketBaseImage:     pocketBaseImage,
		configStore:         configStore,
		appBrainURL:         defaultAppBrainURL,
	}
}

func (processor managedDeploymentProcessor) Process(ctx context.Context, job job) (result deploymentResult, err error) {
	if err := updateJobPhase(processor.db, job.ID, sourcePreparationPhase(job)); err != nil {
		return result, err
	}
	result, err = processor.builder.Process(ctx, job)
	if err != nil {
		return result, err
	}

	runtimeConfig, err := processor.configStore.ResolveRuntimeConfig(ctx, job.ProjectName, job.ConfigRevisionID)
	if err != nil {
		return result, fmt.Errorf("load project config: %w", err)
	}
	result.LogScrubber = runtimeConfig.SecretScrubber

	appendJobLogLine(result.LogPath, sourceReadyLogLine(job), result.LogScrubber)
	defer func() {
		if err != nil {
			appendJobLogError(result.LogPath, err.Error(), result.LogScrubber)
		}
	}()

	settings, err := loadProjectSettings(ctx, processor.db, job.ProjectName)
	if err != nil {
		return result, err
	}
	job.DatabaseMode = settings.DatabaseMode
	if job.DatabaseMode != brainapi.DatabaseModeNone {
		if err := updateJobPhase(processor.db, job.ID, jobPhaseProvisioningPB); err != nil {
			return result, err
		}
		appendJobLogLine(result.LogPath, "lifecycle: provisioning PocketBase", result.LogScrubber)
		if _, err := processor.provisioner.EnsureProjectPocketBase(ctx, job.ProjectName, processor.pocketBaseImage, processor.projectsHostDataDir); err != nil {
			return result, fmt.Errorf("ensure PocketBase: %w", err)
		}
	}
	if err := updateJobPhase(processor.db, job.ID, jobPhaseStartingApp); err != nil {
		return result, err
	}
	appendJobLogLine(result.LogPath, "lifecycle: starting app container", result.LogScrubber)
	if _, err := processor.provisioner.EnsureProjectApp(ctx, job, result.ImageRef, processor.appRuntimeEnv(runtimeConfig.Env)); err != nil {
		return result, processor.cleanupFailedApp(ctx, job, fmt.Errorf("ensure app container: %w", err))
	}
	if err := updateJobPhase(processor.db, job.ID, jobPhaseWaitingForReadiness); err != nil {
		return result, processor.cleanupFailedApp(ctx, job, err)
	}
	appendJobLogLine(result.LogPath, "lifecycle: waiting for app readiness", result.LogScrubber)
	if err := processor.provisioner.WaitForProjectAppReady(ctx, job); err != nil {
		return result, processor.cleanupFailedApp(ctx, job, fmt.Errorf("wait for app readiness: %w", err))
	}
	appendJobLogLine(result.LogPath, "lifecycle: app ready", result.LogScrubber)

	result.AppContainerName = appContainerName(job.ProjectName, job.ID)
	result.NetworkName = projectNetworkName(job.ProjectName)
	if job.DatabaseMode != brainapi.DatabaseModeNone {
		result.PocketBaseContainerName = pocketBaseContainerName(job.ProjectName)
	}

	if err := updateJobPhase(processor.db, job.ID, jobPhasePromoting); err != nil {
		return result, processor.cleanupFailedApp(ctx, job, err)
	}
	appendJobLogLine(result.LogPath, "lifecycle: checking current deployment", result.LogScrubber)
	currentDeployment, found, err := getProjectCurrentDeployment(processor.db, job.ProjectName)
	if err != nil {
		return result, processor.cleanupFailedApp(ctx, job, fmt.Errorf("load current deployment: %w", err))
	}
	if !found || currentDeployment.ID == job.ID {
		appendJobLogLine(result.LogPath, "lifecycle: runtime promotion prepared", result.LogScrubber)
		return result, nil
	}

	result.SupersededDeploymentID = currentDeployment.ID
	appendJobLogLine(result.LogPath, "lifecycle: runtime promotion prepared", result.LogScrubber)
	return result, nil
}

func (processor managedDeploymentProcessor) appRuntimeEnv(projectEnv []string) []string {
	appBrainURL := strings.TrimSpace(processor.appBrainURL)
	if appBrainURL == "" {
		appBrainURL = defaultAppBrainURL
	}
	env := []string{"OVEK_BRAIN_URL=" + appBrainURL}
	env = append(env, projectEnv...)
	return env
}

func sourcePreparationPhase(job job) string {
	if job.SourceType == jobSourceTypeImage {
		return jobPhasePreparingImage
	}

	return jobPhaseBuildingImage
}

func sourceReadyLogLine(job job) string {
	if job.SourceType == jobSourceTypeImage {
		return "lifecycle: image ready"
	}

	return "lifecycle: build succeeded"
}

func (processor managedDeploymentProcessor) cleanupFailedApp(ctx context.Context, job job, cause error) error {
	// Cancellation must not leave an unpromoted app repeatedly restarting.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := processor.provisioner.RemoveProjectApp(cleanupCtx, deploymentRecord{ID: job.ID, ProjectName: job.ProjectName, AppContainerName: appContainerName(job.ProjectName, job.ID)}); err != nil {
		return errors.Join(cause, fmt.Errorf("remove failed candidate app: %w", err))
	}
	return cause
}

// Called by the worker only after the current-deployment transaction commits.
func (processor managedDeploymentProcessor) FinalizeDeployment(ctx context.Context, current job, result deploymentResult) error {
	if result.SupersededDeploymentID == "" || result.SupersededDeploymentID == current.ID {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	previous := deploymentRecord{ID: result.SupersededDeploymentID, ProjectName: current.ProjectName}
	if err := processor.db.QueryRowContext(cleanupCtx, `SELECT app_container_name FROM deployments WHERE project_name=? AND id=?`, previous.ProjectName, previous.ID).Scan(&previous.AppContainerName); err != nil {
		return err
	}
	if previous.AppContainerName == result.AppContainerName {
		return nil
	}
	appendJobLogLine(result.LogPath, "lifecycle: removing superseded app "+previous.ID, result.LogScrubber)
	return processor.provisioner.RemoveProjectApp(cleanupCtx, previous)
}
func (processor managedDeploymentProcessor) RollbackDeployment(ctx context.Context, current job) error {
	return processor.cleanupFailedApp(ctx, current, nil)
}
