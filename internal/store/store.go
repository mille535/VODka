// Package store owns the SQLite database: connection, migrations and
// queries. The schema is numbered and migrations run at startup.
package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	_ "modernc.org/sqlite"
)

// DB wraps the SQLite connection.
type DB struct {
	*sql.DB
	path string
}

// Open opens (creating if needed) the database in dataDir, applies
// pragmas and runs pending migrations.
func Open(dataDir string) (*DB, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	path := filepath.Join(dataDir, "vodka.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	// WAL mode, foreign keys on, 5-second busy timeout.
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA foreign_keys=ON",
		"PRAGMA busy_timeout=5000",
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("apply %q: %w", pragma, err)
		}
	}
	if runtime.GOOS != "windows" {
		// Credentials are stored unencrypted; keep the file owner-only.
		if err := os.Chmod(path, 0o600); err != nil {
			db.Close()
			return nil, fmt.Errorf("set database file mode: %w", err)
		}
	}
	d := &DB{DB: db, path: path}
	if err := d.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return d, nil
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
		tx, err := d.Begin()
		if err != nil {
			return err
		}
		for _, stmt := range m.stmts {
			if _, err := tx.Exec(stmt); err != nil {
				tx.Rollback()
				return fmt.Errorf("migration %d: %w", m.version, err)
			}
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", m.version)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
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
