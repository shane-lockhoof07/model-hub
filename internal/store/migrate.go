package store

import (
	"database/sql"
	"embed"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
)

// Migrations are embedded in the binary rather than read from a path at
// runtime. The image carries only the compiled binary, so a directory of .sql
// files beside it would have to be added to the image and kept in sync; embed
// makes the schema and the code that expects it one artifact.
//
//go:embed migrations/*.sql
var migrationFS embed.FS

// schemaMigrations records what has been applied. A ledger lets a migration be anything (a backfill, a data fix),
// not only idempotent DDL.
const schemaMigrationsDDL = `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version     INT PRIMARY KEY,
    name        TEXT NOT NULL,
    applied_at  TIMESTAMPTZ NOT NULL DEFAULT now()
)`

type migration struct {
	version int
	name    string
	sql     string
}

// Migrate applies every migration newer than what the database records.
//
// Each one runs inside its own transaction together with the ledger insert, so
// a failure half way through a file leaves neither the partial schema nor a
// row claiming it succeeded. Postgres supports transactional DDL, which is
// what makes that possible.
//
// Versions this build doesn't know are left alone: after a failed update the
// previous version runs on a database the new one has changed. So a migration
// must leave the previous release working: add first, and remove or rename in
// a later release. .github/older-version.sh checks it before every release.
func Migrate(conn *sql.DB) error {
	if _, err := conn.Exec(schemaMigrationsDDL); err != nil {
		return fmt.Errorf("creating schema_migrations: %w", err)
	}

	applied, err := appliedVersions(conn)
	if err != nil {
		return err
	}

	all, err := loadMigrations()
	if err != nil {
		return err
	}

	ran := 0
	for _, m := range all {
		if applied[m.version] {
			continue
		}
		if err := applyOne(conn, m); err != nil {
			return err
		}
		log.Printf("db: applied migration %03d_%s", m.version, m.name)
		ran++
	}

	if ran == 0 {
		log.Printf("db: schema up to date (%d migration(s))", len(all))
	}
	return nil
}

func applyOne(conn *sql.DB, m migration) error {
	tx, err := conn.Begin()
	if err != nil {
		return fmt.Errorf("migration %03d: begin: %w", m.version, err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op once committed

	if _, err := tx.Exec(m.sql); err != nil {
		return fmt.Errorf("migration %03d_%s: %w", m.version, m.name, err)
	}
	if _, err := tx.Exec(
		`INSERT INTO schema_migrations (version, name) VALUES ($1, $2)`,
		m.version, m.name,
	); err != nil {
		return fmt.Errorf("migration %03d: recording: %w", m.version, err)
	}
	return tx.Commit()
}

func appliedVersions(conn *sql.DB) (map[int]bool, error) {
	rows, err := conn.Query(`SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, fmt.Errorf("reading schema_migrations: %w", err)
	}
	defer rows.Close()

	out := map[int]bool{}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out[v] = true
	}
	return out, rows.Err()
}

// loadMigrations reads and orders the embedded files. Names are
// NNN_description.sql; the numeric prefix is the version and orders them, so
// 010 sorts after 009 rather than lexically between 001 and 002.
func loadMigrations() ([]migration, error) {
	entries, err := migrationFS.ReadDir("migrations")
	if err != nil {
		return nil, fmt.Errorf("reading embedded migrations: %w", err)
	}

	var out []migration
	seen := map[int]string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		prefix, rest, ok := strings.Cut(strings.TrimSuffix(e.Name(), ".sql"), "_")
		if !ok {
			return nil, fmt.Errorf("migration %q: expected NNN_name.sql", e.Name())
		}
		v, err := strconv.Atoi(prefix)
		if err != nil {
			return nil, fmt.Errorf("migration %q: bad version prefix: %w", e.Name(), err)
		}
		// A duplicate version means two files disagree about what version N
		// is; applying one would permanently mask the other.
		if prev, dup := seen[v]; dup {
			return nil, fmt.Errorf("migrations %q and %q share version %d", prev, e.Name(), v)
		}
		seen[v] = e.Name()

		body, err := migrationFS.ReadFile("migrations/" + e.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, migration{version: v, name: rest, sql: string(body)})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	return out, nil
}
