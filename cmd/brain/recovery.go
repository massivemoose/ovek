package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

// Recovery starts before runtime construction: no reconciliation, pulls or workers.
func requireRecovery(ctx context.Context, db *sql.DB, requested bool) (bool, error) {
	if requested {
		if _, err := db.ExecContext(ctx, `UPDATE recovery_state SET held = 1 WHERE id = 1`); err != nil {
			return false, err
		}
	}
	var held bool
	err := db.QueryRowContext(ctx, `SELECT held FROM recovery_state WHERE id = 1`).Scan(&held)
	return held, err
}

func serveRecovery(ctx context.Context, cfg config, db *sql.DB) error {
	server := newBrainHTTPServer(newRecoveryHandler(cfg, db))
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	log.Printf("Brain recovery hold: runtime and scheduling disabled")
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			return errors.Join(err, server.Close())
		}
		err := <-done
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func newRecoveryHandler(cfg config, db *sql.DB) http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("GET /v1/recovery", func(w http.ResponseWriter, r *http.Request) {
		var held bool
		if err := db.QueryRowContext(r.Context(), `SELECT held FROM recovery_state WHERE id = 1`).Scan(&held); err != nil {
			writeJSONError(w, 500, "recovery_failed", "cannot read recovery state")
			return
		}
		writeJSON(w, 200, map[string]bool{"held": held, "executionDisabled": true, "restartRequired": !held})
	})
	api.HandleFunc("POST /v1/auth/reauth", handleReauth(db))
	api.HandleFunc("GET /v1/projects", handleListProjects(db))
	api.HandleFunc("GET /v1/projects/{projectName}", handleGetProject(db))
	api.HandleFunc("GET /v1/projects/{projectName}/settings", handleProjectSettings(projectSettingsService{db: db}))
	api.HandleFunc("GET /v1/projects/{projectName}/deployments", handleListProjectDeployments(db))
	api.HandleFunc("GET /v1/projects/{projectName}/jobs", handleListProjectJobs(db))
	api.HandleFunc("GET /v1/projects/{projectName}/workflows", handleListWorkflowDefinitions(db))
	api.HandleFunc("GET /v1/projects/{projectName}/workflows/{workflowName}", handleGetWorkflowDefinition(db))
	api.HandleFunc("GET /v1/projects/{projectName}/workflow-runs", handleListWorkflowRuns(db))
	api.HandleFunc("GET /v1/projects/{projectName}/workflow-runs/{runID}", handleGetWorkflowRun(db))
	api.HandleFunc("GET /v1/projects/{projectName}/workflow-runs/{runID}/logs", handleGetWorkflowRunLogs(db, cfg.DataDir))
	api.HandleFunc("GET /v1/jobs/{jobID}", handleGetJob(db))
	api.HandleFunc("GET /v1/jobs/{jobID}/logs", handleGetJobLogs(db, cfg.DataDir))
	api.HandleFunc("GET /v1/projects/{projectName}/env", handleListProjectEnvironment(projectConfigStore{db: db}))
	api.HandleFunc("GET /v1/projects/{projectName}/tokens", handleProjectTokens(db))
	api.HandleFunc("GET /v1/registry/credentials", handleListRegistryCredentials(registryCredentialStore{db: db}))
	api.HandleFunc("POST /v1/recovery/verify", func(w http.ResponseWriter, r *http.Request) {
		if err := verifyRecovery(r.Context(), cfg.DataDir, db); err != nil {
			writeJSONError(w, 409, "recovery_verification_failed", "database integrity or secret-key verification failed")
			return
		}
		writeJSON(w, 200, map[string]bool{"integrity": true, "foreignKeys": true, "secretsDecryptable": true})
	})
	api.HandleFunc("POST /v1/recovery/disable-schedules", requireCriticalReauth(cfg, db, "recovery.disable_schedules.authorized", func(w http.ResponseWriter, r *http.Request) {
		if _, err := db.ExecContext(r.Context(), `UPDATE workflows SET enabled = 0, updated_at = ? WHERE deleted_at IS NULL`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			writeJSONError(w, 500, "recovery_failed", "cannot disable schedules")
			return
		}
		writeJSON(w, 200, map[string]bool{"schedulesDisabled": true})
	}))
	api.HandleFunc("POST /v1/recovery/release", requireCriticalReauth(cfg, db, "recovery.release.authorized", func(w http.ResponseWriter, r *http.Request) {
		if err := verifyRecovery(r.Context(), cfg.DataDir, db); err != nil {
			writeJSONError(w, 409, "recovery_verification_failed", "database integrity or secret-key verification failed")
			return
		}
		result, err := db.ExecContext(r.Context(), `UPDATE recovery_state SET held = 0 WHERE id = 1
AND NOT EXISTS (SELECT 1 FROM workflows WHERE enabled = 1 AND deleted_at IS NULL)
AND NOT EXISTS (SELECT 1 FROM jobs WHERE status NOT IN ('succeeded','failed'))
AND NOT EXISTS (SELECT 1 FROM workflow_runs WHERE status NOT IN ('succeeded','failed','skipped','canceled','timed_out'))`)
		if err != nil {
			writeJSONError(w, 500, "recovery_failed", "cannot release recovery hold")
			return
		}
		count, err := result.RowsAffected()
		if err != nil || count != 1 {
			writeJSONError(w, 409, "recovery_not_quiescent", "disable all workflows and resolve unfinished work before release")
			return
		}
		writeJSON(w, 200, map[string]bool{"restartRequired": true, "executionDisabled": true})
	}))
	api.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSONError(w, 503, "recovery_hold", "Brain recovery hold; execution is disabled")
	})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		writeJSONError(w, 503, "recovery_hold", "Brain recovery hold; execution is disabled")
	})
	mux.Handle("/", authMiddleware(cfg, db, api))
	return withRequestBodyBounds(api, withAuthLimiter(&authLimiter{now: time.Now}, withCredentialHeaderBounds(mux)), requestBodyReadTimeout)
}

func verifyRecovery(ctx context.Context, dataDir string, db *sql.DB) error {
	var integrity string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		return errors.New("database integrity check failed")
	}
	rows, err := db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return err
	}
	invalid := rows.Next()
	err = rows.Err()
	rows.Close()
	if err != nil || invalid {
		return errors.New("database foreign key check failed")
	}
	// Never generate a replacement key during recovery of an existing installation.
	var key []byte
	if value := strings.TrimSpace(os.Getenv(secretsKeyEnv)); value != "" {
		key, err = parseSecretKey(value)
	} else {
		var contents []byte
		info, statErr := os.Lstat(secretKeyPath(dataDir))
		if statErr != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return errors.New("restore key must be a private regular file")
		}
		contents, err = os.ReadFile(secretKeyPath(dataDir))
		if err == nil {
			key, err = parseSecretKey(string(contents))
		}
	}
	if err != nil {
		return fmt.Errorf("restore key unavailable: %w", err)
	}
	rows, err = db.QueryContext(ctx, `SELECT value FROM project_config_entries WHERE is_secret = 1
UNION ALL SELECT encrypted_password FROM registry_credentials
UNION ALL SELECT encrypted_password FROM project_pocketbase_credentials`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var encrypted string
		if err := rows.Scan(&encrypted); err != nil {
			return err
		}
		if _, err := (secretCipher{key: key}).Decrypt(encrypted); err != nil {
			return errors.New("restored secret cannot be decrypted")
		}
	}
	return rows.Err()
}
