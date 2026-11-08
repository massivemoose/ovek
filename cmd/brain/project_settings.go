package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/massivemoose/ovek/internal/brainapi"
)

// Database initialization/removal is not queued; serialize it with settings changes.
var projectDatabaseSettingsMu sync.RWMutex
var errDatabaseNotConfigured = errors.New("database not configured; set databaseMode=pocketbase with ovek project settings set before db init")
var errProjectSettingsConflict = errors.New("project settings conflict")

func loadProjectSettings(ctx context.Context, db *sql.DB, project string) (brainapi.ProjectSettings, error) {
	settings := brainapi.ProjectSettings{DatabaseMode: brainapi.DatabaseModePocketBase, Version: 1}
	if db == nil {
		return settings, nil
	}
	err := db.QueryRowContext(ctx, "SELECT database_mode, settings_version FROM projects WHERE name = ?", project).Scan(&settings.DatabaseMode, &settings.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return settings, nil
	}
	return settings, err
}

type projectSettingsService struct {
	db      *sql.DB
	runtime interface {
		GetProjectPocketBaseRuntime(context.Context, string) (projectRuntimeContainer, bool, error)
	}
	projectsHostDataDir string
}

func (service projectSettingsService) Set(ctx context.Context, project string, request brainapi.SetProjectSettingsRequest, actor string) (brainapi.ProjectSettings, error) {
	if !isValidProjectName(project) {
		return brainapi.ProjectSettings{}, errors.New("invalid project name")
	}
	if request.DatabaseMode != brainapi.DatabaseModePocketBase && request.DatabaseMode != brainapi.DatabaseModeNone {
		return brainapi.ProjectSettings{}, errors.New("databaseMode must be pocketbase or none")
	}
	projectDatabaseSettingsMu.Lock()
	defer projectDatabaseSettingsMu.Unlock()
	tx, err := service.db.BeginTx(ctx, nil)
	if err != nil {
		return brainapi.ProjectSettings{}, err
	}
	defer tx.Rollback()
	exists, err := projectExistsTx(tx, project)
	if err != nil {
		return brainapi.ProjectSettings{}, err
	}
	if !exists {
		if !request.Create {
			return brainapi.ProjectSettings{}, errProjectNotFound
		}
		if err := ensureProjectTx(tx, project, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return brainapi.ProjectSettings{}, err
		}
	}
	var settings brainapi.ProjectSettings
	if err := tx.QueryRowContext(ctx, "SELECT database_mode,settings_version FROM projects WHERE name=?", project).Scan(&settings.DatabaseMode, &settings.Version); err != nil {
		return settings, err
	}
	if settings.DatabaseMode != request.DatabaseMode {
		var active int
		err := tx.QueryRowContext(ctx, `SELECT
   (SELECT COUNT(*) FROM jobs WHERE project_name=? AND status NOT IN ('succeeded','failed')) +
   (SELECT COUNT(*) FROM workflow_runs WHERE project_name=? AND status IN ('queued','preparing','running')) +
   (SELECT COUNT(*) FROM projects WHERE name=? AND current_deployment_id IS NOT NULL)`, project, project, project).Scan(&active)
		if err != nil {
			return settings, err
		}
		if active > 0 {
			return settings, fmt.Errorf("%w: wait for queued/active work and remove the app deployment before changing databaseMode", errProjectSettingsConflict)
		}
		if request.DatabaseMode == brainapi.DatabaseModeNone {
			var credentials int
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM project_pocketbase_credentials WHERE project_name=?", project).Scan(&credentials); err != nil {
				return settings, err
			}
			root := service.projectsHostDataDir
			if root == "" {
				root = defaultProjectsHostDataDir
			}
			_, statErr := os.Lstat(pocketBaseDataDir(root, project))
			if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
				return settings, statErr
			}
			present := statErr == nil
			if service.runtime != nil {
				_, found, err := service.runtime.GetProjectPocketBaseRuntime(ctx, project)
				if err != nil {
					return settings, err
				}
				present = present || found
			}
			if credentials > 0 || present {
				return settings, fmt.Errorf("%w: managed database state exists; back it up, then explicitly remove it with ovek rm %s --remove-database --delete-database-data before selecting none", errProjectSettingsConflict, project)
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE projects SET database_mode=?,settings_version=settings_version+1 WHERE name=?", request.DatabaseMode, project); err != nil {
			return settings, err
		}
		settings.DatabaseMode = request.DatabaseMode
		settings.Version++
		if err := insertAuditLogTx(tx, auditLogRecord{EventType: "project_settings.set", ProjectName: sql.NullString{String: project, Valid: true}, DetailsJSON: mustDetailsJSON(map[string]any{"actor": actor, "databaseMode": settings.DatabaseMode, "version": settings.Version}), CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}); err != nil {
			return settings, err
		}
	}
	return settings, tx.Commit()
}

func handleProjectSettings(service projectSettingsService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		project := strings.TrimSpace(r.PathValue("projectName"))
		if !isValidProjectName(project) {
			writeJSONError(w, 400, errorCodeInvalidProjectName, "invalid project name")
			return
		}
		var settings brainapi.ProjectSettings
		var err error
		if r.Method == http.MethodGet {
			var exists bool
			exists, err = projectExists(service.db, project)
			if err == nil && !exists {
				err = errProjectNotFound
			}
			if err == nil {
				settings, err = loadProjectSettings(r.Context(), service.db, project)
			}
		} else {
			var request brainapi.SetProjectSettingsRequest
			if err := decodeJSONRequest(w, r, &request, maxJSONRequestBytes, false); err != nil {
				writeJSONError(w, 400, errorCodeInvalidRequestBody, "invalid request body")
				return
			}
			if request.DatabaseMode != brainapi.DatabaseModeNone && request.DatabaseMode != brainapi.DatabaseModePocketBase {
				writeJSONError(w, 400, "invalid_project_settings", "databaseMode must be pocketbase or none")
				return
			}
			settings, err = service.Set(r.Context(), project, request, requestActor(r))
		}
		switch {
		case errors.Is(err, errProjectNotFound):
			writeJSONError(w, 404, errorCodeProjectNotFound, "project not found")
		case errors.Is(err, errProjectSettingsConflict):
			writeJSONError(w, 409, "project_settings_conflict", err.Error())
		case err != nil:
			writeJSONError(w, 500, "project_settings_failed", "failed to access project settings")
		default:
			writeJSON(w, 200, settings)
		}
	}
}
