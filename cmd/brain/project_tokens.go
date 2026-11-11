package main

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/massivemoose/ovek/internal/brainapi"
)

const headerProjectToken = "X-Ovek-Project-Token"

var errInvalidProjectToken = errors.New("invalid project token")
var errProjectTokenNotFound = errors.New("project token not found")
var errInvalidProjectTokenRequest = errors.New("invalid project token request")

func createProjectToken(ctx context.Context, db *sql.DB, project string, request brainapi.CreateProjectTokenRequest, actor string) (brainapi.CreateProjectTokenResponse, error) {
	var response brainapi.CreateProjectTokenResponse
	label := strings.TrimSpace(request.Label)
	if label == "" || len(label) > maxLabelBytes {
		return response, fmt.Errorf("%w: label must contain 1 to 256 bytes", errInvalidProjectTokenRequest)
	}
	scopes, err := brainapi.NormalizeProjectTokenScopes(request.Scopes)
	if err != nil {
		return response, fmt.Errorf("%w: %v", errInvalidProjectTokenRequest, err)
	}
	token, id, hash, err := newOpaqueCredential("pat")
	if err != nil {
		return response, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return response, err
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM projects WHERE name=?", project).Scan(&exists); err != nil {
		return response, err
	}
	if exists == 0 {
		return response, sql.ErrNoRows
	}
	data, _ := json.Marshal(scopes)
	if _, err := tx.ExecContext(ctx, `INSERT INTO project_tokens(id,project_name,label,scopes_json,token_hash,created_at) VALUES(?,?,?,?,?,?)`, id, project, label, string(data), hash, now); err != nil {
		return response, err
	}
	if err := insertAuditLogTx(tx, auditLogRecord{EventType: "project.token.created", ProjectName: sql.NullString{String: project, Valid: true}, DetailsJSON: mustDetailsJSON(map[string]any{"token_id": id, "scopes": scopes, "actor": actor}), CreatedAt: now}); err != nil {
		return response, err
	}
	if err := tx.Commit(); err != nil {
		return response, err
	}
	return brainapi.CreateProjectTokenResponse{ProjectTokenSummary: brainapi.ProjectTokenSummary{ID: id, ProjectName: project, Label: label, Scopes: scopes, CreatedAt: now}, Token: token}, nil
}

func listProjectTokens(ctx context.Context, db *sql.DB, project string) ([]brainapi.ProjectTokenSummary, error) {
	exists, err := projectExists(db, project)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, sql.ErrNoRows
	}
	rows, err := db.QueryContext(ctx, `SELECT id,project_name,label,scopes_json,created_at,last_used_at,revoked_at FROM project_tokens WHERE project_name=? ORDER BY created_at DESC`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []brainapi.ProjectTokenSummary{}
	for rows.Next() {
		var t brainapi.ProjectTokenSummary
		var scopes string
		var used, revoked sql.NullString
		if err := rows.Scan(&t.ID, &t.ProjectName, &t.Label, &scopes, &t.CreatedAt, &used, &revoked); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(scopes), &t.Scopes); err != nil {
			return nil, err
		}
		t.LastUsedAt = used.String
		t.RevokedAt = revoked.String
		result = append(result, t)
	}
	return result, rows.Err()
}

func revokeProjectToken(ctx context.Context, db *sql.DB, project, id, actor string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	r, err := tx.ExecContext(ctx, `UPDATE project_tokens SET revoked_at=? WHERE id=? AND project_name=? AND revoked_at IS NULL`, now, id, project)
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return errProjectTokenNotFound
	}
	if err := insertAuditLogTx(tx, auditLogRecord{EventType: "project.token.revoked", ProjectName: sql.NullString{String: project, Valid: true}, DetailsJSON: mustDetailsJSON(map[string]string{"token_id": id, "actor": actor}), CreatedAt: now}); err != nil {
		return err
	}
	return tx.Commit()
}

// Used again inside queue admission so revocation cannot be bypassed by a retry.
func projectTokenPermission(ctx context.Context, q workflowQueryer, project, id, scope string) (string, error) {
	var hash, data string
	var revoked sql.NullString
	err := q.QueryRowContext(ctx, `SELECT token_hash,scopes_json,revoked_at FROM project_tokens WHERE id=? AND project_name=?`, id, project).Scan(&hash, &data, &revoked)
	if errors.Is(err, sql.ErrNoRows) || revoked.Valid {
		return "", errInvalidProjectToken
	}
	if err != nil {
		return "", err
	}
	var scopes []string
	if err := json.Unmarshal([]byte(data), &scopes); err != nil {
		return "", err
	}
	for _, s := range scopes {
		if s == scope {
			return hash, nil
		}
	}
	return "", errInvalidProjectToken
}

func validateProjectToken(ctx context.Context, db *sql.DB, project, scope, plaintext string) (string, error) {
	id, hash, err := parseOpaqueCredential("pat", plaintext)
	if err != nil {
		return "", errInvalidProjectToken
	}
	recorded, err := projectTokenPermission(ctx, db, project, id, scope)
	if err != nil {
		return "", err
	}
	if subtle.ConstantTimeCompare([]byte(hash), []byte(recorded)) != 1 {
		return "", errInvalidProjectToken
	}
	if _, err := db.ExecContext(ctx, `UPDATE project_tokens SET last_used_at=? WHERE id=? AND revoked_at IS NULL`, time.Now().UTC().Format(time.RFC3339Nano), id); err != nil {
		return "", err
	}
	return id, nil
}
