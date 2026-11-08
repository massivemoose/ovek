package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/massivemoose/ovek/internal/brainapi"
)

type projectResumeRuntime interface {
	EnsureProjectPocketBase(context.Context, string, string, string) (string, error)
	WaitForProjectPocketBaseReady(context.Context, string) error
	StartProjectApp(context.Context, deploymentRecord) error
	WaitForProjectAppReady(context.Context, job) error
}

// SQLite preserves operator intent when the host runtime loses running state.
func resumeRunningProjects(ctx context.Context, db *sql.DB, runtime projectResumeRuntime, pocketBaseImage, projectsHostDataDir string) error {
	names, err := listProjectNames(db)
	if err != nil {
		return err
	}
	var failures []error
	for _, name := range names {
		project, err := getProject(db, name)
		if err != nil {
			return err
		}
		if project.Status == projectStatusStopped {
			continue
		}
		deployment, found, err := getProjectCurrentDeployment(db, name)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		settings, err := loadProjectSettings(ctx, db, name)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if settings.DatabaseMode != brainapi.DatabaseModeNone {
			if _, err := runtime.EnsureProjectPocketBase(ctx, name, pocketBaseImage, projectsHostDataDir); err != nil {
				failures = append(failures, fmt.Errorf("resume project %q database: %w", name, err))
				continue
			}
			if err := runtime.WaitForProjectPocketBaseReady(ctx, name); err != nil {
				failures = append(failures, fmt.Errorf("wait for resumed project %q database: %w", name, err))
				continue
			}
		}
		if err := runtime.StartProjectApp(ctx, deployment); err != nil {
			failures = append(failures, fmt.Errorf("resume project %q app: %w", name, err))
			continue
		}
		if err := runtime.WaitForProjectAppReady(ctx, job{ID: deployment.ID, ProjectName: name}); err != nil {
			failures = append(failures, fmt.Errorf("wait for resumed project %q app: %w", name, err))
			continue
		}
	}
	return errors.Join(failures...)
}
