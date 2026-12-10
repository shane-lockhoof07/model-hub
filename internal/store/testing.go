package store

import (
	"context"
	"errors"
	"strings"
)

// ResetForTests empties every table. It refuses a database whose name
// doesn't contain "test" or isn't "ci", so a mistyped TEST_DATABASE_URL
// can't wipe real data.
func ResetForTests(ctx context.Context, s *Store) error {
	var name string
	if err := s.db.QueryRowContext(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		return err
	}
	if !strings.Contains(name, "test") && name != "ci" {
		return errors.New("refusing to reset database " + name + ": not a test database")
	}
	_, err := s.db.ExecContext(ctx, `TRUNCATE actions, jobs, apps RESTART IDENTITY CASCADE`)
	return err
}

// ExecForTests runs a statement, for tests that need to move the clock
// (back-date a row).
func (s *Store) ExecForTests(ctx context.Context, q string, args ...any) error {
	_, err := s.db.ExecContext(ctx, q, args...)
	return err
}

// QueryRowForTests reads one row, for tests that check what is stored.
func (s *Store) QueryRowForTests(ctx context.Context, q string, args []any, dest ...any) error {
	return s.db.QueryRowContext(ctx, q, args...).Scan(dest...)
}
