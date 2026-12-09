package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

// This command is run against the stopped Brain's database, with no listener or runtime.
func resetOwnerPassword(ctx context.Context, dataDir string, stdin io.Reader) error {
	passwordBytes, err := io.ReadAll(io.LimitReader(stdin, maxPasswordBytes+2))
	if err != nil {
		return fmt.Errorf("read new password from stdin: %w", err)
	}
	password := strings.TrimSuffix(string(passwordBytes), "\n")
	if strings.ContainsRune(password, '\n') {
		return errors.New("supply one new password on stdin")
	}
	if err := validateNewPassword(password); err != nil {
		return err
	}
	hash, err := hashPassword(strings.TrimSpace(password))
	if err != nil {
		return err
	}

	// Open only an existing database and leave schema and key handling to normal startup.
	dsn := url.URL{Scheme: "file", Path: filepath.Join(dataDir, databaseFileName), RawQuery: "mode=rw&_pragma=foreign_keys(1)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return fmt.Errorf("open existing Brain database: %w", err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin owner password reset: %w", err)
	}
	defer tx.Rollback()
	var count int
	var ownerID sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT count(*), min(id) FROM admin_users WHERE disabled_at IS NULL`).Scan(&count, &ownerID); err != nil {
		return fmt.Errorf("look up Brain owner: %w", err)
	}
	if count != 1 {
		return errors.New("owner password reset requires exactly one active owner")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if err := updateAdminPasswordTx(ctx, tx, hash, now, auditLogRecord{
		UserID: ownerID, EventType: "auth.password_reset", DetailsJSON: "{}", CreatedAt: now,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit owner password reset: %w", err)
	}
	return nil
}
