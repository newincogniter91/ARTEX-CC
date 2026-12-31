package localpg

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers "pgx"
)

// Every process that uses the server holds one connection named presenceName
// until it exits. PostgreSQL drops it however the process ends, so counting
// these connections tells whether anyone still needs the server.
const (
	presenceName = "artex-presence"
	watcherName  = "artex-watch"
	idleLimit    = time.Minute
	pollEvery    = 5 * time.Second
)

// presence is never closed: it lasts as long as this process.
var (
	presenceDB   *sql.DB
	presenceConn *sql.Conn
)

// connect opens one connection to the maintenance database under name.
func connect(ctx context.Context, s settings, name string) (*sql.DB, *sql.Conn, error) {
	dsn := strings.Replace(s.dsn(), "/"+dbName+"?", "/postgres?", 1) + "&application_name=" + name
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, nil, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, nil, err
	}
	return db, conn, nil
}

func count(ctx context.Context, conn *sql.Conn, name string) (int, error) {
	var n int
	err := conn.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity WHERE application_name = $1`, name).Scan(&n)
	return n, err
}

// attach marks this process as a user of the server and starts a watcher if
// there is none. The caller holds the lock, so the watcher cannot stop the
// server in between.
func attach(s settings) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if presenceConn == nil {
		db, conn, err := connect(ctx, s, presenceName)
		if err != nil {
			return fmt.Errorf("connect to the local PostgreSQL: %w", err)
		}
		presenceDB, presenceConn = db, conn
	}
	n, err := count(ctx, presenceConn, watcherName)
	if err != nil || n > 0 {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// No standard streams: stdout may carry the MCP protocol.
	cmd := exec.Command(exe, "db", "watch") //nolint:gosec // this binary
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start the database watcher: %w", err)
	}
	return cmd.Process.Release()
}

// Watch stops the server once no process has used it for idleLimit.
func Watch() error {
	dir, err := home()
	if err != nil {
		return err
	}
	s, err := load(dir)
	if err != nil {
		return err
	}
	ctx := context.Background()
	db, conn, err := connect(ctx, s, watcherName)
	if err != nil {
		return err
	}
	defer db.Close()
	defer conn.Close()

	idleSince := time.Now()
	for {
		time.Sleep(pollEvery)
		n, err := count(ctx, conn, presenceName)
		if err != nil {
			// Stopped by "db stop" or restarted: the next use starts a new watcher.
			return nil
		}
		if n > 0 {
			idleSince = time.Now()
			continue
		}
		if time.Since(idleSince) < idleLimit {
			continue
		}
		done, err := stopIfUnused(ctx, dir, conn)
		if done || err != nil {
			return err
		}
		idleSince = time.Now()
	}
}

// stopIfUnused looks again under the lock, which DSN holds while attaching.
func stopIfUnused(ctx context.Context, dir string, conn *sql.Conn) (bool, error) {
	unlock, err := lock(dir)
	if err != nil {
		return false, err
	}
	defer unlock()
	n, err := count(ctx, conn, presenceName)
	if err != nil || n > 0 {
		return false, err
	}
	return true, Stop()
}
