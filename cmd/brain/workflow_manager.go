package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"
)

const interruptedWorkflowRunErrorMessage = "workflow run interrupted by brain restart"

var errWorkflowRunTimedOut = errors.New("workflow run timed out")

type workflowRunResult struct {
	LogPath  string
	ExitCode *int
}

type workflowProcessor interface {
	Process(ctx context.Context, run workflowRun) (workflowRunResult, error)
}

type workflowManager struct {
	runError         error
	executionContext context.Context
	done             chan struct{}
	db               *sql.DB
	processor        workflowProcessor
	wake             chan struct{}
}

func newWorkflowManager(db *sql.DB, processor workflowProcessor) *workflowManager {
	return &workflowManager{
		done:      make(chan struct{}),
		db:        db,
		processor: processor,
		wake:      make(chan struct{}, 1),
	}
}

func (manager *workflowManager) Start(ctx context.Context, runtime workflowRecoveryRuntime) error {
	if err := reconcileWorkflowContainers(ctx, manager.db, runtime); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	go func() { defer close(manager.done); manager.run(ctx) }()
	manager.Enqueue("")
	return nil
}

func (manager *workflowManager) Enqueue(_ string) {
	select {
	case manager.wake <- struct{}{}:
	default:
	}
}

func (manager *workflowManager) run(ctx context.Context) {
	executionCtx := manager.executionContext
	if executionCtx == nil {
		executionCtx = ctx
	}
	// A sweep recovers committed inserts whose caller never sent its wake-up.
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil || manager.runError != nil {
			return
		}
		runID, found, err := claimNextQueuedWorkflowRun(ctx, manager.db)
		if err != nil {
			log.Printf("failed to claim queued workflow run: %v", err)
			// Ignore wake-ups until the next tick so a DB outage cannot spin.
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			continue
		}
		if found {
			manager.processClaimedRun(executionCtx, runID)
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-manager.wake:
		case <-ticker.C:
		}
	}
}

func (manager *workflowManager) processClaimedRun(ctx context.Context, runID string) {
	run, err := getWorkflowRunByID(ctx, manager.db, runID)
	if err != nil {
		finishedAt := time.Now().UTC().Format(time.RFC3339Nano)
		if updateErr := markWorkflowRunFailed(manager.db, runID, finishedAt, "failed to load claimed workflow run", workflowRunResult{}); updateErr != nil {
			log.Printf("failed to mark workflow run %s failed after load error: %v", runID, updateErr)
		}
		return
	}

	result, err := manager.processor.Process(ctx, run)
	finishedAt := time.Now().UTC().Format(time.RFC3339Nano)
	if err != nil {
		if errors.Is(err, errWorkflowCleanupUnconfirmed) {
			manager.runError = err
			log.Printf("workflow run %s cleanup unconfirmed; preserving recoverable state: %v", runID, err)
			return
		}
		if errors.Is(err, errWorkflowRunTimedOut) {
			if updateErr := markWorkflowRunTimedOut(manager.db, runID, finishedAt, err.Error(), result); updateErr != nil {
				log.Printf("failed to mark workflow run %s timed out: %v", runID, updateErr)
			}
			return
		}
		if updateErr := markWorkflowRunFailed(manager.db, runID, finishedAt, err.Error(), result); updateErr != nil {
			log.Printf("failed to mark workflow run %s failed: %v", runID, updateErr)
		}
		return
	}

	if err := markWorkflowRunSucceeded(manager.db, runID, finishedAt, result); err != nil {
		log.Printf("failed to mark workflow run %s succeeded: %v", runID, err)
	}
}

func recoverInterruptedWorkflowRuns(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `UPDATE workflow_runs SET status = ?, finished_at = ?, error_message = ? WHERE status IN (?, ?)`, workflowRunStatusFailed, time.Now().UTC().Format(time.RFC3339Nano), interruptedWorkflowRunErrorMessage, workflowRunStatusPreparing, workflowRunStatusRunning)
	if err != nil {
		return fmt.Errorf("fail interrupted workflow runs: %w", err)
	}
	return nil
}

func claimNextQueuedWorkflowRun(ctx context.Context, db *sql.DB) (string, bool, error) {
	var runID string
	err := db.QueryRowContext(ctx, `UPDATE workflow_runs
        SET status = ?, started_at = ?, error_message = NULL
        WHERE id = (SELECT id FROM workflow_runs WHERE status = ? ORDER BY created_at ASC, id ASC LIMIT 1)
          AND status = ?
        RETURNING id`, workflowRunStatusRunning, time.Now().UTC().Format(time.RFC3339Nano), workflowRunStatusQueued, workflowRunStatusQueued).Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("claim next queued workflow run: %w", err)
	}
	return runID, true, nil
}

func markWorkflowRunSucceeded(db *sql.DB, runID string, finishedAt string, result workflowRunResult) error {
	updateResult, err := db.Exec(
		`UPDATE workflow_runs
		 SET status = ?, finished_at = ?, error_message = NULL, log_path = ?, exit_code = ?
		 WHERE id = ? AND status = ?`,
		workflowRunStatusSucceeded,
		finishedAt,
		nullableString(result.LogPath),
		nullableInt(result.ExitCode),
		runID,
		workflowRunStatusRunning,
	)
	if err != nil {
		return fmt.Errorf("mark workflow run succeeded: %w", err)
	}

	return requireUpdatedRow(updateResult, "mark succeeded workflow run")
}

func markWorkflowRunFailed(db *sql.DB, runID string, finishedAt string, errorMessage string, result workflowRunResult) error {
	return markWorkflowRunTerminal(db, runID, workflowRunStatusFailed, finishedAt, errorMessage, result)
}

func markWorkflowRunTimedOut(db *sql.DB, runID string, finishedAt string, errorMessage string, result workflowRunResult) error {
	return markWorkflowRunTerminal(db, runID, workflowRunStatusTimedOut, finishedAt, errorMessage, result)
}

func markWorkflowRunTerminal(db *sql.DB, runID string, status string, finishedAt string, errorMessage string, result workflowRunResult) error {
	updateResult, err := db.Exec(
		`UPDATE workflow_runs
		 SET status = ?, finished_at = ?, error_message = ?, log_path = ?, exit_code = ?
		 WHERE id = ? AND status IN (?, ?)`,
		status,
		finishedAt,
		boundedDiagnostic(errorMessage, maxDiagnosticBytes),
		nullableString(result.LogPath),
		nullableInt(result.ExitCode),
		runID,
		workflowRunStatusPreparing,
		workflowRunStatusRunning,
	)
	if err != nil {
		return fmt.Errorf("mark workflow run terminal: %w", err)
	}

	return requireUpdatedRow(updateResult, "mark terminal workflow run")
}

func (manager *workflowManager) Wait(ctx context.Context) error {
	select {
	case <-manager.done:
		return manager.runError
	case <-ctx.Done():
		return ctx.Err()
	}
}
