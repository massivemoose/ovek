package main

import (
	"context"
	"crypto/sha256"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func recoveryFixture(t *testing.T, dir string) string {
	t.Helper()
	db, err := openBrainDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cipher, err := loadSecretCipher(dir)
	if err != nil {
		t.Fatal(err)
	}
	key, err := bootstrapAdminUser(db, "restore-owner", "Restore-fixture-password-123!")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newProjectConfigStore(db, cipher).SetEnvironmentEntry(context.Background(), "restore-fixture", "TEST_SECRET", "synthetic-secret", true, "fixture"); err != nil {
		t.Fatal(err)
	}
	if _, err := newRegistryCredentialStore(db, cipher).Upsert(context.Background(), "registry.example.test", "fixture", "synthetic-registry-password", "fixture"); err != nil {
		t.Fatal(err)
	}
	if _, err := upsertWorkflowDefinition(context.Background(), db, workflowDefinition{ProjectName: "restore-fixture", Name: "never-run", SourceImageRef: "example.invalid/never:run", Schedule: "* * * * *", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := createWorkflowRunRecord(context.Background(), db, workflowRun{ProjectName: "restore-fixture", WorkflowName: "never-run", TriggerType: workflowRunTriggerManual, Status: workflowRunStatusSucceeded, SourceImageRef: "example.invalid/never:run"}); err != nil {
		t.Fatal(err)
	}
	if held, err := requireRecovery(context.Background(), db, true); err != nil || !held {
		t.Fatalf("enter recovery: held=%v err=%v", held, err)
	}
	return key
}

func TestRecoveryColdCopyRequiresOwnerKeyAndExplicitRelease(t *testing.T) {
	t.Setenv(secretsKeyEnv, "")
	source := t.TempDir()
	key := recoveryFixture(t, source)
	original, err := os.ReadFile(filepath.Join(source, databaseFileName))
	if err != nil {
		t.Fatal(err)
	}
	restored := t.TempDir()
	err = filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		target := filepath.Join(restored, relative)
		if entry.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, contents, info.Mode().Perm())
	})
	if err != nil {
		t.Fatal(err)
	}
	db, err := openBrainDB(restored)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if held, err := requireRecovery(context.Background(), db, false); err != nil || !held {
		t.Fatalf("copied database lost durable hold: held=%v err=%v", held, err)
	}
	handler := newRecoveryHandler(config{AuthMode: authModeProd, DataDir: restored}, db)
	request := func(path, method, auth string, want int) {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set(headerAPIKey, auth)
		if method == "POST" && (strings.HasSuffix(path, "/release") || strings.HasSuffix(path, "/disable-schedules")) && auth != "" {
			principal, err := validateAPIKey(r.Context(), db, auth)
			if err != nil {
				t.Fatal(err)
			}
			token, _, err := issueReauthToken(r.Context(), db, principal, "Restore-fixture-password-123!")
			if err != nil {
				t.Fatal(err)
			}
			r.Header.Set(headerReauthToken, token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, w.Code, want, w.Body.String())
		}
	}
	request("/v1/recovery", "GET", "", 401)
	request("/v1/recovery", "GET", key, 200)
	request("/v1/projects/restore-fixture/workflows", "GET", key, 200)
	request("/v1/projects/restore-fixture/workflow-runs", "GET", key, 200)
	request("/readyz", "GET", "", 503)
	request("/v1/recovery/verify", "POST", key, 200)
	if err := os.Chmod(secretKeyPath(restored), 0o644); err != nil {
		t.Fatal(err)
	}
	request("/v1/recovery/verify", "POST", key, 409)
	if err := os.Chmod(secretKeyPath(restored), 0o600); err != nil {
		t.Fatal(err)
	}
	request("/v1/projects/restore-fixture/runs", "POST", key, 503)
	request("/v1/projects/restore-fixture/runtime/start", "POST", key, 503)
	request("/v1/projects/restore-fixture/pocketbase/init", "POST", key, 503)
	request("/v1/recovery/release", "POST", key, 409)
	request("/v1/recovery/disable-schedules", "POST", key, 200)
	t.Setenv(secretsKeyEnv, strings.Repeat("x", 32))
	request("/v1/recovery/verify", "POST", key, 409)
	request("/v1/recovery/release", "POST", key, 409)
	t.Setenv(secretsKeyEnv, "")
	masterKey, err := os.ReadFile(secretKeyPath(restored))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(secretKeyPath(restored)); err != nil {
		t.Fatal(err)
	}
	request("/v1/recovery/verify", "POST", key, 409)
	if _, err := os.Stat(secretKeyPath(restored)); !os.IsNotExist(err) {
		t.Fatal("recovery generated a replacement master key")
	}
	if err := os.WriteFile(secretKeyPath(restored), masterKey, 0o600); err != nil {
		t.Fatal(err)
	}
	request("/v1/recovery/release", "POST", key, 200)
	request("/v1/projects/restore-fixture/runs", "POST", key, 503)
	if held, err := requireRecovery(context.Background(), db, false); err != nil || held {
		t.Fatalf("explicit release not persisted: held=%v err=%v", held, err)
	}
	unchanged, err := os.ReadFile(filepath.Join(source, databaseFileName))
	if err != nil || sha256.Sum256(original) != sha256.Sum256(unchanged) {
		t.Fatal("restore mutated original backup")
	}
}

func TestRecoveryStorageRejectsAllAdmissionsAndBusyRelease(t *testing.T) {
	t.Setenv(secretsKeyEnv, "")
	dir := t.TempDir()
	recoveryFixture(t, dir)
	db, err := openBrainDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := createQueuedDeploymentJob(db, "restore-fixture", "https://example.test/repo"); err == nil || !strings.Contains(err.Error(), "recovery hold") {
		t.Fatalf("deployment bypassed hold: %v", err)
	}
	if _, err := createScheduledWorkflowRun(context.Background(), db, "restore-fixture", "never-run"); err == nil || !strings.Contains(err.Error(), "recovery hold") {
		t.Fatalf("cron bypassed hold: %v", err)
	}
	if _, err := createQueuedWorkflowRun(context.Background(), db, "restore-fixture", "never-run", workflowRunTriggerAPI); err == nil || !strings.Contains(err.Error(), "recovery hold") {
		t.Fatalf("API bypassed hold: %v", err)
	}
	// An interrupted snapshot must stay held; do not rewrite unfinished work as success.
	if _, err := db.Exec(`UPDATE workflows SET enabled=0; UPDATE workflow_runs SET status='running'`); err != nil {
		t.Fatal(err)
	}
	h := newRecoveryHandler(config{BrainAPIKey: "fixture", DataDir: dir}, db)
	r := httptest.NewRequest("POST", "/v1/recovery/release", nil)
	r.Header.Set(headerAPIKey, "fixture")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusConflict {
		t.Fatalf("unfinished work released: %d %s", w.Code, w.Body.String())
	}
}
