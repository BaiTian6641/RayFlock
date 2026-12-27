// SPDX-License-Identifier: Apache-2.0
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/store/migrations"
)

const (
	// Unified WAL DSN pragmas frozen by Wave-0 contracts.
	walDSNPragmas = "_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=temp_store(MEMORY)&_pragma=mmap_size(268435456)"
	schemaVersion = 1
)

// Compile-time check that SQLiteStore satisfies contracts.Store.
var _ contracts.Store = (*SQLiteStore)(nil)

// Option configures a SQLiteStore instance.
type Option func(*SQLiteStore)

// WithClock injects a deterministic clock (for example testutil.FakeClock.Now).
func WithClock(now func() time.Time) Option {
	return func(s *SQLiteStore) {
		if now != nil {
			s.nowFn = now
		}
	}
}

// SQLiteStore implements contracts.Store on top of pure-Go modernc.org/sqlite
// with strict dual-pool separation: writeDB (max 1 conn + mutex + explicit BEGIN IMMEDIATE)
// and readDB (concurrent read-only WAL pool).
type SQLiteStore struct {
	writeDB *sql.DB
	readDB  *sql.DB
	writeMu sync.Mutex
	nowFn   func() time.Time
	path    string
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Open opens or creates a SQLite WAL database at dbPath, runs idempotent Wave-0
// schema migrations, and initializes the dual read/write connection pools.
func Open(dbPath string, opts ...Option) (*SQLiteStore, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, fmt.Errorf("%w: dbPath cannot be empty", protocol.ErrInvalidRequest)
	}
	if dbPath == ":memory:" {
		return nil, fmt.Errorf("%w: dual-pool SQLite WAL requires a file path rather than in-memory mode", protocol.ErrInvalidRequest)
	}

	if !strings.HasPrefix(dbPath, "file:") {
		dir := filepath.Dir(dbPath)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create sqlite parent dir: %w", err)
			}
		}
	}

	s := &SQLiteStore{
		nowFn: func() time.Time { return time.Now().UTC() },
		path:  dbPath,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}

	writeDSN := buildDSN(dbPath, false)
	writeDB, err := sql.Open("sqlite", writeDSN)
	if err != nil {
		return nil, fmt.Errorf("open write sqlite db: %w", err)
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	writeDB.SetConnMaxLifetime(0)

	if err := writeDB.PingContext(context.Background()); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("ping write sqlite db: %w", err)
	}
	s.writeDB = writeDB

	if err := s.applyMigrations(context.Background()); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("apply sqlite migrations: %w", err)
	}

	readDSN := buildDSN(dbPath, true)
	readDB, err := sql.Open("sqlite", readDSN)
	if err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("open read sqlite db: %w", err)
	}
	readConns := runtime.NumCPU() * 2
	if readConns < 2 {
		readConns = 2
	}
	if readConns > 16 {
		readConns = 16
	}
	readDB.SetMaxOpenConns(readConns)
	readDB.SetMaxIdleConns(readConns)
	readDB.SetConnMaxLifetime(0)

	if err := readDB.PingContext(context.Background()); err != nil {
		_ = readDB.Close()
		_ = writeDB.Close()
		return nil, fmt.Errorf("ping read sqlite db: %w", err)
	}
	s.readDB = readDB
	return s, nil
}

func buildDSN(dbPath string, readOnly bool) string {
	sep := "?"
	if strings.Contains(dbPath, "?") {
		sep = "&"
	}
	dsn := dbPath + sep + walDSNPragmas
	if readOnly {
		dsn += "&_pragma=query_only(ON)"
	}
	return dsn
}

func (s *SQLiteStore) now() time.Time {
	return s.nowFn().UTC()
}

// Close closes both read and write pools cleanly.
func (s *SQLiteStore) Close() error {
	var errs []error
	if s.readDB != nil {
		if err := s.readDB.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.writeDB != nil {
		if err := s.writeDB.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// withWriteTx executes fn inside an explicit BEGIN IMMEDIATE write transaction
// serialized by writeMu over the single writeDB connection.
func (s *SQLiteStore) withWriteTx(ctx context.Context, fn func(conn *sql.Conn) error) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	conn, err := s.writeDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire write conn: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin immediate: %w", err)
	}

	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if err := fn(conn); err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit write tx: %w", err)
	}
	committed = true
	return nil
}

func (s *SQLiteStore) applyMigrations(ctx context.Context) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var tableName string
		err := conn.QueryRowContext(
			ctx,
			`SELECT name FROM sqlite_master WHERE type='table' AND name='schema_migrations'`,
		).Scan(&tableName)

		ensureGCIndexes := func() error {
			for _, ddl := range []string{
				`CREATE INDEX IF NOT EXISTS idx_sample_contributions_exr_sha ON sample_contributions(exr_blob_sha256)`,
				`CREATE INDEX IF NOT EXISTS idx_artifacts_blob_sha ON artifacts(blob_sha256)`,
				`CREATE INDEX IF NOT EXISTS idx_cas_blobs_evict ON cas_blobs(ref_pin_count, last_accessed_at, sha256)`,
			} {
				if _, err := conn.ExecContext(ctx, ddl); err != nil {
					return fmt.Errorf("ensure cas gc index: %w", err)
				}
			}
			return nil
		}

		if errors.Is(err, sql.ErrNoRows) {
			if _, err := conn.ExecContext(ctx, migrations.InitSQL); err != nil {
				return fmt.Errorf("exec 001_init.sql: %w", err)
			}
			if _, err := conn.ExecContext(
				ctx,
				`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
				schemaVersion,
				toUnixNano(s.now()),
			); err != nil {
				return fmt.Errorf("record schema migration v1: %w", err)
			}
			return ensureGCIndexes()
		}
		if err != nil {
			return fmt.Errorf("check schema_migrations: %w", err)
		}

		var count int
		if err := conn.QueryRowContext(
			ctx,
			`SELECT COUNT(1) FROM schema_migrations WHERE version = ?`,
			schemaVersion,
		).Scan(&count); err != nil {
			return fmt.Errorf("query schema_migrations v1: %w", err)
		}
		if count == 0 {
			if _, err := conn.ExecContext(
				ctx,
				`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
				schemaVersion,
				toUnixNano(s.now()),
			); err != nil {
				return fmt.Errorf("backfill schema migration v1: %w", err)
			}
		}
		return ensureGCIndexes()
	})
}

func toUnixNano(t time.Time) int64 {
	return t.UTC().UnixNano()
}

func fromUnixNano(ns int64) time.Time {
	return time.Unix(0, ns).UTC()
}

func toNullUnixNano(t *time.Time) sql.NullInt64 {
	if t == nil || t.IsZero() {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: t.UTC().UnixNano(), Valid: true}
}

func fromNullUnixNano(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := fromUnixNano(v.Int64)
	return &t
}

func nullString(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func nullInt(v *int) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}
}

func fromNullInt(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func intToBool(v int) bool {
	return v != 0
}

func marshalJSON(v any, emptyFallback string) (string, error) {
	if v == nil {
		return emptyFallback, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	if string(b) == "null" {
		return emptyFallback, nil
	}
	return string(b), nil
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("crypto/rand read: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func mapSQLiteErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.ErrNotFound
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "UNIQUE constraint failed"),
		strings.Contains(msg, "PRIMARY KEY constraint failed"):
		return fmt.Errorf("%w: %v", protocol.ErrConflict, err)
	case strings.Contains(msg, "FOREIGN KEY constraint failed"):
		return fmt.Errorf("%w: %v", protocol.ErrNotFound, err)
	case strings.Contains(msg, "CHECK constraint failed"):
		return fmt.Errorf("%w: %v", protocol.ErrInvalidRequest, err)
	default:
		return err
	}
}
