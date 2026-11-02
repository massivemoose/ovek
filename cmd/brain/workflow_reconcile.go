package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const workflowRecoveryTimeout = 30 * time.Second

type workflowContainerRuntime struct {
	ID      string
	Labels  map[string]string
	Running bool
}

type workflowRecoveryRuntime interface {
	ListWorkflowContainers(context.Context) ([]workflowContainerRuntime, error)
	StopWorkflowContainer(context.Context, string) error
	RemoveWorkflowContainer(context.Context, string) error
}

func reconcileWorkflowContainers(ctx context.Context, db *sql.DB, runtime workflowRecoveryRuntime) error {
	// Cleanup must still work when the startup caller has already been canceled.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), workflowRecoveryTimeout)
	defer cancel()
	containers, err := runtime.ListWorkflowContainers(cleanupCtx)
	if err != nil {
		return fmt.Errorf("enumerate workflow containers before dispatch: %w", err)
	}
	var queuedWithContainer []string
	for _, container := range containers {
		labels := container.Labels
		project, workflow, runID := labels[projectLabelKey], labels[workflowLabelKey], labels[workflowRunLabelKey]
		if container.ID == "" || labels[managedLabelKey] != managedLabelValue || labels[roleLabelKey] != resourceRoleWorkflow || !isValidProjectName(project) || !isValidWorkflowName(workflow) || strings.TrimSpace(runID) == "" || len(runID) > 128 {
			return errors.New("cannot verify ownership of a workflow container; dispatch blocked")
		}
		run, err := getWorkflowRunByID(cleanupCtx, db, runID)
		if errors.Is(err, sql.ErrNoRows) {
			continue // Fully labeled orphan: remove it without inventing a run record.
		}
		if err != nil {
			return fmt.Errorf("correlate workflow container with run: %w", err)
		}
		if run.ProjectName != project || run.WorkflowName != workflow {
			return errors.New("workflow container ownership disagrees with its run; dispatch blocked")
		}
		if run.Status == workflowRunStatusQueued {
			queuedWithContainer = append(queuedWithContainer, runID)
		}
	}
	// A queued row with a container may already have external effects. Make it
	// recoverable before removal so a crash cannot turn it back into runnable work.
	for _, runID := range queuedWithContainer {
		if _, err := db.ExecContext(cleanupCtx, `UPDATE workflow_runs SET status = ? WHERE id = ? AND status = ?`, workflowRunStatusPreparing, runID, workflowRunStatusQueued); err != nil {
			return fmt.Errorf("quarantine interrupted queued workflow: %w", err)
		}
	}
	for _, container := range containers {
		if container.Running {
			if err := runtime.StopWorkflowContainer(cleanupCtx, container.ID); err != nil {
				return fmt.Errorf("stop interrupted workflow container: %w", err)
			}
		}
		if err := runtime.RemoveWorkflowContainer(cleanupCtx, container.ID); err != nil {
			return fmt.Errorf("remove interrupted workflow container: %w", err)
		}
	}
	return recoverInterruptedWorkflowRuns(cleanupCtx, db)
}
