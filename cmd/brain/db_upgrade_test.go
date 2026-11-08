package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

// Keep the historical schema fixed so new migrations are exercised on real rows.
func createV9BrainFixture(t *testing.T) string {
	t.Helper()
	dataDir := t.TempDir()
	fixture, err := os.ReadFile("testdata/brain-v9.sql")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dataDir, databaseFileName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(fixture)); err != nil {
		t.Fatal(err)
	}
	assertMigrationRecorded(t, db, 9)
	return dataDir
}

func TestOpenBrainDBPreservesPopulatedV9Fixture(t *testing.T) {
	dataDir := createV9BrainFixture(t)
	for attempt := 0; attempt < 2; attempt++ {
		db, err := openBrainDB(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		// Inspect the same data after upgrading and after reopening the upgraded DB.
		assertTextValue(t, db, "projects", "database_mode", "name = 'fixture-app'", "pocketbase")
		assertTextValue(t, db, "projects", "settings_version", "name = 'fixture-app'", "1")
		assertTextValue(t, db, "projects", "current_deployment_id", "name = 'fixture-app'", "fixture-deploy")
		assertTextValue(t, db, "deployments", "config_revision_id", "id = 'fixture-deploy'", "fixture-config")
		assertTextValue(t, db, "jobs", "source_ref", "id = 'fixture-deploy'", "registry.example.invalid/app:v1")
		assertTextValue(t, db, "project_config_entries", "value", "name = 'EXAMPLE'", "synthetic-value")
		assertTextValue(t, db, "project_pocketbase_credentials", "encrypted_password", "project_name = 'fixture-app'", "synthetic-encrypted-password")
		assertTextValue(t, db, "registry_credentials", "encrypted_password", "registry_host = 'registry.example.invalid'", "synthetic-encrypted-password")
		assertTextValue(t, db, "workflows", "schedule", "name = 'daily'", "0 12 * * *")
		assertTextValue(t, db, "workflow_trigger_tokens", "token_hash", "id = 'fixture-token'", "synthetic-unusable-hash")
		assertTextValue(t, db, "workflow_runs", "payload_json", "id = 'fixture-queued'", `{"synthetic":true}`)
		assertTextValue(t, db, "workflow_runs", "idempotency_key", "id = 'fixture-queued'", "fixture-idempotency")
		assertTextValue(t, db, "workflow_runs", "status", "id = 'fixture-queued'", "queued")
		assertTextValue(t, db, "workflow_runs", "log_path", "id = 'fixture-succeeded'", "/synthetic/workflow-logs/fixture-succeeded.log")
		assertTextValue(t, db, "workflow_runs", "status", "id = 'fixture-succeeded'", "succeeded")
		for _, migration := range migrations {
			assertMigrationRecorded(t, db, migration.version)
		}
		rows, err := db.Query("PRAGMA foreign_key_check")
		if err != nil {
			t.Fatal(err)
		}
		if rows.Next() {
			t.Fatal("upgrade left a foreign-key violation")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
