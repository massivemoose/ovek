package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
)

type workflowScheduleController interface {
	Replace(workflow workflowDefinition) error
	Remove(projectName string, workflowName string)
}

type workflowScheduler struct {
	db         *sql.DB
	enqueuer   workflowRunEnqueuer
	cron       *cron.Cron
	mu         sync.Mutex
	entries    map[string]cron.EntryID
	ctx        context.Context
	stopped    bool
	runTimeout time.Duration
}

func newWorkflowScheduler(db *sql.DB, enqueuer workflowRunEnqueuer, timeouts ...time.Duration) *workflowScheduler {
	timeout := defaultWorkflowRunTimeout
	if len(timeouts) > 0 {
		timeout = timeouts[0]
	}
	return &workflowScheduler{
		db:         db,
		runTimeout: timeout,
		enqueuer:   enqueuer,
		cron:       cron.New(cron.WithLocation(time.UTC)),
		entries:    make(map[string]cron.EntryID),
		ctx:        context.Background(),
	}
}

func (scheduler *workflowScheduler) Start(ctx context.Context) error {
	scheduler.ctx = ctx
	workflows, err := listScheduledWorkflowDefinitions(ctx, scheduler.db)
	if err != nil {
		return err
	}
	for _, workflow := range workflows {
		if err := scheduler.Replace(workflow); err != nil {
			return err
		}
	}

	scheduler.cron.Start()
	go func() {
		<-ctx.Done()
		scheduler.Stop()
	}()
	return nil
}

func (scheduler *workflowScheduler) Replace(workflow workflowDefinition) error {
	_, zone, compiled, err := compileWorkflowSchedule(workflow.Schedule, workflow.ScheduleTimezone)
	if err != nil {
		return err
	}
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	if scheduler.stopped {
		return fmt.Errorf("workflow scheduler is draining")
	}

	key := workflowScheduleKey(workflow.ProjectName, workflow.Name)
	if entryID, ok := scheduler.entries[key]; ok {
		scheduler.cron.Remove(entryID)
		delete(scheduler.entries, key)
	}
	if !workflow.Enabled || workflow.Schedule == "" {
		return nil
	}

	entryID := scheduler.cron.Schedule(compiled, cron.FuncJob(func() {
		run, err := createScheduledWorkflowRun(scheduler.ctx, scheduler.db, workflow.ProjectName, workflow.Name, scheduler.runTimeout)
		if err != nil {
			log.Printf("failed to create scheduled workflow run for %s/%s: %v", workflow.ProjectName, workflow.Name, err)
			return
		}
		if run.Status == workflowRunStatusSkipped {
			log.Printf("scheduled workflow %s/%s skipped run=%s because work is already queued or running", workflow.ProjectName, workflow.Name, run.ID)
		}
		if run.Status == workflowRunStatusQueued && scheduler.enqueuer != nil {
			scheduler.enqueuer.Enqueue(run.ID)
		}
	}))
	scheduler.entries[key] = entryID
	log.Printf("scheduled workflow %s/%s timezone=%s next=%s; missed ticks are not backfilled", workflow.ProjectName, workflow.Name, zone, compiled.Next(time.Now()).UTC().Format(time.RFC3339))
	return nil
}

func (scheduler *workflowScheduler) Remove(projectName string, workflowName string) {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()

	key := workflowScheduleKey(projectName, workflowName)
	if entryID, ok := scheduler.entries[key]; ok {
		scheduler.cron.Remove(entryID)
		delete(scheduler.entries, key)
	}
}

func workflowScheduleKey(projectName string, workflowName string) string {
	return projectName + "/" + workflowName
}

func listScheduledWorkflowDefinitions(ctx context.Context, db *sql.DB) ([]workflowDefinition, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT project_name, name, source_image_ref, resolved_repo_digest, runtime_image_id, schedule, queue_cap, enabled, created_at, updated_at, command, args_json, schedule_timezone, timeout
		 FROM workflows
		 WHERE deleted_at IS NULL
		   AND enabled = 1
		   AND schedule IS NOT NULL
		   AND schedule != ''
		 ORDER BY project_name ASC, name ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list scheduled workflows: %w", err)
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
		return nil, fmt.Errorf("iterate scheduled workflows: %w", err)
	}

	return workflows, nil
}

func (scheduler *workflowScheduler) Stop() context.Context {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	scheduler.stopped = true
	return scheduler.cron.Stop()
}
