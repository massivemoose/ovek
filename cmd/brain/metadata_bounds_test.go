package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCredentialHeaderBoundsRejectBeforeAuthentication(t *testing.T) {
	for _, name := range []string{headerAPIKey, headerReauthToken, headerWorkflowTriggerToken} {
		for _, size := range []int{maxOpaqueCredentialBytes, maxOpaqueCredentialBytes + 1} {
			called := false
			handler := withCredentialHeaderBounds(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			request.Header.Add(name, strings.Repeat("x", size/2))
			request.Header.Add(name, strings.Repeat("x", size-size/2))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if called != (size == maxOpaqueCredentialBytes) {
				t.Fatalf("%s size %d: unexpected handler invocation", name, size)
			}
			if !called && (response.Code != http.StatusUnauthorized || strings.Contains(response.Body.String(), "xxxxx")) {
				t.Fatalf("credential rejection exposed input: %s", response.Body.String())
			}
		}
	}
	if _, _, err := parseOpaqueCredential(credentialPrefixAPIKey, "ovk_id_"+strings.Repeat("x", maxOpaqueCredentialBytes)); !errors.Is(err, errInvalidAPIKey) {
		t.Fatal("oversized credential accepted by parser")
	}
}

func TestMetadataLabelsAndIdempotencyBounds(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	key, err := bootstrapAdminUser(db, "admin", "synthetic-secret-pass")
	if err != nil {
		t.Fatal(err)
	}
	principal, err := validateAPIKey(ctx, db, key)
	if err != nil {
		t.Fatal(err)
	}
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "digest", SourceImageRef: "example/digest:latest", RuntimeImageID: "sha256:test", QueueCap: 2, Enabled: true})
	label := strings.Repeat("é", maxLabelBytes/2)
	if _, err := createLabeledAPIKey(ctx, db, principal, label); err != nil {
		t.Fatal(err)
	}
	if _, err := createWorkflowTriggerToken(ctx, db, "demo-app", "digest", label, "test"); err != nil {
		t.Fatal(err)
	}
	keys := queryCount(t, db, `SELECT COUNT(*) FROM api_keys`)
	tokens := queryCount(t, db, `SELECT COUNT(*) FROM workflow_trigger_tokens`)
	if _, err := createLabeledAPIKey(ctx, db, principal, label+"x"); err == nil {
		t.Fatal("oversized API key label accepted")
	}
	if _, err := createWorkflowTriggerToken(ctx, db, "demo-app", "digest", label+"x", "test"); err == nil {
		t.Fatal("oversized trigger label accepted")
	}
	if queryCount(t, db, `SELECT COUNT(*) FROM api_keys`) != keys || queryCount(t, db, `SELECT COUNT(*) FROM workflow_trigger_tokens`) != tokens {
		t.Fatal("rejected label mutated state")
	}
	options := createWorkflowRunOptions{IdempotencyKey: strings.Repeat("i", maxIdempotencyKeyBytes)}
	run, created, err := createQueuedWorkflowRunWithOptions(ctx, db, "demo-app", "digest", options)
	if err != nil || !created {
		t.Fatalf("boundary key rejected: %v", err)
	}
	duplicate, created, err := createQueuedWorkflowRunWithOptions(ctx, db, "demo-app", "digest", options)
	if err != nil || created || duplicate.ID != run.ID {
		t.Fatalf("idempotency changed: %v", err)
	}
	options.IdempotencyKey += " "
	if _, _, err := createQueuedWorkflowRunWithOptions(ctx, db, "demo-app", "digest", options); !errors.Is(err, errWorkflowIdempotencyKeyTooLong) {
		t.Fatalf("oversized raw key accepted: %v", err)
	}
	if queryCount(t, db, `SELECT COUNT(*) FROM workflow_runs`) != 1 {
		t.Fatal("rejected key mutated state")
	}
}

func TestDiagnosticAndAuditBoundsOmitWholeValue(t *testing.T) {
	value := "sentinel-secret" + strings.Repeat("x", maxDiagnosticBytes)
	if boundedDiagnostic(strings.Repeat("x", maxDiagnosticBytes), maxDiagnosticBytes) != strings.Repeat("x", maxDiagnosticBytes) {
		t.Fatal("boundary diagnostic changed")
	}
	response := httptest.NewRecorder()
	writeJSONError(response, http.StatusBadRequest, errorCodeInvalidRequestBody, value)
	if strings.Contains(response.Body.String(), "sentinel-secret") || response.Body.Len() > maxDiagnosticBytes {
		t.Fatal("oversized public error retained input")
	}
	db := newTestDB(t)
	if err := insertAuditLog(context.Background(), db, auditLogRecord{EventType: "test", DetailsJSON: mustDetailsJSON(map[string]string{"value": value})}); err != nil {
		t.Fatal(err)
	}
	var details string
	if err := db.QueryRow(`SELECT details_json FROM audit_logs WHERE event_type = 'test'`).Scan(&details); err != nil {
		t.Fatal(err)
	}
	if !json.Valid([]byte(details)) || len(details) > maxDiagnosticBytes || strings.Contains(details, "sentinel-secret") {
		t.Fatalf("unsafe audit details: %q", details)
	}
}

func TestWorkflowRunAPIRejectsOversizedIdempotencyKey(t *testing.T) {
	handler, db, _ := newTestWorkflowRunHandler(t, nil)
	seedWorkflowDefinition(t, db, workflowDefinition{ProjectName: "demo-app", Name: "digest", SourceImageRef: "example/digest:latest", RuntimeImageID: "sha256:test", QueueCap: 2, Enabled: true})
	token, _ := mustCreateWorkflowTriggerToken(t, db, "demo-app", "digest", "app")
	request := httptest.NewRequest(http.MethodPost, "/v1/projects/demo-app/workflows/digest/runs", nil)
	request.Header.Set(headerWorkflowTriggerToken, token)
	request.Header.Set(headerIdempotencyKey, strings.Repeat("x", maxIdempotencyKeyBytes+1))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || queryCount(t, db, `SELECT COUNT(*) FROM workflow_runs`) != 0 {
		t.Fatalf("oversized admission key: %d %s", response.Code, response.Body.String())
	}
}

func TestStoredFailureMessagesAreBounded(t *testing.T) {
	db, err := openBrainDB(createV9BrainFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, statement := range []string{`UPDATE jobs SET status = 'running' WHERE id = 'fixture-deploy'`, `UPDATE workflow_runs SET status = 'running' WHERE id = 'fixture-queued'`} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	message := "sentinel-secret" + strings.Repeat("x", maxDiagnosticBytes)
	if err := markJobFailed(db, "fixture-deploy", "2026-11-02T00:00:00Z", message, deploymentResult{}); err != nil {
		t.Fatal(err)
	}
	if err := markWorkflowRunTerminal(db, "fixture-queued", workflowRunStatusFailed, "2026-11-02T00:00:00Z", message, workflowRunResult{}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"jobs", "workflow_runs"} {
		var stored string
		if err := db.QueryRow(`SELECT error_message FROM ` + table + ` WHERE status = 'failed'`).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if len(stored) > maxDiagnosticBytes || strings.Contains(stored, "sentinel-secret") {
			t.Fatalf("unsafe stored failure: %q", stored)
		}
	}
}

func TestOversizedBootstrapUsernameDoesNotCreateOwner(t *testing.T) {
	db := newTestDB(t)
	if _, err := bootstrapAdminUser(db, strings.Repeat("x", maxOwnerUsernameBytes+1), "synthetic-secret-pass"); err == nil {
		t.Fatal("oversized username accepted")
	}
	if queryCount(t, db, `SELECT COUNT(*) FROM admin_users`) != 0 {
		t.Fatal("rejected username created owner")
	}
}
