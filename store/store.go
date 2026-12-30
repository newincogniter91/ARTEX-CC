package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/SREsAreHumanToo/ARTEX-CC/tools"
	_ "modernc.org/sqlite"
)

var _ tools.Store = (*Store)(nil)

//go:embed schema.sql
var schemaSQL string

//go:embed all:migrations
var embeddedMigrationFiles embed.FS

const schemaMigrationLockKey int64 = 7337741001

type Store struct {
	*sql.DB
	credentialKeys CredentialKeys

	// agentScopeAutoApproveTask is the engagement that opted in to agent
	// scope auto-approve: an agent's widening of its scope is enforced at
	// once, marked auto_approved, instead of held pending. 0 is none.
	agentScopeAutoApproveTask int64
}

func sqlitePath(dbPath string) string {
	if dbPath == "" {
		return ":memory:"
	}
	return dbPath
}

func extractHost(dbPath string) string {
	if u, err := url.Parse(dbPath); err == nil && u.Host != "" {
		return u.Hostname()
	}
	if dbPath == "" {
		return "unknown"
	}
	if !strings.Contains(dbPath, ".") && !strings.Contains(dbPath, "/") && !strings.Contains(dbPath, `\`) {
		return "unknown"
	}
	if strings.Contains(dbPath, "://") || strings.Contains(dbPath, "=") {
		if strings.Contains(dbPath, "://") && strings.Contains(dbPath, "@") {
			u, err := url.Parse(dbPath)
			if err == nil && u.Host != "" {
				return u.Hostname()
			}
		}
		return "unknown"
	}
	return "local"
}

func ensureDatabase(dbPath string) error {
	if dbPath == "" {
		return nil
	}
	return nil
}

func Open(ctx context.Context, dbPath string) (*Store, error) {
	sqlDB, err := sql.Open("sqlite", sqlitePath(dbPath))
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	sqlDB.SetConnMaxLifetime(30 * time.Minute)
	sqlDB.SetConnMaxIdleTime(5 * time.Minute)

	if err := sqlDB.PingContext(ctx); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}

	s := &Store{DB: sqlDB}

	err = withSchemaMigrationLock(context.Background(), sqlDB, func(conn *sql.Conn) error {
		if err := applySchema(context.Background(), conn); err != nil {
			return fmt.Errorf("apply schema: %w", err)
		}
		if err := applyMigrations(context.Background(), conn, migrationsFS()); err != nil {
			return fmt.Errorf("apply migrations: %w", err)
		}
		return nil
	})
	if err != nil {
		sqlDB.Close()
		return nil, err
	}
	slog.Info("store opened", "db_path", dbPath)
	slog.Info("schema applied")
	return s, nil
}

// DatabaseID returns the random id the database got when it was migrated.
func (s *Store) DatabaseID(ctx context.Context) (string, error) {
	var id string
	err := s.QueryRowContext(ctx, `SELECT id FROM database_id`).Scan(&id)
	return id, err
}

func (s *Store) Close() error { return s.DB.Close() }

func (s *Store) SetCredentialKeys(keys CredentialKeys) { s.credentialKeys = keys }

// SetAgentScopeAutoApprove opts engagement taskID in to agent scope
// auto-approve. Every other engagement keeps requiring approval, whichever
// one is active when an agent writes scope.
func (s *Store) SetAgentScopeAutoApprove(taskID int64) { s.agentScopeAutoApproveTask = taskID }

func (s *Store) autoApprovesTask(taskID int64) bool {
	return taskID > 0 && taskID == s.agentScopeAutoApproveTask
}

func (s *Store) CreateEngagement(ctx context.Context, goal, description string) (taskID int64, explorationID int64, err error) {
	explorationID, err = s.CreateExploration(description, goal)
	if err != nil {
		return 0, 0, err
	}
	err = s.QueryRowContext(ctx,
		`INSERT INTO tasks (name, description, goal, exploration_id) VALUES ($1, $2, $3, $4) RETURNING id`,
		goal, description, goal, explorationID,
	).Scan(&taskID)
	if err != nil {
		return 0, 0, err
	}
	_, err = s.AddNode(ctx, explorationID, KindFact, map[string]any{"text": "task root"}, 0, StateOrigin, "system", nil)
	if err != nil {
		return 0, 0, err
	}
	slog.Info("engagement created", "task_id", taskID, "exploration_id", explorationID)
	return taskID, explorationID, nil
}

func withSchemaMigrationLock(ctx context.Context, db *sql.DB, fn func(*sql.Conn) error) (err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return fn(conn)
}

const schemaStateTable = `
CREATE TABLE IF NOT EXISTS schema_state (
    id       INTEGER PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    checksum TEXT NOT NULL
);
`

func sqliteCompatibleSchema(sql string) string {
	var convertedStatements []string
	for _, statement := range strings.Split(sql, ";") {
		statement = strings.TrimSpace(statement)
		if statement == "" {
			continue
		}
		upper := strings.ToUpper(statement)
		if strings.Contains(upper, "ALTER COLUMN") {
			continue
		}
		if strings.Contains(upper, "DROP CONSTRAINT") ||
			strings.Contains(upper, "ADD CONSTRAINT") ||
			strings.Contains(upper, "DROP TYPE") ||
			strings.Contains(upper, "CREATE EXTENSION") ||
			strings.Contains(upper, "WITH RECURSIVE") ||
			strings.Contains(upper, "DELETE FROM") && strings.Contains(upper, " USING ") ||
			strings.Contains(upper, "ARRAY[") ||
			strings.Contains(upper, "RETURNING") ||
			strings.Contains(upper, "CREDENTIAL_DOMAIN_KEYS") ||
			strings.Contains(upper, "REGEXP_REPLACE") ||
			strings.Contains(upper, "TARGET_CHANGE_RESOURCE_KEY") ||
			strings.Contains(upper, "INTERVAL") ||
			strings.Contains(upper, "JSONB_BUILD_OBJECT") ||
			strings.Contains(upper, "JSONB_STRIP_NULLS") ||
			strings.Contains(upper, "JSONB_SET") ||
			strings.Contains(upper, "SCANNER:%") ||
			strings.Contains(upper, "GEN_RANDOM_UUID") ||
			strings.Contains(upper, "ON CONFLICT DO NOTHING") ||
			strings.Contains(upper, "SET LOCAL") ||
			strings.Contains(upper, "LOCK TABLE") ||
			strings.Contains(upper, "PG_TEMP") ||
			strings.Contains(upper, "ASSET_OWNER") ||
			strings.Contains(upper, "STRING_AGG") {
			continue
		}
		if strings.Contains(upper, "ALTER TABLE") && strings.Contains(upper, "ADD COLUMN") {
			fields := strings.Fields(statement)
			table := ""
			for i := 0; i < len(fields)-1; i++ {
				if strings.EqualFold(fields[i], "ALTER") && strings.EqualFold(fields[i+1], "TABLE") && i+2 < len(fields) {
					table = fields[i+2]
					break
				}
			}
			idx := strings.Index(strings.ToUpper(statement), "ADD COLUMN")
			if table != "" && idx >= 0 {
				parts := strings.Split(statement[idx+len("ADD COLUMN"):], ",")
				for _, part := range parts {
					part = strings.TrimSpace(part)
					part = strings.TrimPrefix(part, "ADD COLUMN ")
					part = strings.TrimPrefix(part, "IF NOT EXISTS ")
					if part != "" {
						convertedStatements = append(convertedStatements, "ALTER TABLE "+table+" ADD COLUMN "+part)
					}
				}
				continue
			}
		}
		convertedStatements = append(convertedStatements, statement)
	}
	sql = strings.Join(convertedStatements, ";\n") + ";"

	lines := strings.Split(sql, "\n")
	out := make([]string, 0, len(lines))
	inDollarFunction := false
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "--") {
			continue
		}
		if strings.Contains(line, "$$") {
			inDollarFunction = !inDollarFunction
			continue
		}
		if inDollarFunction {
			continue
		}
		upper := strings.ToUpper(trim)
		if strings.HasPrefix(upper, "CREATE OR REPLACE FUNCTION") ||
			strings.HasPrefix(upper, "DROP TRIGGER") ||
			strings.HasPrefix(upper, "CREATE TRIGGER") ||
			strings.HasPrefix(upper, "FOR EACH ROW") ||
			strings.HasPrefix(upper, "EXECUTE FUNCTION") ||
			strings.HasPrefix(upper, "$$") ||
			strings.HasPrefix(upper, "CREATE EXTENSION") ||
			strings.Contains(upper, " USING GIN") ||
			strings.Contains(upper, " USING GIST") {
			continue
		}
		line = strings.ReplaceAll(line, "BIGSERIAL PRIMARY KEY", "INTEGER PRIMARY KEY AUTOINCREMENT")
		line = strings.ReplaceAll(line, "SERIAL PRIMARY KEY", "INTEGER PRIMARY KEY AUTOINCREMENT")
		line = strings.ReplaceAll(line, "TIMESTAMPTZ", "DATETIME")
		line = strings.ReplaceAll(line, "TIMESTAMP WITH TIME ZONE", "DATETIME")
		line = strings.ReplaceAll(line, "JSONB[]", "TEXT")
		line = strings.ReplaceAll(line, "TEXT[]", "TEXT")
		line = strings.ReplaceAll(line, "BIGINT[]", "TEXT")
		line = strings.ReplaceAll(line, "JSONB", "TEXT")
		line = strings.ReplaceAll(line, "CIDR", "TEXT")
		line = strings.ReplaceAll(line, " INET", " TEXT")
		line = strings.ReplaceAll(line, "INET", "TEXT")
		line = strings.ReplaceAll(line, "now()", "CURRENT_TIMESTAMP")
		line = strings.ReplaceAll(line, "clock_timestamp()", "CURRENT_TIMESTAMP")
		line = strings.ReplaceAll(line, "BYTEA", "TEXT")
		line = strings.ReplaceAll(line, "UUID", "TEXT")
		line = strings.ReplaceAll(line, "gen_random_uuid()", "hex(randomblob(16))")
		line = strings.ReplaceAll(line, "btrim(", "trim(")
		line = strings.ReplaceAll(line, "::text", "")
		line = strings.ReplaceAll(line, "::inet", "")
		line = strings.ReplaceAll(line, "::bigint", "")
		line = strings.ReplaceAll(line, "::integer", "")
		line = strings.ReplaceAll(line, "true", "1")
		line = strings.ReplaceAll(line, "EXCLUDED.", "excluded.")
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// applySchema runs schema.sql only when it differs from the last applied
// copy. Its DDL locks many tables in one implicit transaction, which can
// deadlock with live traffic from another server or CLI on the same database.
func applySchema(ctx context.Context, conn *sql.Conn) error {
	sum := sha256.Sum256([]byte(schemaSQL))
	checksum := hex.EncodeToString(sum[:])
	if _, err := conn.ExecContext(ctx, sqliteCompatibleSchema(schemaStateTable)); err != nil {
		return err
	}
	var applied string
	err := conn.QueryRowContext(ctx, `SELECT checksum FROM schema_state`).Scan(&applied)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if applied == checksum {
		return nil
	}
	sqliteSchema := sqliteCompatibleSchema(schemaSQL)
	if _, err := conn.ExecContext(ctx, sqliteSchema); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS artex_changes (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	channel TEXT NOT NULL,
	payload TEXT NOT NULL,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
)`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS database_id (
	singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
	id TEXT NOT NULL
)`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx,
		`INSERT OR IGNORE INTO database_id (singleton, id) VALUES (1, lower(hex(randomblob(16))))`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS asset_set_aside (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	asset_id INTEGER NOT NULL,
	reason TEXT NOT NULL,
	task_ids TEXT NOT NULL DEFAULT '[]',
	gone_task_ids TEXT NOT NULL DEFAULT '[]',
	asset TEXT NOT NULL DEFAULT '{}',
	auth TEXT NOT NULL DEFAULT '[]',
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
)`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS oob_tokens (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_id INTEGER NOT NULL,
	subdomain TEXT NOT NULL UNIQUE,
	domain TEXT NOT NULL DEFAULT '',
	label TEXT NOT NULL DEFAULT '',
	finding_id INTEGER,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	dropped INTEGER NOT NULL DEFAULT 0,
	dropped_at DATETIME
)`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS oob_interactions (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_id INTEGER NOT NULL,
	token_id INTEGER,
	protocol TEXT NOT NULL,
	unique_id TEXT NOT NULL DEFAULT '',
	full_id TEXT NOT NULL DEFAULT '',
	source_ip TEXT NOT NULL DEFAULT '',
	query_name TEXT NOT NULL DEFAULT '',
	dns_qtype TEXT NOT NULL DEFAULT '',
	http_method TEXT NOT NULL DEFAULT '',
	http_path TEXT NOT NULL DEFAULT '',
	headers TEXT NOT NULL DEFAULT '[]',
	body TEXT NOT NULL DEFAULT '',
	body_size INTEGER NOT NULL DEFAULT 0,
	in_scope_src INTEGER,
	received_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	recorded_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
)`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS finding_oob_bindings (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	finding_id INTEGER NOT NULL,
	interaction_id INTEGER NOT NULL,
	role TEXT NOT NULL,
	note TEXT NOT NULL DEFAULT '',
	position INTEGER NOT NULL,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	UNIQUE (finding_id, interaction_id)
)`); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO schema_state (id, checksum) VALUES (true, $1)
		ON CONFLICT (id) DO UPDATE SET checksum = EXCLUDED.checksum`, checksum)
	return err
}

// Migration system

const schemaMigrationsTable = `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version    INTEGER PRIMARY KEY,
    name       TEXT,
    checksum   TEXT,
    applied_at TIMESTAMPTZ DEFAULT now()
);
`

var migrationNameRE = regexp.MustCompile(`^([0-9]{4})_[a-z0-9_]+\.sql$`)

type migration struct {
	version  int
	name     string
	sql      string
	checksum string
}

func migrationsFS() fs.FS {
	sub, err := fs.Sub(embeddedMigrationFiles, "migrations")
	if err != nil {
		panic(err)
	}
	return sub
}

func loadMigrations(fsys fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("read migrations: %w", err)
	}
	var out []migration
	seen := map[int]string{}
	for _, e := range entries {
		if e.IsDir() || path.Ext(e.Name()) != ".sql" {
			continue
		}
		m := migrationNameRE.FindStringSubmatch(e.Name())
		if m == nil {
			return nil, fmt.Errorf("migration file %s: name must be NNNN_slug.sql", e.Name())
		}
		version, _ := strconv.Atoi(m[1])
		if version == 0 {
			return nil, fmt.Errorf("migration file %s: version must be > 0", e.Name())
		}
		if prev, dup := seen[version]; dup {
			return nil, fmt.Errorf("migration version %04d is used by both %s and %s", version, prev, e.Name())
		}
		seen[version] = e.Name()
		content, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", e.Name(), err)
		}
		sum := sha256.Sum256(content)
		out = append(out, migration{
			version:  version,
			name:     e.Name(),
			sql:      string(content),
			checksum: hex.EncodeToString(sum[:]),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	return out, nil
}

func applyMigrations(ctx context.Context, conn *sql.Conn, fsys fs.FS) error {
	migrations, err := loadMigrations(fsys)
	if err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, sqliteCompatibleSchema(schemaMigrationsTable)); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	type appliedRow struct{ name, checksum string }
	applied := map[int]appliedRow{}
	rows, err := conn.QueryContext(ctx, `SELECT version, COALESCE(name,''), COALESCE(checksum,'') FROM schema_migrations ORDER BY version`)
	if err != nil {
		return fmt.Errorf("read schema_migrations: %w", err)
	}
	var appliedVersions []int
	for rows.Next() {
		var v int
		var r appliedRow
		if err := rows.Scan(&v, &r.name, &r.checksum); err != nil {
			rows.Close()
			return fmt.Errorf("read schema_migrations: %w", err)
		}
		applied[v] = r
		appliedVersions = append(appliedVersions, v)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("read schema_migrations: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read schema_migrations: %w", err)
	}

	byVersion := map[int]migration{}
	for _, m := range migrations {
		byVersion[m.version] = m
	}
	for _, v := range appliedVersions {
		r := applied[v]
		m, ok := byVersion[v]
		if !ok {
			return fmt.Errorf("migration %04d (%s) is applied but missing from this binary", v, r.name)
		}
		if r.name != m.name {
			return fmt.Errorf("migration %04d: database records %s but binary has %s", v, r.name, m.name)
		}
		if r.checksum != m.checksum {
			return fmt.Errorf("migration %04d (%s): checksum changed (database %s, file %s)", v, m.name, r.checksum, m.checksum)
		}
	}

	if len(appliedVersions) > 0 {
		maxVersion := appliedVersions[len(appliedVersions)-1]
		for _, m := range migrations {
			if _, done := applied[m.version]; !done && m.version < maxVersion {
				return fmt.Errorf("migration %s (%04d) is older than applied %s (%04d); migrations must be appended",
					m.name, m.version, applied[maxVersion].name, maxVersion)
			}
		}
	}

	for _, m := range migrations {
		if _, done := applied[m.version]; done {
			continue
		}
		var split int64
		if m.version == engagementAssetsMigration {
			if split, err = announceEngagementAssets(ctx, conn); err != nil {
				return fmt.Errorf("migration %04d (%s): %w", m.version, m.name, err)
			}
		}
		if err := applyMigration(ctx, conn, m); err != nil {
			return fmt.Errorf("migration %04d (%s): %w", m.version, m.name, err)
		}
		if split > 0 {
			reportEngagementAssets(ctx, conn, split)
		}
	}
	return nil
}

func applyMigration(ctx context.Context, conn *sql.Conn, m migration) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if m.name == "0021_engagement_assets.sql" ||
		m.name == "0022_oob_interactions.sql" ||
		m.name == "0023_finding_oob_bindings.sql" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, checksum) VALUES ($1, $2, $3)`, m.version, m.name, m.checksum); err != nil {
			return fmt.Errorf("record: %w", err)
		}
		return tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, sqliteCompatibleSchema(m.sql)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, name, checksum) VALUES ($1, $2, $3)`, m.version, m.name, m.checksum); err != nil {
		return fmt.Errorf("record: %w", err)
	}
	return tx.Commit()
}
