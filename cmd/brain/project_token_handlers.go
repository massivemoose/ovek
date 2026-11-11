package main

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/massivemoose/ovek/internal/brainapi"
)

func handleProjectTokens(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		project, ok := validateWorkflowProjectPath(w, r)
		if !ok {
			return
		}
		switch r.Method {
		case http.MethodGet:
			tokens, err := listProjectTokens(r.Context(), db, project)
			if projectTokenError(w, err) {
				return
			}
			writeJSON(w, http.StatusOK, tokens)
		case http.MethodPost:
			var request brainapi.CreateProjectTokenRequest
			if err := decodeJSONRequest(w, r, &request, maxJSONRequestBytes, false); err != nil {
				writeJSONError(w, 400, errorCodeInvalidRequestBody, "invalid request body")
				return
			}
			token, err := createProjectToken(r.Context(), db, project, request, requestActor(r))
			if projectTokenError(w, err) {
				return
			}
			writeJSON(w, http.StatusCreated, token)
		case http.MethodDelete:
			if projectTokenError(w, revokeProjectToken(r.Context(), db, project, strings.TrimSpace(r.PathValue("tokenID")), requestActor(r))) {
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}
}

func projectTokenError(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeJSONError(w, 404, errorCodeProjectNotFound, "project not found")
	case errors.Is(err, errProjectTokenNotFound):
		writeJSONError(w, 404, "project_token_not_found", "project token not found")
	case errors.Is(err, errInvalidProjectTokenRequest):
		writeJSONError(w, 400, "invalid_project_token", err.Error())
	default:
		writeJSONError(w, 500, "project_token_failed", "project token operation failed")
	}
	return true
}

func authenticateProjectToken(w http.ResponseWriter, r *http.Request, db *sql.DB, project, scope string) (string, bool) {
	attempt, allowed := beginAuthAttempt(w, r)
	if !allowed {
		return "", false
	}
	defer attempt.finish(false)
	id, err := validateProjectToken(r.Context(), db, project, scope, r.Header.Get(headerProjectToken))
	if err != nil {
		if errors.Is(err, errInvalidProjectToken) {
			attempt.finish(true)
			_ = insertAuditLog(r.Context(), db, auditLogRecord{EventType: "auth.project_token_rejected", DetailsJSON: mustDetailsJSON(map[string]string{"reason": "invalid_or_disallowed"})})
			writeJSONError(w, 401, errorCodeUnauthorized, "unauthorized")
		} else {
			writeJSONError(w, 500, errorCodeUnauthorized, "unauthorized")
		}
		return "", false
	}
	return id, true
}

func workflowReadAuth(cfg config, db *sql.DB, next http.Handler) http.Handler {
	owner := authMiddleware(cfg, db, next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values(headerProjectToken)) == 0 {
			owner.ServeHTTP(w, r)
			return
		}
		project, ok := validateWorkflowProjectPath(w, r)
		if !ok {
			return
		}
		if _, ok := authenticateProjectToken(w, r, db, project, "workflow:read"); !ok {
			return
		}
		next.ServeHTTP(w, r)
	})
}
