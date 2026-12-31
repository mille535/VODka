// Package store owns the SQLite database: connection, migrations and
// queries. The schema is numbered and migrations run at startup.
package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	_ "modernc.org/sqlite"
)

// DB wraps the SQLite connection.
type DB struct {
	*sql.DB
	path string

	// writeMu serializes write transactions across the connection
	// pool. The DSN pragmas give every connection a 5-second busy
	// timeout, but a long import can hold the write lock longer than
	// that, so writers wait for each other inside the app instead of
	// failing with "database is locked" (see PROGRESS.md, decision 7).
	writeMu sync.Mutex
}

// Open opens (creating if needed) the database in dataDir, applies
// pragmas and runs pending migrations.
func Open(dataDir string) (*DB, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	path := filepath.Join(dataDir, "vodka.db")
	// F35: create the database file 0600 before SQLite opens it, so the
	// WAL file inherits restrictive permissions.
	if runtime.GOOS != "windows" {
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600); err == nil {
			f.Close()
		}
	}
	// The pragmas go into the DSN so every pooled connection gets
	// them, not just the first one (WAL, foreign keys on, 5-second
	// busy timeout, spec section 8). Running them as separate
	// statements left every other connection with foreign keys off,
	// so cascade deletes silently did not happen there.
	dsn := path + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("open database: %w", err)
	}
	d := &DB{DB: db, path: path}
	if err := d.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	if runtime.GOOS != "windows" {
		// Credentials are stored unencrypted; keep file and WAL owner-only.
		for _, name := range []string{path, path + "-wal", path + "-shm"} {
			if err := os.Chmod(name, 0o600); err != nil && !os.IsNotExist(err) {
				db.Close()
				return nil, fmt.Errorf("set database file mode: %w", err)
			}
		}
		// Warn if the data folder is open to others.
		if fi, err := os.Stat(dataDir); err == nil && fi.Mode().Perm()&0o077 != 0 {
			fmt.Fprintf(os.Stderr, "warning: data folder %s is accessible to other users (mode %o)\n", dataDir, fi.Mode().Perm())
		}
	}
	return d, nil
}

// WriteLock takes the application-wide write lock and returns the
// function that releases it. Every write transaction in the
// application must hold it, so long writes queue up instead of
// colliding with the busy timeout.
func (d *DB) WriteLock() func() {
	d.writeMu.Lock()
	return d.writeMu.Unlock
}

// TryWriteLock returns nil if the write lock is busy, so routine
// progress saves can be skipped instead of freezing workers (F16).
func (d *DB) TryWriteLock() func() {
	if !d.writeMu.TryLock() {
		return nil
	}
	return d.writeMu.Unlock
}

// DataDir returns the folder that holds the database file.
func (d *DB) DataDir() string {
	return filepath.Dir(d.path)
}

type migration struct {
	version int
	stmts   []string
}

// migrations is the numbered migration list. Append new entries; never
// edit an applied one.
var migrations = []migration{
	{
		version: 1,
		stmts: []string{
			`CREATE TABLE sources (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL,
  kind TEXT NOT NULL CHECK (kind IN ('xtream','m3u_url','m3u_file')),
  base_url TEXT, username TEXT, password TEXT,
  playlist_url TEXT,
  user_agent TEXT,
  max_parallel INTEGER NOT NULL DEFAULT 1,
  provider_max_connections INTEGER,
  expires_at INTEGER,
  last_refresh_at INTEGER, last_error TEXT
)`,
			`CREATE TABLE categories (
  id INTEGER PRIMARY KEY,
  source_id INTEGER NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
  kind TEXT NOT NULL CHECK (kind IN ('movie','series')),
  external_id TEXT NOT NULL,
  name TEXT NOT NULL,
  UNIQUE (source_id, kind, external_id)
)`,
			`CREATE TABLE items (
  id INTEGER PRIMARY KEY,
  source_id INTEGER NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
  kind TEXT NOT NULL CHECK (kind IN ('movie','series','episode')),
  external_key TEXT NOT NULL,
  parent_id INTEGER REFERENCES items(id) ON DELETE CASCADE,
  category_id INTEGER REFERENCES categories(id) ON DELETE SET NULL,
  title TEXT NOT NULL,
  search_title TEXT NOT NULL,
  sort_title TEXT NOT NULL,
  year INTEGER, rating REAL, added_at INTEGER,
  season INTEGER, episode INTEGER,
  extension TEXT, poster_url TEXT,
  stream_url TEXT,
  episodes_loaded_at INTEGER,
  available INTEGER NOT NULL DEFAULT 1,
  UNIQUE (source_id, kind, external_key)
)`,
			`CREATE INDEX items_title  ON items (kind, available, sort_title, id)`,
			`CREATE INDEX items_added  ON items (kind, available, added_at, id)`,
			`CREATE INDEX items_year   ON items (kind, available, year, id)`,
			`CREATE INDEX items_rating ON items (kind, available, rating, id)`,
			`CREATE INDEX items_parent ON items (parent_id, season, episode)`,
			`CREATE INDEX items_category ON items (category_id)`,
			`CREATE TABLE jobs (
  id INTEGER PRIMARY KEY,
  item_id INTEGER REFERENCES items(id) ON DELETE SET NULL,
  source_id INTEGER REFERENCES sources(id) ON DELETE SET NULL,
  title TEXT NOT NULL,
  state TEXT NOT NULL CHECK (state IN
    ('queued','downloading','paused','completed','failed','cancelled')),
  position INTEGER NOT NULL,
  relative_path TEXT NOT NULL,
  bytes_done INTEGER NOT NULL DEFAULT 0,
  bytes_total INTEGER,
  size_verified INTEGER NOT NULL DEFAULT 0,
  etag TEXT, last_modified TEXT,
  attempts INTEGER NOT NULL DEFAULT 0,
  next_attempt_at INTEGER,
  error TEXT,
  created_at INTEGER NOT NULL, finished_at INTEGER
)`,
			`CREATE UNIQUE INDEX jobs_one_active ON jobs (item_id)
  WHERE state IN ('queued','downloading','paused')`,
			`CREATE INDEX jobs_queue ON jobs (state, position)`,
			`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		},
	},
	{
		// Migration 2: the counts of the last refresh (movies, episodes,
		// live and unrecognized entries skipped, ...) are stored per
		// source so the interface can show them after a refresh
		// (spec section 4.2; PROGRESS.md decisions 22 and 30).
		version: 2,
		stmts: []string{
			`ALTER TABLE sources ADD COLUMN last_refresh_stats TEXT`,
		},
	},
	{
		// Migration 3: covering indexes for the two query shapes the
		// library table cannot serve from the section 8 indexes:
		// LIKE search on search_title (the scan must not touch the
		// table rows) and the file-type filter with an added-date
		// sort. Measured on 200,000 movies: search 325 ms -> 28 ms,
		// extension filter + sort 311 ms -> 24 ms (M4 performance
		// check).
		version: 3,
		stmts: []string{
			`CREATE INDEX items_search ON items (kind, available, search_title, id)`,
			`CREATE INDEX items_ext ON items (kind, available, extension, added_at, id)`,
		},
	},
	{
		// Migration 4: look up a job quickly by item, including the
		// partial unique index used to enforce one unfinished job per item.
		version: 4,
		stmts: []string{
			`CREATE INDEX jobs_item ON jobs (item_id)`,
		},
	},
	{
		// Migration 5: country code extracted from provider titles
		// ("4K-DE - Frisco King (2026) (US)"), so the library can be
		// filtered by country. Existing rows are backfilled by
		// Library.New using the same title parser.
		version: 5,
		stmts: []string{
			`ALTER TABLE items ADD COLUMN country TEXT`,
			`CREATE INDEX items_country ON items (kind, available, country, id)`,
			`CREATE INDEX jobs_finished ON jobs (state, finished_at)`,
		},
	},
	{
		// Migration 6 (review findings): jobs.publish_path records the final
		// name/size before linking (F7); items.downloaded_at is the permanent
		// record that an item was downloaded (F23), backfilled from completed jobs.
		version: 6,
		stmts: []string{
			`ALTER TABLE jobs ADD COLUMN publish_path TEXT`,
			`ALTER TABLE items ADD COLUMN downloaded_at INTEGER`,
			`CREATE INDEX items_downloaded ON items (downloaded_at)`,
			`UPDATE items SET downloaded_at=(SELECT COALESCE(MAX(COALESCE(j.finished_at, j.created_at)), j.created_at) FROM jobs j WHERE j.item_id=items.id AND j.state='completed') WHERE EXISTS (SELECT 1 FROM jobs j WHERE j.item_id=items.id AND j.state='completed')`,
		},
	},
}

// migrate applies every migration with a version higher than the current
// user_version, each inside its own transaction.
func (d *DB) migrate() error {
	var current int
	if err := d.QueryRow("PRAGMA user_version").Scan(&current); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	for _, m := range migrations {
		if m.version <= current {
			continue
		}
		unlock := d.WriteLock()
		tx, err := d.Begin()
		if err != nil {
			unlock()
			return err
		}
		for _, stmt := range m.stmts {
			if _, err := tx.Exec(stmt); err != nil {
				tx.Rollback()
				unlock()
				return fmt.Errorf("migration %d: %w", m.version, err)
			}
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", m.version)); err != nil {
			tx.Rollback()
			unlock()
			return fmt.Errorf("migration %d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			unlock()
			return err
		}
		unlock()
		current = m.version
	}
	return nil
}

// SchemaVersion returns the current user_version.
func (d *DB) SchemaVersion() (int, error) {
	var v int
	if err := d.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return 0, err
	}
	return v, nil
}
