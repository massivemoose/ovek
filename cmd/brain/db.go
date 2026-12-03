package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

const databaseFileName = "brain.db"

type migration struct {
	version int
	name    string
	upSQL   string
}

var migrations = []migration{
	{
		version: 1,
		name:    "create core state tables",
		upSQL: `
CREATE TABLE projects (
	name TEXT PRIMARY KEY,
	status TEXT NOT NULL,
	current_deployment_id TEXT,
	created_at TEXT NOT NULL
);

CREATE TABLE deployments (
	id TEXT PRIMARY KEY,
	project_name TEXT NOT NULL,
	image_ref TEXT NOT NULL,
	app_container_name TEXT NOT NULL,
	network_name TEXT NOT NULL,
	pb_container_name TEXT NOT NULL,
	status TEXT NOT NULL,
	created_at TEXT NOT NULL,
	FOREIGN KEY (project_name) REFERENCES projects(name)
);

CREATE TABLE jobs (
	id TEXT PRIMARY KEY,
	project_name TEXT NOT NULL,
	repo_url TEXT NOT NULL,
	status TEXT NOT NULL,
	log_path TEXT,
	image_ref TEXT,
	error_message TEXT,
	created_at TEXT NOT NULL,
	started_at TEXT,
	finished_at TEXT,
	FOREIGN KEY (project_name) REFERENCES projects(name)
);
`,
	},
	{
		version: 2,
		name:    "create control plane auth tables",
		upSQL: `
CREATE TABLE admin_users (
	id TEXT PRIMARY KEY,
	username TEXT NOT NULL UNIQUE,
	password_hash TEXT NOT NULL,
	created_at TEXT NOT NULL,
	disabled_at TEXT,
	last_reauth_at TEXT
);

CREATE TABLE api_keys (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL,
	label TEXT NOT NULL,
	key_hash TEXT NOT NULL,
	created_at TEXT NOT NULL,
	last_used_at TEXT,
	revoked_at TEXT,
	FOREIGN KEY (user_id) REFERENCES admin_users(id)
);

CREATE TABLE reauth_tokens (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL,
	api_key_id TEXT NOT NULL,
	token_hash TEXT NOT NULL,
	scope TEXT NOT NULL,
	created_at TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	used_at TEXT,
	revoked_at TEXT,
	FOREIGN KEY (user_id) REFERENCES admin_users(id),
	FOREIGN KEY (api_key_id) REFERENCES api_keys(id)
);

CREATE TABLE audit_logs (
	id TEXT PRIMARY KEY,
	user_id TEXT,
	api_key_id TEXT,
	event_type TEXT NOT NULL,
	project_name TEXT,
	details_json TEXT NOT NULL,
	created_at TEXT NOT NULL,
	FOREIGN KEY (user_id) REFERENCES admin_users(id),
	FOREIGN KEY (api_key_id) REFERENCES api_keys(id)
);
`,
	},
	{
		version: 3,
		name:    "create project environment config tables",
		upSQL: `
CREATE TABLE project_config_revisions (
	id TEXT PRIMARY KEY,
	project_name TEXT NOT NULL,
	created_at TEXT NOT NULL,
	created_by TEXT,
	reason TEXT NOT NULL,
	FOREIGN KEY (project_name) REFERENCES projects(name)
);

CREATE TABLE project_config_entries (
	project_name TEXT NOT NULL,
	revision_id TEXT NOT NULL,
	name TEXT NOT NULL,
	value TEXT NOT NULL,
	is_secret INTEGER NOT NULL,
	created_at TEXT NOT NULL,
	PRIMARY KEY (revision_id, name),
	FOREIGN KEY (project_name) REFERENCES projects(name),
	FOREIGN KEY (revision_id) REFERENCES project_config_revisions(id)
);

CREATE INDEX idx_project_config_revisions_project_created
	ON project_config_revisions(project_name, created_at DESC);

CREATE INDEX idx_project_config_entries_project_revision
	ON project_config_entries(project_name, revision_id);

ALTER TABLE jobs ADD COLUMN config_revision_id TEXT;
ALTER TABLE deployments ADD COLUMN config_revision_id TEXT;
`,
	},
	{
		version: 4,
		name:    "create project pocketbase credential table",
		upSQL: `
CREATE TABLE project_pocketbase_credentials (
	project_name TEXT PRIMARY KEY,
	superuser_email TEXT NOT NULL,
	encrypted_password TEXT NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	FOREIGN KEY (project_name) REFERENCES projects(name)
);
`,
	},
	{
		version: 5,
		name:    "add job phase",
		upSQL: `
ALTER TABLE jobs ADD COLUMN phase TEXT;
`,
	},
	{
		version: 6,
		name:    "add deployment source metadata",
		upSQL: `
ALTER TABLE jobs ADD COLUMN source_type TEXT;
ALTER TABLE jobs ADD COLUMN source_ref TEXT;

UPDATE jobs
   SET source_type = 'repo'
 WHERE source_type IS NULL OR source_type = '';

UPDATE jobs
   SET source_ref = repo_url
 WHERE source_ref IS NULL OR source_ref = '';

ALTER TABLE deployments ADD COLUMN source_type TEXT;
ALTER TABLE deployments ADD COLUMN source_ref TEXT;

UPDATE deployments
   SET source_type = COALESCE((SELECT jobs.source_type FROM jobs WHERE jobs.id = deployments.id), 'repo')
 WHERE source_type IS NULL OR source_type = '';

UPDATE deployments
   SET source_ref = COALESCE((SELECT jobs.source_ref FROM jobs WHERE jobs.id = deployments.id), '')
 WHERE source_ref IS NULL OR source_ref = '';
`,
	},
	{
		version: 7,
		name:    "create registry credential table",
		upSQL: `
CREATE TABLE registry_credentials (
	registry_host TEXT PRIMARY KEY,
	username TEXT NOT NULL,
	encrypted_password TEXT NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
`,
	},
	{
		version: 8,
		name:    "create workflow tables",
		upSQL: `
CREATE TABLE workflows (
	project_name TEXT NOT NULL,
	name TEXT NOT NULL,
	source_image_ref TEXT NOT NULL,
	resolved_repo_digest TEXT,
	runtime_image_id TEXT,
	schedule TEXT,
	queue_cap INTEGER NOT NULL,
	enabled INTEGER NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (project_name, name),
	FOREIGN KEY (project_name) REFERENCES projects(name)
);

CREATE TABLE workflow_runs (
	id TEXT PRIMARY KEY,
	project_name TEXT NOT NULL,
	workflow_name TEXT NOT NULL,
	trigger_type TEXT NOT NULL,
	status TEXT NOT NULL,
	config_revision_id TEXT,
	log_path TEXT,
	source_image_ref TEXT NOT NULL,
	resolved_repo_digest TEXT,
	runtime_image_id TEXT,
	exit_code INTEGER,
	error_message TEXT,
	created_at TEXT NOT NULL,
	started_at TEXT,
	finished_at TEXT,
	FOREIGN KEY (project_name) REFERENCES projects(name),
	FOREIGN KEY (project_name, workflow_name) REFERENCES workflows(project_name, name)
);

CREATE INDEX idx_workflows_project_name
	ON workflows(project_name, name);

CREATE INDEX idx_workflow_runs_project_created
	ON workflow_runs(project_name, created_at DESC);

CREATE INDEX idx_workflow_runs_workflow_status_created
	ON workflow_runs(project_name, workflow_name, status, created_at ASC);
`,
	},
	{
		version: 9,
		name:    "add workflow trigger tokens and run payloads",
		upSQL: `
CREATE TABLE workflow_trigger_tokens (
	id TEXT PRIMARY KEY,
	project_name TEXT NOT NULL,
	workflow_name TEXT NOT NULL,
	label TEXT NOT NULL,
	token_hash TEXT NOT NULL,
	created_at TEXT NOT NULL,
	last_used_at TEXT,
	revoked_at TEXT,
	FOREIGN KEY (project_name, workflow_name) REFERENCES workflows(project_name, name)
);

CREATE INDEX idx_workflow_trigger_tokens_workflow
	ON workflow_trigger_tokens(project_name, workflow_name, created_at DESC);

ALTER TABLE workflow_runs ADD COLUMN payload_json TEXT;
ALTER TABLE workflow_runs ADD COLUMN idempotency_key TEXT;
ALTER TABLE workflow_runs ADD COLUMN trigger_token_id TEXT;

CREATE UNIQUE INDEX idx_workflow_runs_idempotency
	ON workflow_runs(project_name, workflow_name, idempotency_key)
	WHERE idempotency_key IS NOT NULL AND idempotency_key != '';
`,
	},
	{
		version: 10,
		name:    "preserve removed workflow history",
		upSQL:   `ALTER TABLE workflows ADD COLUMN deleted_at TEXT;`,
	},
	{
		version: 11,
		name:    "index durable workflow dispatch",
		upSQL:   `CREATE INDEX idx_workflow_runs_status_created ON workflow_runs(status, created_at, id);`,
	},
	{
		version: 12,
		name:    "index durable deployment dispatch",
		upSQL:   `CREATE INDEX idx_jobs_status_created ON jobs(status, created_at, id);`,
	},
	{version: 13, name: "add project database settings", upSQL: `
ALTER TABLE projects ADD COLUMN database_mode TEXT NOT NULL DEFAULT 'pocketbase' CHECK (database_mode IN ('pocketbase','none'));
ALTER TABLE projects ADD COLUMN settings_version INTEGER NOT NULL DEFAULT 1;
`},
	{version: 14, name: "snapshot workflow execution commands", upSQL: `
ALTER TABLE workflows ADD COLUMN command TEXT;
ALTER TABLE workflows ADD COLUMN args_json TEXT;
ALTER TABLE workflow_runs ADD COLUMN command TEXT;
ALTER TABLE workflow_runs ADD COLUMN args_json TEXT;
`},
	{version: 15, name: "add workflow timezone and execution budget", upSQL: `
ALTER TABLE workflows ADD COLUMN schedule_timezone TEXT NOT NULL DEFAULT 'UTC';
ALTER TABLE workflows ADD COLUMN timeout TEXT;
ALTER TABLE workflow_runs ADD COLUMN timeout TEXT;
UPDATE workflows SET
 schedule_timezone=substr(schedule,instr(schedule,'=')+1,instr(schedule,' ')-instr(schedule,'=')-1),
 schedule=ltrim(substr(schedule,instr(schedule,' ')+1))
 WHERE (substr(schedule,1,8)='CRON_TZ=' OR substr(schedule,1,3)='TZ=') AND instr(schedule,' ')>0;
`},
	{version: 16, name: "add project scoped tokens", upSQL: `
CREATE TABLE project_tokens (
 id TEXT PRIMARY KEY,
 project_name TEXT NOT NULL REFERENCES projects(name),
 label TEXT NOT NULL,
 scopes_json TEXT NOT NULL,
 token_hash TEXT NOT NULL,
 created_at TEXT NOT NULL,
 last_used_at TEXT,
 revoked_at TEXT
);
CREATE INDEX idx_project_tokens_project ON project_tokens(project_name,created_at DESC);
`},
	{version: 17, name: "persist recovery execution hold", upSQL: `
CREATE TABLE recovery_state (
 id INTEGER PRIMARY KEY CHECK (id = 1),
 held INTEGER NOT NULL CHECK (held IN (0, 1))
);
INSERT INTO recovery_state(id, held) VALUES(1, 0);
CREATE TRIGGER recovery_jobs BEFORE INSERT ON jobs
WHEN (SELECT held FROM recovery_state WHERE id = 1) = 1
BEGIN SELECT RAISE(ABORT, 'Brain recovery hold'); END;
CREATE TRIGGER recovery_workflows BEFORE INSERT ON workflow_runs
WHEN (SELECT held FROM recovery_state WHERE id = 1) = 1
BEGIN SELECT RAISE(ABORT, 'Brain recovery hold'); END;
`},
}

func openBrainDB(dataDir string) (*sql.DB, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}

	dbPath := filepath.Join(dataDir, databaseFileName)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("enable foreign keys: %w", err)
	}

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite database: %w", err)
	}

	if err := ensureSchema(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize schema: %w", err)
	}

	return db, nil
}

func ensureSchema(db *sql.DB) error {
	if _, err := db.Exec(`
CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
)
`); err != nil {
		return fmt.Errorf("create schema_migrations table: %w", err)
	}

	for _, migration := range migrations {
		applied, err := hasMigration(db, migration.version)
		if err != nil {
			return err
		}
		if applied {
			continue
		}

		tx, err := db.Begin()
		if err != nil {
			return fmt.Errorf("begin migration %d: %w", migration.version, err)
		}

		if _, err := tx.Exec(migration.upSQL); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration %d: %w", migration.version, err)
		}

		if _, err := tx.Exec(
			"INSERT INTO schema_migrations(version, name) VALUES(?, ?)",
			migration.version,
			migration.name,
		); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %d: %w", migration.version, err)
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %d: %w", migration.version, err)
		}
	}

	return nil
}

func hasMigration(db *sql.DB, version int) (bool, error) {
	var count int
	err := db.QueryRow(
		"SELECT COUNT(1) FROM schema_migrations WHERE version = ?",
		version,
	).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("query migration %d: %w", version, err)
	}

	return count > 0, nil
}
