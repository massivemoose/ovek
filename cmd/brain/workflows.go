package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/massivemoose/ovek/internal/brainapi"
)

const (
	defaultWorkflowQueueCap = 64

	workflowRunStatusQueued    = brainapi.WorkflowRunStatusQueued
	workflowRunStatusPreparing = brainapi.WorkflowRunStatusPreparing
	workflowRunStatusRunning   = brainapi.WorkflowRunStatusRunning
	workflowRunStatusSucceeded = brainapi.WorkflowRunStatusSucceeded
	workflowRunStatusFailed    = brainapi.WorkflowRunStatusFailed
	workflowRunStatusSkipped   = brainapi.WorkflowRunStatusSkipped
	workflowRunStatusCanceled  = brainapi.WorkflowRunStatusCanceled
	workflowRunStatusTimedOut  = brainapi.WorkflowRunStatusTimedOut

	workflowRunTriggerManual   = brainapi.WorkflowRunTriggerManual
	workflowRunTriggerSchedule = brainapi.WorkflowRunTriggerSchedule
	workflowRunTriggerAPI      = brainapi.WorkflowRunTriggerAPI
)

var (
	errWorkflowNotFound              = errors.New("workflow not found")
	errWorkflowQueueFull             = errors.New("workflow queue full")
	errWorkflowIdempotencyKeyTooLong = errors.New("idempotency key exceeds 256 bytes")
	errWorkflowActive                = errors.New("disable the schedule and wait for queued or running work to finish before removing this workflow")
)

type createWorkflowRunOptions struct {
	TriggerType    string
	RunTimeout     time.Duration
	Payload        json.RawMessage
	IdempotencyKey string
	ProjectTokenID string
	TriggerTokenID string
}

func isValidWorkflowName(name string) bool {
	return isValidProjectName(name)
}

func upsertWorkflowDefinition(ctx context.Context, db *sql.DB, workflow workflowDefinition) (workflowDefinition, error) {
	if err := brainapi.ValidateWorkflowExecution(workflow.Command, workflow.Args); err != nil {
		return workflowDefinition{}, err
	}
	spec, zone, _, err := compileWorkflowSchedule(workflow.Schedule, workflow.ScheduleTimezone)
	if err != nil {
		return workflowDefinition{}, err
	}
	workflow.Schedule = spec
	workflow.ScheduleTimezone = zone
	if workflow.Timeout != nil {
		value, err := resolvedWorkflowTimeout(workflow.Timeout, 0)
		if err != nil {
			return workflowDefinition{}, err
		}
		workflow.Timeout = &value
	}
	now := strings.TrimSpace(workflow.UpdatedAt)
	if now == "" {
		now = time.Now().UTC().Format(time.RFC3339Nano)
	}
	createdAt := strings.TrimSpace(workflow.CreatedAt)
	if createdAt == "" {
		createdAt = now
	}
	if workflow.QueueCap <= 0 {
		workflow.QueueCap = defaultWorkflowQueueCap
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return workflowDefinition{}, fmt.Errorf("begin workflow upsert transaction: %w", err)
	}
	defer tx.Rollback()

	if err := ensureProjectTx(tx, workflow.ProjectName, now); err != nil {
		return workflowDefinition{}, err
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO workflows(project_name, name, source_image_ref, resolved_repo_digest, runtime_image_id, schedule, queue_cap, enabled, created_at, updated_at, command, args_json, schedule_timezone, timeout)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(project_name, name) DO UPDATE SET
			schedule_timezone=excluded.schedule_timezone,
 timeout=excluded.timeout,
 command = excluded.command,
			args_json = excluded.args_json,
			source_image_ref = excluded.source_image_ref,
			resolved_repo_digest = excluded.resolved_repo_digest,
			runtime_image_id = excluded.runtime_image_id,
			schedule = excluded.schedule,
			queue_cap = excluded.queue_cap,
			enabled = excluded.enabled,
			deleted_at = NULL,
			updated_at = excluded.updated_at`,
		workflow.ProjectName,
		workflow.Name,
		workflow.SourceImageRef,
		nullableString(workflow.ResolvedRepoDigest),
		nullableString(workflow.RuntimeImageID),
		nullableString(workflow.Schedule),
		workflow.QueueCap,
		boolInt(workflow.Enabled),
		createdAt,
		now,
		nullableCommand(workflow.Command), nullableWorkflowArgs(workflow.Args), workflow.ScheduleTimezone, nullableCommand(workflow.Timeout),
	); err != nil {
		return workflowDefinition{}, fmt.Errorf("upsert workflow: %w", err)
	}

	if err := tx.QueryRowContext(ctx, `SELECT created_at FROM workflows WHERE project_name = ? AND name = ?`, workflow.ProjectName, workflow.Name).Scan(&createdAt); err != nil {
		return workflowDefinition{}, fmt.Errorf("read workflow creation time: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return workflowDefinition{}, fmt.Errorf("commit workflow upsert transaction: %w", err)
	}

	return decorateWorkflowDefinition(workflowDefinition{
		ScheduleTimezone: workflow.ScheduleTimezone, Timeout: workflow.Timeout,
		ProjectName:        workflow.ProjectName,
		Name:               workflow.Name,
		SourceImageRef:     workflow.SourceImageRef,
		ResolvedRepoDigest: workflow.ResolvedRepoDigest,
		RuntimeImageID:     workflow.RuntimeImageID,
		Command:            workflow.Command,
		Args:               workflow.Args,
		Schedule:           workflow.Schedule,
		QueueCap:           workflow.QueueCap,
		Enabled:            workflow.Enabled,
		CreatedAt:          createdAt,
		UpdatedAt:          now,
	}), nil
}

func listWorkflowDefinitions(ctx context.Context, db *sql.DB, projectName string) ([]workflowDefinition, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT project_name, name, source_image_ref, resolved_repo_digest, runtime_image_id, schedule, queue_cap, enabled, created_at, updated_at, command, args_json, schedule_timezone, timeout
		 FROM workflows
		 WHERE project_name = ? AND deleted_at IS NULL
		 ORDER BY name ASC`,
		projectName,
	)
	if err != nil {
		return nil, fmt.Errorf("list workflows: %w", err)
	}
	defer rows.Close()

	var workflows []workflowDefinition
	for rows.Next() {
		workflow, err := scanWorkflowDefinition(rows)
		if err != nil {
			return nil, err
		}
		workflows = append(workflows, decorateWorkflowDefinition(workflow))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate workflows: %w", err)
	}

	return workflows, nil
}

func getWorkflowDefinition(ctx context.Context, db *sql.DB, projectName string, workflowName string) (workflowDefinition, error) {
	workflow, found, err := getWorkflowDefinitionQuery(ctx, db, projectName, workflowName)
	if err != nil {
		return workflowDefinition{}, err
	}
	if !found {
		return workflowDefinition{}, errWorkflowNotFound
	}

	return decorateWorkflowDefinition(workflow), nil
}

func getWorkflowDefinitionTx(ctx context.Context, tx *sql.Tx, projectName string, workflowName string) (workflowDefinition, bool, error) {
	return getWorkflowDefinitionQuery(ctx, tx, projectName, workflowName)
}

func getWorkflowDefinitionQuery(ctx context.Context, queryer workflowQueryer, projectName string, workflowName string) (workflowDefinition, bool, error) {
	workflow, err := scanWorkflowDefinition(
		queryer.QueryRowContext(
			ctx,
			`SELECT project_name, name, source_image_ref, resolved_repo_digest, runtime_image_id, schedule, queue_cap, enabled, created_at, updated_at, command, args_json, schedule_timezone, timeout
			 FROM workflows
			 WHERE project_name = ? AND name = ? AND deleted_at IS NULL`,
			projectName,
			workflowName,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return workflowDefinition{}, false, nil
	}
	if err != nil {
		return workflowDefinition{}, false, err
	}

	return workflow, true, nil
}

func deleteWorkflowDefinition(ctx context.Context, db *sql.DB, projectName string, workflowName string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin workflow delete transaction: %w", err)
	}
	defer tx.Rollback()

	var deletedAt sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT deleted_at FROM workflows WHERE project_name = ? AND name = ?`, projectName, workflowName).Scan(&deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return errWorkflowNotFound
	}
	if err != nil {
		return fmt.Errorf("find workflow for removal: %w", err)
	}
	if deletedAt.Valid {
		return nil
	}
	active, err := countActiveWorkflowRuns(ctx, tx, projectName, workflowName)
	if err != nil {
		return err
	}
	if active > 0 {
		return errWorkflowActive
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `UPDATE workflows SET deleted_at = ?, updated_at = ?, enabled = 0 WHERE project_name = ? AND name = ?`, now, now, projectName, workflowName); err != nil {
		return fmt.Errorf("remove workflow: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE workflow_trigger_tokens SET revoked_at = ? WHERE project_name = ? AND workflow_name = ? AND revoked_at IS NULL`, now, projectName, workflowName); err != nil {
		return fmt.Errorf("revoke workflow trigger tokens: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit workflow delete transaction: %w", err)
	}
	return nil
}

func createWorkflowRunRecord(ctx context.Context, db *sql.DB, run workflowRun) (workflowRun, error) {
	if err := brainapi.ValidateWorkflowExecution(run.Command, run.Args); err != nil {
		return workflowRun{}, err
	}
	runID := strings.TrimSpace(run.ID)
	var err error
	if runID == "" {
		runID, err = newID()
		if err != nil {
			return workflowRun{}, err
		}
	}
	now := strings.TrimSpace(run.CreatedAt)
	if now == "" {
		now = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if run.Status == "" {
		run.Status = workflowRunStatusQueued
	}

	if _, err := db.ExecContext(
		ctx,
		`INSERT INTO workflow_runs(id, project_name, workflow_name, trigger_type, status, config_revision_id, log_path, payload_json, idempotency_key, trigger_token_id, source_image_ref, resolved_repo_digest, runtime_image_id, exit_code, error_message, created_at, started_at, finished_at, command, args_json, timeout)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		runID,
		run.ProjectName,
		run.WorkflowName,
		run.TriggerType,
		run.Status,
		nullableString(run.ConfigRevisionID),
		nullableString(run.LogPath),
		nullableRawJSON(run.Payload),
		nullableString(run.IdempotencyKey),
		nullableString(run.TriggerTokenID),
		run.SourceImageRef,
		nullableString(run.ResolvedRepoDigest),
		nullableString(run.RuntimeImageID),
		nullableInt(run.ExitCode),
		nullableString(run.ErrorMessage),
		now,
		nullableString(run.StartedAt),
		nullableString(run.FinishedAt),
		nullableCommand(run.Command), nullableWorkflowArgs(run.Args), nullableString(run.Timeout),
	); err != nil {
		return workflowRun{}, fmt.Errorf("create workflow run: %w", err)
	}

	run.ID = runID
	run.CreatedAt = now
	return decorateWorkflowRun(run), nil
}

func createQueuedWorkflowRun(ctx context.Context, db *sql.DB, projectName string, workflowName string, triggerType string) (workflowRun, error) {
	run, _, err := createQueuedWorkflowRunWithOptions(ctx, db, projectName, workflowName, createWorkflowRunOptions{TriggerType: triggerType})
	return run, err
}

func createQueuedWorkflowRunWithOptions(ctx context.Context, db *sql.DB, projectName string, workflowName string, options createWorkflowRunOptions) (workflowRun, bool, error) {
	if len(options.IdempotencyKey) > maxIdempotencyKeyBytes {
		return workflowRun{}, false, errWorkflowIdempotencyKeyTooLong
	}
	triggerType := strings.TrimSpace(options.TriggerType)
	if triggerType == "" {
		triggerType = workflowRunTriggerAPI
	}
	payload := normalizeWorkflowRunPayload(options.Payload)
	idempotencyKey := strings.TrimSpace(options.IdempotencyKey)
	triggerTokenID := strings.TrimSpace(options.TriggerTokenID)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return workflowRun{}, false, fmt.Errorf("begin workflow run transaction: %w", err)
	}
	defer tx.Rollback()

	workflow, found, err := getWorkflowDefinitionTx(ctx, tx, projectName, workflowName)
	if err != nil {
		return workflowRun{}, false, err
	}
	if !found {
		return workflowRun{}, false, errWorkflowNotFound
	}
	timeout, err := resolvedWorkflowTimeout(workflow.Timeout, options.RunTimeout)
	if err != nil {
		return workflowRun{}, false, err
	}
	// Authentication may have completed before removal revoked this token.
	if triggerTokenID != "" {
		var valid int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM workflow_trigger_tokens WHERE id = ? AND project_name = ? AND workflow_name = ? AND revoked_at IS NULL`, triggerTokenID, projectName, workflowName).Scan(&valid); err != nil {
			return workflowRun{}, false, fmt.Errorf("recheck workflow trigger token: %w", err)
		}
		if valid != 1 {
			return workflowRun{}, false, errInvalidWorkflowTriggerToken
		}
	}

	if options.ProjectTokenID != "" {
		if _, err := projectTokenPermission(ctx, tx, projectName, options.ProjectTokenID, "workflow:run:"+workflowName); err != nil {
			return workflowRun{}, false, err
		}
	}
	if idempotencyKey != "" {
		existingRun, found, err := getWorkflowRunByIdempotencyKeyTx(ctx, tx, projectName, workflowName, idempotencyKey)
		if err != nil {
			return workflowRun{}, false, err
		}
		if found {
			if err := tx.Commit(); err != nil {
				return workflowRun{}, false, fmt.Errorf("commit idempotent workflow run transaction: %w", err)
			}
			return decorateWorkflowRun(existingRun), false, nil
		}
	}
	if workflow.QueueCap <= 0 {
		workflow.QueueCap = defaultWorkflowQueueCap
	}

	activeCount, err := countActiveWorkflowRuns(ctx, tx, projectName, workflowName)
	if err != nil {
		return workflowRun{}, false, err
	}
	if activeCount >= workflow.QueueCap {
		return workflowRun{}, false, errWorkflowQueueFull
	}

	configRevisionID, configRevisionFound, err := latestProjectConfigRevisionID(ctx, tx, projectName)
	if err != nil {
		return workflowRun{}, false, err
	}

	run, err := insertWorkflowRunTx(ctx, tx, workflowRun{
		Timeout:            timeout,
		ProjectName:        projectName,
		WorkflowName:       workflowName,
		TriggerType:        triggerType,
		Status:             workflowRunStatusQueued,
		ConfigRevisionID:   optionalRevisionID(configRevisionID, configRevisionFound),
		Payload:            payload,
		IdempotencyKey:     idempotencyKey,
		TriggerTokenID:     triggerTokenID,
		SourceImageRef:     workflow.SourceImageRef,
		ResolvedRepoDigest: workflow.ResolvedRepoDigest,
		RuntimeImageID:     workflow.RuntimeImageID,
		Command:            workflow.Command,
		Args:               workflow.Args,
	})
	if err != nil {
		return workflowRun{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return workflowRun{}, false, fmt.Errorf("commit workflow run transaction: %w", err)
	}

	return decorateWorkflowRun(run), true, nil
}

func createScheduledWorkflowRun(ctx context.Context, db *sql.DB, projectName string, workflowName string, timeouts ...time.Duration) (workflowRun, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return workflowRun{}, fmt.Errorf("begin scheduled workflow run transaction: %w", err)
	}
	defer tx.Rollback()

	workflow, found, err := getWorkflowDefinitionTx(ctx, tx, projectName, workflowName)
	if err != nil {
		return workflowRun{}, err
	}
	if !found || !workflow.Enabled || workflow.Schedule == "" {
		return workflowRun{}, errWorkflowNotFound
	}

	fallback := defaultWorkflowRunTimeout
	if len(timeouts) > 0 {
		fallback = timeouts[0]
	}
	timeout, err := resolvedWorkflowTimeout(workflow.Timeout, fallback)
	if err != nil {
		return workflowRun{}, err
	}
	activeCount, err := countActiveWorkflowRuns(ctx, tx, projectName, workflowName)
	if err != nil {
		return workflowRun{}, err
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	if activeCount > 0 {
		run, err := insertWorkflowRunTx(ctx, tx, workflowRun{
			Timeout:            timeout,
			ProjectName:        projectName,
			WorkflowName:       workflowName,
			TriggerType:        workflowRunTriggerSchedule,
			Status:             workflowRunStatusSkipped,
			SourceImageRef:     workflow.SourceImageRef,
			ResolvedRepoDigest: workflow.ResolvedRepoDigest,
			RuntimeImageID:     workflow.RuntimeImageID,
			Command:            workflow.Command,
			Args:               workflow.Args,
			ErrorMessage:       "scheduled tick skipped because workflow already has queued or running work",
			CreatedAt:          now,
			FinishedAt:         now,
		})
		if err != nil {
			return workflowRun{}, err
		}
		if err := tx.Commit(); err != nil {
			return workflowRun{}, fmt.Errorf("commit skipped workflow run transaction: %w", err)
		}
		return decorateWorkflowRun(run), nil
	}

	configRevisionID, configRevisionFound, err := latestProjectConfigRevisionID(ctx, tx, projectName)
	if err != nil {
		return workflowRun{}, err
	}

	run, err := insertWorkflowRunTx(ctx, tx, workflowRun{
		Timeout:            timeout,
		ProjectName:        projectName,
		WorkflowName:       workflowName,
		TriggerType:        workflowRunTriggerSchedule,
		Status:             workflowRunStatusQueued,
		ConfigRevisionID:   optionalRevisionID(configRevisionID, configRevisionFound),
		SourceImageRef:     workflow.SourceImageRef,
		ResolvedRepoDigest: workflow.ResolvedRepoDigest,
		RuntimeImageID:     workflow.RuntimeImageID,
		Command:            workflow.Command,
		Args:               workflow.Args,
		CreatedAt:          now,
	})
	if err != nil {
		return workflowRun{}, err
	}

	if err := tx.Commit(); err != nil {
		return workflowRun{}, fmt.Errorf("commit scheduled workflow run transaction: %w", err)
	}

	return decorateWorkflowRun(run), nil
}

func insertWorkflowRunTx(ctx context.Context, tx *sql.Tx, run workflowRun) (workflowRun, error) {
	if err := brainapi.ValidateWorkflowExecution(run.Command, run.Args); err != nil {
		return workflowRun{}, err
	}
	runID := strings.TrimSpace(run.ID)
	var err error
	if runID == "" {
		runID, err = newID()
		if err != nil {
			return workflowRun{}, err
		}
	}
	now := strings.TrimSpace(run.CreatedAt)
	if now == "" {
		now = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if run.Status == "" {
		run.Status = workflowRunStatusQueued
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO workflow_runs(id, project_name, workflow_name, trigger_type, status, config_revision_id, log_path, payload_json, idempotency_key, trigger_token_id, source_image_ref, resolved_repo_digest, runtime_image_id, exit_code, error_message, created_at, started_at, finished_at, command, args_json, timeout)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		runID,
		run.ProjectName,
		run.WorkflowName,
		run.TriggerType,
		run.Status,
		nullableString(run.ConfigRevisionID),
		nullableString(run.LogPath),
		nullableRawJSON(run.Payload),
		nullableString(run.IdempotencyKey),
		nullableString(run.TriggerTokenID),
		run.SourceImageRef,
		nullableString(run.ResolvedRepoDigest),
		nullableString(run.RuntimeImageID),
		nullableInt(run.ExitCode),
		nullableString(run.ErrorMessage),
		now,
		nullableString(run.StartedAt),
		nullableString(run.FinishedAt),
		nullableCommand(run.Command), nullableWorkflowArgs(run.Args), nullableString(run.Timeout),
	); err != nil {
		return workflowRun{}, fmt.Errorf("create workflow run: %w", err)
	}

	run.ID = runID
	run.CreatedAt = now
	return run, nil
}

func countActiveWorkflowRuns(ctx context.Context, queryer workflowQueryer, projectName string, workflowName string) (int, error) {
	var count int
	if err := queryer.QueryRowContext(
		ctx,
		`SELECT COUNT(1)
		 FROM workflow_runs
		 WHERE project_name = ?
		   AND workflow_name = ?
		   AND status IN (?, ?, ?)`,
		projectName,
		workflowName,
		workflowRunStatusQueued,
		workflowRunStatusPreparing,
		workflowRunStatusRunning,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("count active workflow runs: %w", err)
	}

	return count, nil
}

func listWorkflowRuns(ctx context.Context, db *sql.DB, projectName string, limit int) ([]workflowRun, error) {
	return listFilteredWorkflowRuns(ctx, db, projectName, "", false, limit)
}

func listFilteredWorkflowRuns(ctx context.Context, db *sql.DB, projectName, workflow string, terminalOnly bool, limit int) ([]workflowRun, error) {
	query := `SELECT id, project_name, workflow_name, trigger_type, status, config_revision_id, log_path, payload_json, idempotency_key, trigger_token_id, source_image_ref, resolved_repo_digest, runtime_image_id, exit_code, error_message, created_at, started_at, finished_at, command, args_json, timeout
		 FROM workflow_runs
		 WHERE project_name = ?`
	args := []any{projectName}
	if workflow != "" {
		query += " AND workflow_name = ?"
		args = append(args, workflow)
	}
	if terminalOnly {
		query += " AND status IN (?, ?, ?, ?, ?)"
		args = append(args, workflowRunStatusSucceeded, workflowRunStatusFailed, workflowRunStatusSkipped, workflowRunStatusCanceled, workflowRunStatusTimedOut)
	}
	query += " ORDER BY created_at DESC, id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list workflow runs: %w", err)
	}
	defer rows.Close()

	var runs []workflowRun
	for rows.Next() {
		run, err := scanWorkflowRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, decorateWorkflowRun(run))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate workflow runs: %w", err)
	}

	return runs, nil
}

func getWorkflowRun(ctx context.Context, db *sql.DB, projectName string, runID string) (workflowRun, error) {
	run, err := scanWorkflowRun(
		db.QueryRowContext(
			ctx,
			`SELECT id, project_name, workflow_name, trigger_type, status, config_revision_id, log_path, payload_json, idempotency_key, trigger_token_id, source_image_ref, resolved_repo_digest, runtime_image_id, exit_code, error_message, created_at, started_at, finished_at, command, args_json, timeout
			 FROM workflow_runs
			 WHERE project_name = ? AND id = ?`,
			projectName,
			runID,
		),
	)
	if err != nil {
		return workflowRun{}, err
	}

	return decorateWorkflowRun(run), nil
}

func getWorkflowRunByID(ctx context.Context, db *sql.DB, runID string) (workflowRun, error) {
	run, err := scanWorkflowRun(
		db.QueryRowContext(
			ctx,
			`SELECT id, project_name, workflow_name, trigger_type, status, config_revision_id, log_path, payload_json, idempotency_key, trigger_token_id, source_image_ref, resolved_repo_digest, runtime_image_id, exit_code, error_message, created_at, started_at, finished_at, command, args_json, timeout
			 FROM workflow_runs
			 WHERE id = ?`,
			runID,
		),
	)
	if err != nil {
		return workflowRun{}, err
	}

	return decorateWorkflowRun(run), nil
}

func getWorkflowRunByIdempotencyKeyTx(ctx context.Context, tx *sql.Tx, projectName string, workflowName string, idempotencyKey string) (workflowRun, bool, error) {
	run, err := scanWorkflowRun(
		tx.QueryRowContext(
			ctx,
			`SELECT id, project_name, workflow_name, trigger_type, status, config_revision_id, log_path, payload_json, idempotency_key, trigger_token_id, source_image_ref, resolved_repo_digest, runtime_image_id, exit_code, error_message, created_at, started_at, finished_at, command, args_json, timeout
			 FROM workflow_runs
			 WHERE project_name = ? AND workflow_name = ? AND idempotency_key = ?`,
			projectName,
			workflowName,
			idempotencyKey,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return workflowRun{}, false, nil
	}
	if err != nil {
		return workflowRun{}, false, err
	}
	return run, true, nil
}

type workflowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type workflowScanner interface {
	Scan(dest ...any) error
}

func scanWorkflowDefinition(scanner workflowScanner) (workflowDefinition, error) {
	var workflow workflowDefinition
	var repoDigest sql.NullString
	var runtimeImageID sql.NullString
	var schedule sql.NullString
	var enabled int
	var command, argsJSON sql.NullString
	var timeout sql.NullString

	if err := scanner.Scan(
		&workflow.ProjectName,
		&workflow.Name,
		&workflow.SourceImageRef,
		&repoDigest,
		&runtimeImageID,
		&schedule,
		&workflow.QueueCap,
		&enabled,
		&workflow.CreatedAt,
		&workflow.UpdatedAt,
		&command, &argsJSON, &workflow.ScheduleTimezone, &timeout,
	); err != nil {
		return workflowDefinition{}, err
	}
	if repoDigest.Valid {
		workflow.ResolvedRepoDigest = repoDigest.String
	}
	if runtimeImageID.Valid {
		workflow.RuntimeImageID = runtimeImageID.String
	}
	if schedule.Valid {
		workflow.Schedule = schedule.String
	}
	workflow.Enabled = enabled != 0
	if timeout.Valid {
		value := timeout.String
		workflow.Timeout = &value
	}
	if command.Valid {
		value := command.String
		workflow.Command = &value
	}
	if argsJSON.Valid {
		if err := json.Unmarshal([]byte(argsJSON.String), &workflow.Args); err != nil {
			return workflowDefinition{}, fmt.Errorf("decode workflow args: %w", err)
		}
	}

	return workflow, nil
}

func scanWorkflowRun(scanner workflowScanner) (workflowRun, error) {
	var run workflowRun
	var configRevisionID sql.NullString
	var logPath sql.NullString
	var payloadJSON sql.NullString
	var idempotencyKey sql.NullString
	var triggerTokenID sql.NullString
	var repoDigest sql.NullString
	var runtimeImageID sql.NullString
	var exitCode sql.NullInt64
	var errorMessage sql.NullString
	var startedAt sql.NullString
	var finishedAt sql.NullString
	var command, argsJSON sql.NullString
	var timeout sql.NullString

	if err := scanner.Scan(
		&run.ID,
		&run.ProjectName,
		&run.WorkflowName,
		&run.TriggerType,
		&run.Status,
		&configRevisionID,
		&logPath,
		&payloadJSON,
		&idempotencyKey,
		&triggerTokenID,
		&run.SourceImageRef,
		&repoDigest,
		&runtimeImageID,
		&exitCode,
		&errorMessage,
		&run.CreatedAt,
		&startedAt,
		&finishedAt,
		&command, &argsJSON, &timeout,
	); err != nil {
		return workflowRun{}, err
	}
	if configRevisionID.Valid {
		run.ConfigRevisionID = configRevisionID.String
	}
	if logPath.Valid {
		run.LogPath = logPath.String
	}
	if payloadJSON.Valid {
		run.Payload = json.RawMessage(payloadJSON.String)
	}
	if idempotencyKey.Valid {
		run.IdempotencyKey = idempotencyKey.String
	}
	if triggerTokenID.Valid {
		run.TriggerTokenID = triggerTokenID.String
	}
	if repoDigest.Valid {
		run.ResolvedRepoDigest = repoDigest.String
	}
	if runtimeImageID.Valid {
		run.RuntimeImageID = runtimeImageID.String
	}
	if exitCode.Valid {
		code := int(exitCode.Int64)
		run.ExitCode = &code
	}
	if errorMessage.Valid {
		run.ErrorMessage = errorMessage.String
	}
	if startedAt.Valid {
		run.StartedAt = startedAt.String
	}
	if timeout.Valid {
		run.Timeout = timeout.String
	}
	if finishedAt.Valid {
		run.FinishedAt = finishedAt.String
	}

	if command.Valid {
		value := command.String
		run.Command = &value
	}
	if argsJSON.Valid {
		if err := json.Unmarshal([]byte(argsJSON.String), &run.Args); err != nil {
			return workflowRun{}, fmt.Errorf("decode workflow run args: %w", err)
		}
	}
	return run, nil
}

func nullableCommand(command *string) any {
	if command == nil {
		return nil
	}
	return *command
}
func nullableWorkflowArgs(args brainapi.WorkflowArgs) any {
	if args == nil {
		return nil
	}
	encoded, _ := json.Marshal(args)
	return string(encoded)
}

func normalizeWorkflowRunPayload(payload json.RawMessage) json.RawMessage {
	payload = json.RawMessage(strings.TrimSpace(string(payload)))
	if len(payload) == 0 {
		return json.RawMessage(`{}`)
	}
	return payload
}

func decorateWorkflowDefinition(workflow workflowDefinition) workflowDefinition {
	if workflow.ScheduleTimezone == "" {
		workflow.ScheduleTimezone = "UTC"
	}
	if workflow.Enabled && workflow.Schedule != "" {
		_, _, schedule, err := compileWorkflowSchedule(workflow.Schedule, workflow.ScheduleTimezone)
		if err == nil {
			next := schedule.Next(time.Now().UTC())
			if !next.IsZero() {
				workflow.NextScheduledAt = next.UTC().Format(time.RFC3339)
			}
		}
	}
	workflow.Links = workflowLinks{
		Self: brainapi.ProjectWorkflowPath(workflow.ProjectName, workflow.Name),
		Runs: brainapi.ProjectWorkflowDefinitionRunsPath(
			workflow.ProjectName,
			workflow.Name,
		),
	}
	return workflow
}

func decorateWorkflowRun(run workflowRun) workflowRun {
	run.Links = workflowRunLinks{
		Self:       brainapi.ProjectWorkflowRunPath(run.ProjectName, run.ID),
		Logs:       brainapi.ProjectWorkflowRunLogsPath(run.ProjectName, run.ID),
		LogsStream: brainapi.ProjectWorkflowRunLogsStreamPath(run.ProjectName, run.ID),
	}
	return run
}

func nullableInt(value *int) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableRawJSON(value json.RawMessage) any {
	value = json.RawMessage(strings.TrimSpace(string(value)))
	if len(value) == 0 {
		return nil
	}
	return string(value)
}
