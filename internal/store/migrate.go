package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// migrationAdvisoryLockID is a fixed 64-bit advisory lock key ("GRAFTMIG")
// serializing schema migrations across concurrent API/worker replicas.
const migrationAdvisoryLockID int64 = 0x47524146544d4947

const (
	migrationUnlockTimeout = 5 * time.Second
	migrationCloseTimeout  = 1 * time.Second
)

// Migration represents a single embedded SQL migration file.
type Migration struct {
	Version string
	Prefix  int
	Name    string
	SQL     string
}

// LoadMigrations parses and orders embedded SQL migrations from internal/store/migrations.
func LoadMigrations() ([]Migration, error) {
	return loadMigrationsFromFS(migrationsFS, "migrations")
}

func loadMigrationsFromFS(fsys fs.FS, dir string) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("read migrations directory: %w", err)
	}

	migrations := make([]Migration, 0, len(entries))
	seenPrefixes := make(map[int]string, len(entries))

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		filename := entry.Name()
		if !strings.HasSuffix(filename, ".sql") {
			continue
		}

		prefix, name, err := parseMigrationFilename(filename)
		if err != nil {
			return nil, err
		}
		if prev, exists := seenPrefixes[prefix]; exists {
			return nil, fmt.Errorf("duplicate migration sequence %04d: %q and %q", prefix, prev, filename)
		}
		seenPrefixes[prefix] = filename

		raw, err := fs.ReadFile(fsys, dir+"/"+filename)
		if err != nil {
			return nil, fmt.Errorf("read migration %q: %w", filename, err)
		}
		sqlText := strings.TrimSpace(string(raw))
		if sqlText == "" {
			return nil, fmt.Errorf("migration %q is empty", filename)
		}

		migrations = append(migrations, Migration{
			Version: filename,
			Prefix:  prefix,
			Name:    name,
			SQL:     sqlText,
		})
	}

	if len(migrations) == 0 {
		return nil, errors.New("no embedded SQL migrations found")
	}

	sort.Slice(migrations, func(i, j int) bool {
		if migrations[i].Prefix != migrations[j].Prefix {
			return migrations[i].Prefix < migrations[j].Prefix
		}
		return migrations[i].Version < migrations[j].Version
	})

	return migrations, nil
}

func parseMigrationFilename(filename string) (int, string, error) {
	base := strings.TrimSuffix(filename, ".sql")
	parts := strings.SplitN(base, "_", 2)
	if len(parts) != 2 || parts[0] == "" || strings.TrimSpace(parts[1]) == "" {
		return 0, "", fmt.Errorf("invalid migration filename %q: expected NNNN_description.sql", filename)
	}
	for i := 0; i < len(parts[0]); i++ {
		if parts[0][i] < '0' || parts[0][i] > '9' {
			return 0, "", fmt.Errorf("invalid migration sequence prefix in %q", filename)
		}
	}
	prefix, err := strconv.Atoi(parts[0])
	if err != nil || prefix <= 0 {
		return 0, "", fmt.Errorf("invalid migration sequence prefix in %q", filename)
	}
	return prefix, parts[1], nil
}

// Migrate applies all pending embedded SQL migrations idempotently under a
// PostgreSQL session advisory lock, running one transaction per migration.
func (s *Store) Migrate(ctx context.Context) (retErr error) {
	if s == nil || s.pool == nil {
		return fmt.Errorf("%w: store is not initialized", ErrInvalidInput)
	}
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidInput)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("migrate context error: %w", err)
	}

	migrations, err := LoadMigrations()
	if err != nil {
		return fmt.Errorf("load embedded migrations: %w", err)
	}

	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", s.sanitizeErr(err))
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationAdvisoryLockID); err != nil {
		return fmt.Errorf("acquire migration advisory lock: %w", s.sanitizeErr(err))
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), migrationUnlockTimeout)
		defer cancel()

		var unlocked bool
		if unlockErr := conn.QueryRow(unlockCtx, "SELECT pg_advisory_unlock($1)", migrationAdvisoryLockID).Scan(&unlocked); unlockErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("release migration advisory lock: %w", s.sanitizeErr(unlockErr)))
		} else if !unlocked {
			retErr = errors.Join(retErr, errors.New("release migration advisory lock: lock was not held"))
		}

		// Always close the dedicated migration connection so session state never returns to the pool.
		closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(ctx), migrationCloseTimeout)
		defer closeCancel()
		_ = conn.Conn().Close(closeCtx)
	}()

	const createMigrationsTable = `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version TEXT PRIMARY KEY,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
);`
	if _, err := conn.Exec(ctx, createMigrationsTable); err != nil {
		return fmt.Errorf("ensure schema_migrations table: %w", s.sanitizeErr(err))
	}

	applied, err := loadAppliedMigrations(ctx, conn)
	if err != nil {
		return s.sanitizeErr(err)
	}

	for _, m := range migrations {
		if applied[m.Version] {
			continue
		}
		if err := applyMigration(ctx, conn, m); err != nil {
			return s.sanitizeErr(err)
		}
	}

	return nil
}

func loadAppliedMigrations(ctx context.Context, conn interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}) (map[string]bool, error) {
	rows, err := conn.Query(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return nil, fmt.Errorf("query applied migrations: %w", err)
	}
	defer rows.Close()

	applied := make(map[string]bool)
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return nil, fmt.Errorf("scan applied migration version: %w", err)
		}
		applied[version] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate applied migrations: %w", err)
	}
	return applied, nil
}

func applyMigration(ctx context.Context, conn interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}, m Migration) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin migration %s: %w", m.Version, err)
	}
	committed := false
	defer rollbackTx(ctx, tx, &committed)

	if _, err := tx.Exec(ctx, m.SQL, pgx.QueryExecModeSimpleProtocol); err != nil {
		return fmt.Errorf("execute migration %s: %w", m.Version, err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version) VALUES ($1)", m.Version); err != nil {
		return fmt.Errorf("record migration %s: %w", m.Version, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit migration %s: %w", m.Version, err)
	}
	committed = true
	return nil
}
