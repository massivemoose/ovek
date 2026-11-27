package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/massivemoose/ovek/internal/brainapi"
)

const defaultWorkflowRunTimeout = 10 * time.Minute

const workflowCleanupTimeout = 55 * time.Second

var errWorkflowCleanupUnconfirmed = errors.New("workflow container cleanup unconfirmed")

type managedWorkflowProcessor struct {
	db                  *sql.DB
	runtime             workflowExecutionRuntime
	dataDir             string
	hostDataDir         string
	projectsHostDataDir string
	pocketBaseImage     string
	configStore         projectConfigStore
	timeout             time.Duration
}

type workflowExecutionRuntime interface {
	EnsureProjectNetwork(ctx context.Context, projectName string) (projectNetwork, error)
	EnsureProjectPocketBase(ctx context.Context, projectName string, image string, projectsHostDataDir string) (string, error)
	WaitForProjectPocketBaseReady(ctx context.Context, projectName string) error
	CreateWorkflowContainer(ctx context.Context, run workflowRun, imageRef string, env []string, payloadHostPath string) (string, error)
	StartWorkflowContainer(ctx context.Context, containerID string) error
	WaitWorkflowContainer(ctx context.Context, containerID string) (int, error)
	StreamWorkflowContainerLogs(ctx context.Context, containerID string) (io.ReadCloser, error)
	StopWorkflowContainer(ctx context.Context, containerID string) error
	RemoveWorkflowContainer(ctx context.Context, containerID string) error
}

func newManagedWorkflowProcessor(db *sql.DB, runtime workflowExecutionRuntime, dataDir string, projectsHostDataDir string, pocketBaseImage string, configStore projectConfigStore, timeoutOverrides ...time.Duration) managedWorkflowProcessor {
	timeout := defaultWorkflowRunTimeout
	if len(timeoutOverrides) > 0 && timeoutOverrides[0] > 0 {
		timeout = timeoutOverrides[0]
	}
	return managedWorkflowProcessor{
		db:                  db,
		runtime:             runtime,
		dataDir:             dataDir,
		hostDataDir:         dataDir,
		projectsHostDataDir: projectsHostDataDir,
		pocketBaseImage:     pocketBaseImage,
		configStore:         configStore,
		timeout:             timeout,
	}
}

func (processor managedWorkflowProcessor) Process(ctx context.Context, run workflowRun) (result workflowRunResult, err error) {
	result = workflowRunResult{
		LogPath: workflowLogPath(processor.dataDir, run.ID),
	}
	if processor.timeout <= 0 {
		processor.timeout = defaultWorkflowRunTimeout
	}
	timeout := processor.timeout
	if run.Timeout != "" {
		timeout, err = parseWorkflowTimeout(run.Timeout)
		if err != nil {
			return result, err
		}
	}
	if processor.db != nil {
		exists, err := projectExists(processor.db, run.ProjectName)
		if err != nil {
			return workflowRunResult{}, fmt.Errorf("check project exists: %w", err)
		}
		if !exists {
			return result, fmt.Errorf("project %q not found", run.ProjectName)
		}
	}

	logFile, err := createManagedJobLogFile(result.LogPath)
	if err != nil {
		return workflowRunResult{}, fmt.Errorf("create workflow log file: %w", err)
	}
	defer logFile.Close()

	if _, err := processor.runtime.EnsureProjectNetwork(ctx, run.ProjectName); err != nil {
		return result, fmt.Errorf("ensure project network: %w", err)
	}
	settings, err := loadProjectSettings(ctx, processor.db, run.ProjectName)
	if err != nil {
		return result, err
	}
	run.DatabaseMode = settings.DatabaseMode
	if run.DatabaseMode != brainapi.DatabaseModeNone {
		if _, err := processor.runtime.EnsureProjectPocketBase(ctx, run.ProjectName, processor.pocketBaseImage, processor.projectsHostDataDir); err != nil {
			return result, fmt.Errorf("ensure PocketBase: %w", err)
		}
		if err := processor.runtime.WaitForProjectPocketBaseReady(ctx, run.ProjectName); err != nil {
			return result, fmt.Errorf("wait for PocketBase readiness: %w", err)
		}

	}
	runtimeConfig, err := processor.configStore.ResolveRuntimeConfig(ctx, run.ProjectName, run.ConfigRevisionID)
	if err != nil {
		return result, fmt.Errorf("resolve project config: %w", err)
	}
	logWriter := runtimeConfig.SecretScrubber.Writer(logFile)
	defer func() {
		if flushErr := logWriter.Flush(); flushErr != nil {
			err = errors.Join(err, fmt.Errorf("flush workflow log: %w", flushErr))
		}
	}()

	payloadHostPath, err := writeWorkflowPayloadFile(processor.dataDir, run)
	if err != nil {
		return result, err
	}

	imageRef := run.RuntimeImageID
	if imageRef == "" {
		imageRef = run.SourceImageRef
	}
	if processor.hostDataDir != "" {
		payloadHostPath = workflowPayloadPath(processor.hostDataDir, run.ID)
	}
	containerID, err := processor.runtime.CreateWorkflowContainer(ctx, run, imageRef, workflowExecutionEnv(runtimeConfig.Env, time.Now().Add(timeout)), payloadHostPath)
	if err != nil {
		return result, fmt.Errorf("create workflow container: %w", err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), workflowCleanupTimeout)
		defer cancel()
		if err != nil {
			_ = processor.runtime.StopWorkflowContainer(cleanupCtx, containerID)
		}
		if cleanupErr := processor.runtime.RemoveWorkflowContainer(cleanupCtx, containerID); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("%w: %v", errWorkflowCleanupUnconfirmed, cleanupErr))
		}
	}()

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	defer func() {
		if runCtx.Err() == context.DeadlineExceeded && !errors.Is(err, errWorkflowRunTimedOut) {
			err = errors.Join(err, fmt.Errorf("%w after %s", errWorkflowRunTimedOut, timeout))
		}
	}()
	if err := processor.runtime.StartWorkflowContainer(runCtx, containerID); err != nil {
		return result, fmt.Errorf("start workflow container: %w", err)
	}

	logs, err := processor.runtime.StreamWorkflowContainerLogs(runCtx, containerID)
	if err != nil {
		return result, fmt.Errorf("stream workflow container logs: %w", err)
	}
	logCopyDone := make(chan error, 1)
	stopLogs := context.AfterFunc(runCtx, func() { _ = logs.Close() })
	defer stopLogs()
	go func() {
		defer logs.Close()
		_, copyErr := io.Copy(logWriter, logs)
		logCopyDone <- copyErr
	}()

	exitCode, err := processor.runtime.WaitWorkflowContainer(runCtx, containerID)
	if err == nil {
		result.ExitCode = &exitCode
	}
	if errors.Is(err, context.DeadlineExceeded) {
		_ = logs.Close()
		<-logCopyDone
		return result, fmt.Errorf("%w after %s", errWorkflowRunTimedOut, timeout)
	}
	if err != nil {
		_ = logs.Close()
	}
	logCopyErr := <-logCopyDone
	if err != nil {
		return result, fmt.Errorf("wait for workflow container: %w", err)
	}
	if logCopyErr != nil {
		return result, fmt.Errorf("copy workflow container logs: %w", logCopyErr)
	}
	if exitCode != 0 {
		return result, fmt.Errorf("workflow container exited with code %d", exitCode)
	}

	return result, nil
}

func writeWorkflowPayloadFile(dataDir string, run workflowRun) (path string, err error) {
	if run.ID == "" || len(run.ID) > 128 {
		return "", errors.New("invalid workflow run ID")
	}
	for _, r := range run.ID {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return "", errors.New("invalid workflow run ID")
		}
	}
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err := root.Mkdir(workflowPayloadsDirName, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err := root.Lstat(workflowPayloadsDirName)
	if err != nil {
		return "", err
	}
	if !trustedProjectDirectory(info) {
		return "", errors.New("workflow payload directory must be owned by Brain and cannot be a symlink")
	}
	directory, err := root.Open(workflowPayloadsDirName)
	if err != nil {
		return "", err
	}
	if err := directory.Chmod(0700); err != nil {
		directory.Close()
		return "", err
	}
	directory.Close()
	relative := filepath.Join(workflowPayloadsDirName, run.ID+".json")
	file, err := root.OpenFile(relative, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", fmt.Errorf("create private workflow payload: %w", err)
	}
	defer func() {
		file.Close()
		if err != nil {
			_ = root.Remove(relative)
		}
	}()
	if _, err = file.Write(normalizeWorkflowRunPayload(run.Payload)); err != nil {
		return "", err
	}
	if os.Geteuid() == 0 {
		if err = file.Chown(0, projectDataGID); err != nil {
			return "", err
		}
	}
	if err = file.Chmod(0440); err != nil {
		return "", err
	}
	if err = file.Close(); err != nil {
		return "", err
	}
	return workflowPayloadPath(dataDir, run.ID), nil
}

// Calculate before container creation so provisioning/start latency can only shorten the app budget.
func workflowExecutionEnv(env []string, deadline time.Time) []string {
	result := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if key, _, _ := strings.Cut(entry, "="); key != "OVEK_WORKFLOW_RUN_DEADLINE" {
			result = append(result, entry)
		}
	}
	return append(result, "OVEK_WORKFLOW_RUN_DEADLINE="+deadline.UTC().Format(time.RFC3339Nano))
}
