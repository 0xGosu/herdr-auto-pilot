// Package localdb is a lazily opened, machine-local SQLite file in the state
// directory, shared by every hap process on the machine: the orchestrator's
// event log (internal/streamlog) and the chat log (internal/chatlog).
//
// It is for data that must NOT live in the main store, because that store may
// be shared by several machines and opened by the daemon alone.
package localdb

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // the store's driver; linked into every hap binary already
)

// ErrClosed is returned by every call on a closed File.
var ErrClosed = errors.New("local database is closed")

// File is a handle on one database file. Construction touches nothing: every
// hap command builds one, and only the few that use it should pay for opening
// a database.
type File struct {
	path   string
	schema string

	mu     sync.Mutex
	db     *sql.DB
	opened os.FileInfo // the file db is a handle on
	closed bool
}

// New returns a handle on the file at path, opened — and given schema, which
// must be idempotent — on first use.
func New(path, schema string) *File { return &File{path: path, schema: schema} }

// Path is the file's path.
func (f *File) Path() string { return f.path }

// DB opens and migrates the database once. A failure is NOT cached: a state
// directory that was briefly unwritable must not disable the file for the rest
// of a long-lived process such as the daemon. A closed File stays closed — a
// late write during shutdown must not quietly reopen it.
func (f *File) DB() (*sql.DB, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, ErrClosed
	}
	if f.db != nil {
		return f.db, nil
	}
	name := filepath.Base(f.path)
	if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
		return nil, fmt.Errorf("%s dir: %w", name, err)
	}
	db, err := sql.Open("sqlite", dsn(f.path))
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}
	db.SetMaxOpenConns(4)
	if err := migrate(db, f.schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate %s: %w", name, err)
	}
	// Best effort: without it Replaced cannot tell, and says no.
	f.opened, _ = os.Stat(f.path)
	f.db = db
	return db, nil
}

// Replaced reports whether the path no longer names the file this handle has
// open: it was deleted, or another file took its place. Reads then go on
// succeeding against the old file, so a long-lived reader has to ask.
func (f *File) Replaced() (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.db == nil || f.opened == nil {
		return false, nil
	}
	now, err := os.Stat(f.path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return !os.SameFile(f.opened, now), nil
}

// Close releases the database, if it was ever opened, and refuses every later
// call.
func (f *File) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	if f.db == nil {
		return nil
	}
	err := f.db.Close()
	f.db = nil
	return err
}

// migrate creates the schema, retrying a moment on SQLITE_BUSY. Two processes
// opening a FRESH file at once race to switch it to WAL, and SQLite answers
// the loser BUSY at once — without its busy handler — because waiting could
// deadlock; the winner is done within milliseconds.
func migrate(db *sql.DB, schema string) error {
	var err error
	for attempt := 1; attempt <= 5; attempt++ {
		if _, err = db.Exec(schema); err == nil || !busy(err) {
			return err
		}
		time.Sleep(time.Duration(attempt) * 20 * time.Millisecond)
	}
	return err
}

func busy(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "database is locked")
}

// dsn mirrors the store's sqlite settings where they matter to a
// multi-process writer: WAL, a busy timeout, and the write lock taken at
// BEGIN (see store.sqliteDSN for the SQLITE_BUSY_SNAPSHOT reasoning).
//
// Spelled out rather than built with net/url: internal/privacy bans that
// import outside the egress allowlist, and these values need no escaping.
func dsn(path string) string {
	p := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
	return "file:" + p + "?_txlock=immediate" +
		"&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
}
