// Package localpg runs a private PostgreSQL server for this user, so that
// artex-cc needs neither Docker nor an installed database. The binaries are
// downloaded once from Maven Central. The server listens on loopback only.
// Several artex-cc processes share it, and a watcher stops it a minute after the
// last one exits; "artex-cc db stop" stops it at once.
package localpg

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
)

// The same major version as docker-compose.yml. Changing the major version
// needs a dump and restore of existing data.
const (
	version = embeddedpostgres.V16
	major   = "16"
	user    = "artex"
	dbName  = "artex"
)

type settings struct {
	Port     uint32 `json:"port"`
	Password string `json:"password"`
}

// home is ARTEX_PG_HOME, or ~/.artex/postgres.
func home() (string, error) {
	if dir := os.Getenv("ARTEX_PG_HOME"); dir != "" {
		return filepath.Abs(dir)
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find the home directory: %w", err)
	}
	return filepath.Join(h, ".artex", "postgres"), nil
}

// IsManaged reports whether dsn is the one DSN returns.
func IsManaged(dsn string) bool {
	dir, err := home()
	if err != nil {
		return false
	}
	s, err := load(dir)
	return err == nil && dsn == s.dsn()
}

func (s settings) dsn() string {
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, s.Password),
		Host:     net.JoinHostPort("127.0.0.1", strconv.Itoa(int(s.Port))),
		Path:     "/" + dbName,
		RawQuery: "sslmode=disable",
	}
	return u.String()
}

// DSN starts the server if it is not running and returns how to connect.
func DSN() (string, error) {
	dir, err := home()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	unlock, err := lock(dir)
	if err != nil {
		return "", err
	}
	defer unlock()

	s, err := load(dir)
	if errors.Is(err, fs.ErrNotExist) {
		b := make([]byte, 24)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		s = settings{Password: hex.EncodeToString(b)}
	} else if err != nil {
		return "", err
	}
	if running(dir) {
		return s.dsn(), attach(s)
	}

	data := filepath.Join(dir, "data")
	// The library deletes a data directory of another version.
	if v, err := os.ReadFile(filepath.Join(data, "PG_VERSION")); err == nil && strings.TrimSpace(string(v)) != major {
		return "", fmt.Errorf("%s holds PostgreSQL %s data and this build runs PostgreSQL %s", data, strings.TrimSpace(string(v)), major)
	}
	if s.Port == 0 || !free(s.Port) {
		if s.Port, err = freePort(); err != nil {
			return "", err
		}
	}
	if err := save(dir, s); err != nil {
		return "", err
	}

	params := map[string]string{"listen_addresses": "127.0.0.1", "logging_collector": "on"}
	if os.PathSeparator == '/' {
		params["unix_socket_directories"] = ""
	}
	fmt.Fprintln(os.Stderr, "starting the local PostgreSQL (the first run downloads it)")
	cfg := embeddedpostgres.DefaultConfig().
		Version(version).
		Port(s.Port).
		Username(user).
		Password(s.Password).
		Database(dbName).
		CachePath(filepath.Join(dir, "cache")).
		RuntimePath(filepath.Join(dir, "runtime")).
		BinariesPath(binaries(dir)).
		DataPath(data).
		Encoding("UTF8").
		Locale("C").
		StartParameters(params).
		StartTimeout(90 * time.Second).
		// stdout carries the MCP protocol under serve --stdio.
		Logger(io.Discard)
	if err := embeddedpostgres.NewDatabase(cfg).Start(); err != nil {
		return "", fmt.Errorf("start the local PostgreSQL: %w", err)
	}
	return s.dsn(), attach(s)
}

// Stop stops the server. It does nothing if the server is not running.
func Stop() error {
	dir, err := home()
	if err != nil {
		return err
	}
	if !running(dir) {
		return nil
	}
	out, err := pgCtl(dir, "stop", "-w", "-m", "fast").CombinedOutput()
	if err != nil {
		return fmt.Errorf("stop the local PostgreSQL: %w: %s", err, out)
	}
	return nil
}

func binaries(dir string) string { return filepath.Join(dir, "postgresql-"+major) }

func pgCtl(dir string, args ...string) *exec.Cmd {
	return exec.Command(filepath.Join(binaries(dir), "bin", "pg_ctl"), //nolint:gosec // our own download
		append(args, "-D", filepath.Join(dir, "data"))...)
}

func running(dir string) bool { return pgCtl(dir, "status").Run() == nil }

func load(dir string) (settings, error) {
	var s settings
	b, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

func save(dir string, s settings) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "settings.json"), b, 0o600)
}

func free(port uint32) bool {
	l, err := net.Listen("tcp", net.JoinHostPort("localhost", strconv.Itoa(int(port))))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

func freePort() (uint32, error) {
	l, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return uint32(l.Addr().(*net.TCPAddr).Port), nil //nolint:gosec // a port fits
}

// lock keeps two artex-cc processes from starting the server at once. A lock
// older than ten minutes was left by a process that died.
func lock(dir string) (func(), error) {
	path := filepath.Join(dir, "start.lock")
	deadline := time.Now().Add(10 * time.Minute)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(path) }, nil
		}
		if info, statErr := os.Stat(path); statErr == nil && time.Since(info.ModTime()) > 10*time.Minute {
			_ = os.Remove(path)
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("waiting for %s: %w", path, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}
