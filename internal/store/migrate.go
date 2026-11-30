package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
)

// SchemaVersion is the newest schema version this binary can apply. It is the
// value written to PRAGMA user_version and the lower bound used by the
// newer-than-binary refusal.
const SchemaVersion = 12

// migration is one embedded SQL script and the version it installs. The
// optional guard is a SQL expression evaluated before the script: a false
// result skips the statements while still advancing the version cursor.
type migration struct {
	version int
	file    string
	guard   string
}

// migrations lists every script in apply order. The runner uses user_version as
// its cursor, so an already-applied script is never executed again.
var migrations = []migration{
	{version: 1, file: "migrations/001_init.sql"},
	{version: 2, file: "migrations/002_capture.sql"},
	{version: 3, file: "migrations/003_capture_ops.sql"},
	{version: 4, file: "migrations/004_run_status_fix.sql"},
	{version: 5, file: "migrations/005_next_prompt_done.sql"},
	{version: 6, file: "migrations/006_run_steps_v2.sql"},
	{version: 7, file: "migrations/007_result_body.sql"},
	{version: 8, file: "migrations/008_backfill_event_fields.sql"},
	{version: 9, file: "migrations/009_failure_fts.sql"},
	{version: 10, file: "migrations/010_v5_facts.sql"},
	// 011 rebuilds memory_events to admit the "verified" audit type. The
	// guard inspects the stored DDL: a database whose memory_events was
	// created with the verified CHECK already in place (fresh installs read
	// the updated 001) skips the rebuild entirely, keeping the fresh-open
	// cold-start cost of this migration near zero.
	{version: 11, file: "migrations/011_verified_events.sql",
		guard: `SELECT sql NOT LIKE '%verified%' FROM sqlite_master WHERE type = 'table' AND name = 'memory_events'`},
	// 012 admits the probe job kind (V5.1 S3) with the same guard pattern:
	// fresh installs read the updated 001 and skip the rebuild.
	{version: 12, file: "migrations/012_probe_jobs.sql",
		guard: `SELECT sql NOT LIKE '%probe%' FROM sqlite_master WHERE type = 'table' AND name = 'jobs'`},
}

//go:embed migrations/*.sql
var migrationFS embed.FS

// Migrate applies pending migrations to the database at path and returns the
// resulting schema version. A database already at SchemaVersion is left
// untouched (no transaction, no backup); a database that needs work is checked
// with PRAGMA integrity_check first, backed up, then migrated in one
// transaction per version.
func Migrate(ctx context.Context, path string) (int, error) {
	db, version, err := migrateDatabase(ctx, path)
	if err != nil {
		return 0, err
	}
	if err := db.Close(); err != nil {
		return 0, fmt.Errorf("store: close %s after migrate: %w", path, err)
	}
	return version, nil
}

// migrateDatabase opens path, brings the schema up to SchemaVersion, and returns
// the still-open pool. The caller owns the pool on success.
func migrateDatabase(ctx context.Context, path string) (*sql.DB, int, error) {
	if strings.TrimSpace(path) == "" {
		return nil, 0, ErrEmptyDatabasePath
	}
	if ctx == nil {
		ctx = context.Background()
	}

	fresh, err := isFreshDatabase(path)
	if err != nil {
		return nil, 0, err
	}
	if !fresh {
		ok, err := hasSQLiteHeader(path)
		if err != nil {
			return nil, 0, err
		}
		if !ok {
			backupDir, backupErr := backupCorruptSet(path, "file does not start with a SQLite header")
			if backupErr != nil {
				return nil, 0, fmt.Errorf("%w (raw backup failed: %v)", ErrCorruptDatabase, backupErr)
			}
			return nil, 0, &CorruptDatabaseError{
				Path:      path,
				BackupDir: backupDir,
				Detail:    "file does not start with a SQLite header",
			}
		}
	}

	db, err := openSQLite(ctx, path)
	if err != nil {
		// SQLite can reject an existing file as early as connection setup
		// (SQLITE_NOTADB / SQLITE_CORRUPT). That is the same corrupt-database
		// case as a failed integrity_check, so copy the raw file set aside and
		// refuse; a plain permission or path error is returned as-is.
		if !fresh && isDatabaseFormatError(err) {
			backupDir, backupErr := backupCorruptSet(path, err.Error())
			if backupErr != nil {
				return nil, 0, fmt.Errorf("%w (raw backup failed: %v)", ErrCorruptDatabase, backupErr)
			}
			return nil, 0, &CorruptDatabaseError{
				Path:      path,
				BackupDir: backupDir,
				Detail:    err.Error(),
				Err:       err,
			}
		}
		return nil, 0, err
	}

	// Every migration run starts from a database that passes integrity_check.
	// An existing database that fails is corrupt: copy the raw file set aside
	// (WAL and SHM included) and refuse before touching the schema.
	if err := checkIntegrity(ctx, db, path); err != nil {
		detail := err.Error()
		var cause error
		var integrity *IntegrityError
		if errors.As(err, &integrity) {
			cause = integrity.Err
			if integrity.Detail != "" {
				detail = integrity.Detail
			}
		}
		backupDir, backupErr := backupCorruptSet(path, detail)
		_ = db.Close()
		if backupErr != nil {
			return nil, 0, fmt.Errorf("%w (raw backup failed: %v)", err, backupErr)
		}
		return nil, 0, &CorruptDatabaseError{
			Path:      path,
			BackupDir: backupDir,
			Detail:    detail,
			Err:       cause,
		}
	}

	current, err := readUserVersion(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, 0, err
	}
	if current > SchemaVersion {
		_ = db.Close()
		return nil, 0, fmt.Errorf("%w: database=%d binary=%d", ErrSchemaTooNew, current, SchemaVersion)
	}
	if current == SchemaVersion {
		return db, current, nil
	}

	if !fresh {
		// WAL-safe snapshot: VACUUM INTO reads through the current connection,
		// so committed WAL frames are part of the backup.
		if _, err := backupVacuum(ctx, db, path, SchemaVersion); err != nil {
			_ = db.Close()
			return nil, 0, err
		}
	}

	for _, m := range migrations {
		if m.version <= current {
			continue
		}
		if err := applyMigration(ctx, db, m); err != nil {
			_ = db.Close()
			return nil, 0, err
		}
		current = m.version
	}

	if err := checkIntegrity(ctx, db, path); err != nil {
		_ = db.Close()
		return nil, 0, err
	}
	return db, current, nil
}

// isDatabaseFormatError reports whether err is SQLite's verdict that the file
// is not a usable database (SQLITE_CORRUPT or SQLITE_NOTADB) rather than an
// environment problem such as a missing directory or a permission denial.
func isDatabaseFormatError(err error) bool {
	var coded interface{ Code() int }
	if errors.As(err, &coded) {
		switch coded.Code() {
		case 11, 26: // SQLITE_CORRUPT, SQLITE_NOTADB
			return true
		}
	}
	return strings.Contains(strings.ToLower(err.Error()), "not a database")
}

// openSQLite opens database path and verifies that a connection can be
// established before the migration runner issues its first query.
func openSQLite(ctx context.Context, path string) (*sql.DB, error) {
	db, err := sql.Open(driverName, databaseDSN(path))
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	return db, nil
}

// sqliteHeader is the magic string every SQLite database file starts with.
const sqliteHeader = "SQLite format 3\x00"

// hasSQLiteHeader reports whether path looks like a SQLite database. Anything
// else is backed up as-is and refused before SQLite can reclaim its WAL files.
func hasSQLiteHeader(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("store: read header %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	header := make([]byte, len(sqliteHeader))
	n, err := io.ReadFull(f, header)
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: read header %s: %w", path, err)
	}
	return n == len(sqliteHeader) && string(header) == sqliteHeader, nil
}

// isFreshDatabase reports whether path is absent or empty, meaning there is
// nothing worth backing up before the first migration.
func isFreshDatabase(path string) (bool, error) {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("store: stat %s: %w", path, err)
	default:
		return info.Size() == 0, nil
	}
}

// readUserVersion reads PRAGMA user_version, the migration cursor.
func readUserVersion(ctx context.Context, db *sql.DB) (int, error) {
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, fmt.Errorf("store: read user_version: %w", err)
	}
	return version, nil
}

// checkIntegrity runs PRAGMA integrity_check and converts anything other than
// "ok" (including a driver error such as "file is not a database") into an
// IntegrityError.
func checkIntegrity(ctx context.Context, db *sql.DB, path string) error {
	var detail string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&detail); err != nil {
		return &IntegrityError{Path: path, Detail: err.Error(), Err: err}
	}
	if !strings.EqualFold(strings.TrimSpace(detail), "ok") {
		return &IntegrityError{Path: path, Detail: detail}
	}
	return nil
}

// applyMigration runs one embedded script inside a single transaction and
// records its version. All DDL is transactional in SQLite, so a failure leaves
// the previous schema untouched.
func applyMigration(ctx context.Context, db *sql.DB, m migration) error {
	if m.guard != "" {
		var needed bool
		if err := db.QueryRowContext(ctx, "SELECT ("+m.guard+")").Scan(&needed); err != nil {
			return fmt.Errorf("store: guard migration %d: %w", m.version, err)
		}
		if !needed {
			if _, err := db.ExecContext(ctx, "PRAGMA user_version = "+strconv.Itoa(m.version)); err != nil {
				return fmt.Errorf("store: set user_version %d: %w", m.version, err)
			}
			return nil
		}
	}

	script, err := migrationFS.ReadFile(m.file)
	if err != nil {
		return fmt.Errorf("store: read migration %d: %w", m.version, err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin migration %d: %w", m.version, err)
	}
	defer func() { _ = tx.Rollback() }()

	for i, stmt := range splitStatements(string(script)) {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: migration %d statement %d: %w", m.version, i+1, err)
		}
	}
	// PRAGMA values cannot be bound as parameters; the version is an internal
	// integer constant, so direct formatting is safe.
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = "+strconv.Itoa(m.version)); err != nil {
		return fmt.Errorf("store: set user_version %d: %w", m.version, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit migration %d: %w", m.version, err)
	}
	return nil
}

// splitStatements splits a migration script into individual statements because
// the driver prepares exactly one statement per Exec call. Semicolons inside
// string literals, quoted identifiers, and comments do not split; comments are
// dropped and all other text is preserved.
func splitStatements(script string) []string {
	var (
		out        []string
		stmt       strings.Builder
		inSingle   bool
		inDouble   bool
		inBacktick bool
		inBracket  bool
	)
	flush := func() {
		if s := strings.TrimSpace(stmt.String()); s != "" {
			out = append(out, s)
		}
		stmt.Reset()
	}

	for i := 0; i < len(script); i++ {
		c := script[i]
		switch {
		case inSingle:
			stmt.WriteByte(c)
			if c == '\'' {
				if i+1 < len(script) && script[i+1] == '\'' {
					i++
					stmt.WriteByte(script[i])
				} else {
					inSingle = false
				}
			}
		case inDouble:
			stmt.WriteByte(c)
			if c == '"' {
				if i+1 < len(script) && script[i+1] == '"' {
					i++
					stmt.WriteByte(script[i])
				} else {
					inDouble = false
				}
			}
		case inBacktick:
			stmt.WriteByte(c)
			if c == '`' {
				inBacktick = false
			}
		case inBracket:
			stmt.WriteByte(c)
			if c == ']' {
				inBracket = false
			}
		case c == '\'':
			inSingle = true
			stmt.WriteByte(c)
		case c == '"':
			inDouble = true
			stmt.WriteByte(c)
		case c == '`':
			inBacktick = true
			stmt.WriteByte(c)
		case c == '[':
			inBracket = true
			stmt.WriteByte(c)
		case c == '-' && i+1 < len(script) && script[i+1] == '-':
			for i < len(script) && script[i] != '\n' {
				i++
			}
			if i < len(script) {
				stmt.WriteByte('\n')
			}
		case c == '/' && i+1 < len(script) && script[i+1] == '*':
			i += 2
			for i+1 < len(script) && !(script[i] == '*' && script[i+1] == '/') {
				i++
			}
			if i+1 < len(script) {
				i++ // move onto the closing '/'
			}
			stmt.WriteByte(' ')
		case c == ';':
			flush()
		default:
			stmt.WriteByte(c)
		}
	}
	flush()
	return out
}
