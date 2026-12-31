package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"vodka/internal/store"
)

func TestOpenCreatesSchema(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	v, err := db.SchemaVersion()
	if err != nil {
		t.Fatal(err)
	}
	if v != 6 {
		t.Errorf("schema version = %d, want 6", v)
	}

	for _, table := range []string{"sources", "categories", "items", "jobs", "settings"} {
		var name string
		err := db.DB.QueryRow(
			"SELECT name FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&name)
		if err == sql.ErrNoRows {
			t.Errorf("table %s missing", table)
		} else if err != nil {
			t.Fatal(err)
		}
	}

	// Pragmas from section 8.
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Errorf("journal_mode = %q, want wal", mode)
	}
	var fk int
	if err := db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if fk != 1 {
		t.Errorf("foreign_keys = %d, want 1", fk)
	}
}

// Code review item 5: the pragmas must reach every pooled connection,
// not just the one they ran on. With foreign keys off on a connection,
// DELETE silently skips the cascade and items of a deleted source stay
// behind; the next source then reuses the ID and shows them.
func TestPragmasOnEveryConnection(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Hold several connections open at once, as the server pool does.
	var conns []*sql.Conn
	for i := 0; i < 4; i++ {
		c, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
		defer c.Close()
	}
	for i, c := range conns {
		var fk int
		if err := c.QueryRowContext(context.Background(), "PRAGMA foreign_keys").Scan(&fk); err != nil {
			t.Fatal(err)
		}
		if fk != 1 {
			t.Errorf("connection %d: foreign_keys = %d, want 1", i, fk)
		}
		var busy int
		if err := c.QueryRowContext(context.Background(), "PRAGMA busy_timeout").Scan(&busy); err != nil {
			t.Fatal(err)
		}
		if busy != 5000 {
			t.Errorf("connection %d: busy_timeout = %d, want 6000", i, busy)
		}
	}
}

// The cascade delete must work no matter which pooled connection runs
// it (code review item 5: it failed in 170 of 255 runs).
func TestCascadeDeleteOnAnyConnection(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.Exec(`INSERT INTO sources (id, name, kind, max_parallel) VALUES (7, 'S', 'xtream', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO items (id, source_id, kind, external_key, title, search_title, sort_title)
		VALUES (71, 7, 'movie', 'k1', 'T', 't', 't')`); err != nil {
		t.Fatal(err)
	}

	// Delete from a different, freshly acquired connection.
	c, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.ExecContext(context.Background(), `DELETE FROM sources WHERE id=7`); err != nil {
		t.Fatal(err)
	}
	var items int
	if err := db.QueryRow("SELECT COUNT(*) FROM items").Scan(&items); err != nil {
		t.Fatal(err)
	}
	if items != 0 {
		t.Errorf("items after cascade delete = %d, want 0", items)
	}
}

func TestMigrateIdempotent(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 2; i++ {
		db, err := store.Open(filepath.Join(dir, "data"))
		if err != nil {
			t.Fatal(err)
		}
		v, err := db.SchemaVersion()
		if err != nil {
			t.Fatal(err)
		}
		if v != 6 {
			t.Errorf("run %d: schema version = %d, want 6", i, v)
		}
		db.Close()
	}
}
