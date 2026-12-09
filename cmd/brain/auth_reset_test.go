package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOwnerPasswordReset(t *testing.T) {
	t.Setenv(secretsKeyEnv, "")
	ctx := context.Background()
	const oldPassword = "Restore-fixture-password-123!"
	const newPassword = "Replacement-fixture-password-456!"
	dir := t.TempDir()
	if err := resetOwnerPassword(ctx, dir, strings.NewReader(newPassword)); err == nil {
		t.Fatal("reset succeeded without an existing database")
	}
	if _, err := os.Stat(filepath.Join(dir, databaseFileName)); !os.IsNotExist(err) {
		t.Fatal("reset created a database")
	}
	key := recoveryFixture(t, dir)
	masterKey, err := os.ReadFile(secretKeyPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	db, err := openBrainDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE workflows SET enabled = 0"); err != nil {
		t.Fatal(err)
	}
	principal, err := validateAPIKey(ctx, db, key)
	if err != nil {
		t.Fatal(err)
	}
	oldToken, _, err := issueReauthToken(ctx, db, principal, oldPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := resetOwnerPassword(ctx, dir, strings.NewReader("too short\n")); !errors.Is(err, errPasswordPolicy) {
		t.Fatalf("weak password: %v", err)
	}
	if err := resetOwnerPassword(ctx, dir, strings.NewReader(newPassword+"\n")); err != nil {
		t.Fatal(err)
	}
	db, err = openBrainDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := validateAPIKey(ctx, db, key); err != nil {
		t.Fatalf("existing API key: %v", err)
	}
	if _, _, err := issueReauthToken(ctx, db, principal, oldPassword); !errors.Is(err, errInvalidPassword) {
		t.Fatalf("old password: %v", err)
	}
	if err := requireReauthToken(ctx, db, principal, oldToken, reauthScopeCriticalMutation); !errors.Is(err, errReauthRequired) {
		t.Fatalf("old reauth token: %v", err)
	}
	newToken, _, err := issueReauthToken(ctx, db, principal, newPassword)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/recovery/disable-schedules", nil)
	request.Header.Set(headerAPIKey, key)
	request.Header.Set(headerReauthToken, newToken)
	response := httptest.NewRecorder()
	newRecoveryHandler(config{AuthMode: authModeProd, DataDir: dir}, db).ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("new reauth token rejected for owner operation: %d", response.Code)
	}
	if err := verifyRecovery(ctx, dir, db); err != nil {
		t.Fatalf("restored data/keys: %v", err)
	}
	if after, err := os.ReadFile(secretKeyPath(dir)); err != nil || !bytes.Equal(after, masterKey) {
		t.Fatal("reset changed the encryption key")
	}
	for query, want := range map[string]int{
		"SELECT COUNT(*) FROM workflows WHERE enabled = 1":                                                0,
		"SELECT COUNT(*) FROM workflow_runs":                                                              1,
		"SELECT COUNT(*) FROM recovery_state WHERE held = 1":                                              1,
		"SELECT COUNT(*) FROM audit_logs WHERE event_type = 'auth.password_reset' AND api_key_id IS NULL": 1,
	} {
		if got := queryCount(t, db, query); got != want {
			t.Fatalf("%s: got %d, want %d", query, got, want)
		}
	}
}
