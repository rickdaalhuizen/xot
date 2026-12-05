package store_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/rickdaalhuizen/xot/internal/store"
)

func open(t testing.TB, path string) *store.DB {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestEveryConnectionGetsTheBlueprintPragmas(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "xot.db"))
	ctx := context.Background()

	conns := map[string]*sql.Conn{}
	for name, pool := range map[string]*sql.DB{"write": db.Write, "read 1": db.Read, "read 2": db.Read} {
		conn, err := pool.Conn(ctx)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		defer conn.Close()
		conns[name] = conn
	}

	want := map[string]string{
		"journal_mode":       "wal",
		"synchronous":        "2",
		"foreign_keys":       "1",
		"busy_timeout":       "5000",
		"wal_autocheckpoint": "1000",
	}
	for name, conn := range conns {
		for pragma, value := range want {
			var got string
			if err := conn.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); err != nil {
				t.Fatalf("%s: PRAGMA %s: %v", name, pragma, err)
			}
			if got != value {
				t.Errorf("%s: PRAGMA %s = %s, want %s", name, pragma, got, value)
			}
		}
	}
}

func TestSchemaIsAppliedOnceAndSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "xot.db")
	ctx := context.Background()

	first, err := store.Open(path)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if err := first.SetSetting(ctx, "model", "claude-opus-5-5"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db := open(t, path)

	got, err := db.Setting(ctx, "model")
	if err != nil || got != "claude-opus-5-5" {
		t.Errorf("Setting after reopen = %q, %v, want claude-opus-5-5", got, err)
	}

	var version int
	if err := db.Read.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 4 {
		t.Errorf("user_version = %d, want 4", version)
	}

	rows, err := db.Read.QueryContext(ctx, `SELECT name FROM sqlite_schema
		WHERE type = 'table' AND name NOT LIKE 'memory_fts_%' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"approvals", "credentials", "memory_fts", "memory_notes", "messages", "run_events",
		"runs", "schedules", "settings", "tasks", "telegram_state", "usage_calls",
	}
	if !slices.Equal(tables, want) {
		t.Errorf("tables = %v, want %v", tables, want)
	}
}

func TestOpenRefusesAnUnknownSchemaVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "xot.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := db.Write.Exec("PRAGMA user_version = 5"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if db, err := store.Open(path); err == nil {
		db.Close()
		t.Fatal("Open accepted user_version 5")
	}
}

func TestSettingReportsAMissingKey(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "xot.db"))
	if _, err := db.Setting(context.Background(), "model"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("Setting on a missing key: err = %v, want sql.ErrNoRows", err)
	}
}

func TestTxRollsBackWhenTheFunctionFails(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "xot.db"))
	ctx := context.Background()
	boom := errors.New("boom")

	err := db.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO settings (key, value, updated_at_unix_ms) VALUES ('model', 'x', 0)`); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Tx err = %v, want boom", err)
	}
	if _, err := db.Setting(ctx, "model"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("row survived a failed transaction: err = %v", err)
	}
}

func TestConstraintsAreEnforced(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "xot.db"))

	if _, err := db.Write.Exec(
		`INSERT INTO tasks (goal, status, cap_usd_micros, created_at_unix_ms) VALUES ('g', 'paused', 0, 0)`); err == nil {
		t.Error("tasks accepted status 'paused', which the CHECK does not list")
	}
	if _, err := db.Write.Exec(
		`INSERT INTO messages (task_id, role, body, created_at_unix_ms) VALUES (999, 'user', 'b', 0)`); err == nil {
		t.Error("messages accepted a task_id with no task: foreign keys are off")
	}
}

func TestMemoryNoteIsFoundThroughFTS5(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "xot.db"))

	matches := func(query string) []string {
		t.Helper()
		rows, err := db.Read.Query(`SELECT path FROM memory_fts WHERE memory_fts MATCH ?`, query)
		if err != nil {
			t.Fatalf("MATCH %q: %v", query, err)
		}
		defer rows.Close()
		var paths []string
		for rows.Next() {
			var path string
			if err := rows.Scan(&path); err != nil {
				t.Fatal(err)
			}
			paths = append(paths, path)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return paths
	}

	if _, err := db.Write.Exec(`INSERT INTO memory_notes (path, body, updated_at_unix_ms)
		VALUES ('/memories/garden.md', 'Watering the tomatoes every morning', 0)`); err != nil {
		t.Fatal(err)
	}
	// 'water' only matches 'Watering' through the porter stemmer.
	if got := matches("water"); !slices.Equal(got, []string{"/memories/garden.md"}) {
		t.Errorf("after insert, MATCH water = %v", got)
	}

	if _, err := db.Write.Exec(
		`UPDATE memory_notes SET body = 'Two roses by the gate' WHERE path = '/memories/garden.md'`); err != nil {
		t.Fatal(err)
	}
	if got := matches("water"); len(got) != 0 {
		t.Errorf("after update, MATCH water = %v, want none", got)
	}
	if got := matches("rose"); !slices.Equal(got, []string{"/memories/garden.md"}) {
		t.Errorf("after update, MATCH rose = %v", got)
	}

	if _, err := db.Write.Exec(`DELETE FROM memory_notes WHERE path = '/memories/garden.md'`); err != nil {
		t.Fatal(err)
	}
	if got := matches("rose"); len(got) != 0 {
		t.Errorf("after delete, MATCH rose = %v, want none", got)
	}
}

func BenchmarkCommit(b *testing.B) {
	db := open(b, filepath.Join(b.TempDir(), "xot.db"))
	ctx := context.Background()
	for b.Loop() {
		if err := db.SetSetting(ctx, "benchmark", "value"); err != nil {
			b.Fatal(err)
		}
	}
}

func TestOpenUpgradesAVersion1DatabaseAndKeepsItsNotes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "xot.db")
	old, err := sql.Open("xot_sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(`CREATE TABLE memory_notes (id INTEGER PRIMARY KEY, path TEXT NOT NULL UNIQUE, body TEXT NOT NULL,
		updated_at_unix_ms INTEGER NOT NULL) STRICT;
		CREATE TABLE schedules (id INTEGER PRIMARY KEY, goal TEXT NOT NULL) STRICT;
		INSERT INTO memory_notes (path, body, updated_at_unix_ms) VALUES ('/memories/a.md', 'kept', 1);
		PRAGMA user_version = 1;`)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	db := open(t, path)

	var body, source string
	if err := db.Read.QueryRow(`SELECT body, source FROM memory_notes`).Scan(&body, &source); err != nil {
		t.Fatal(err)
	}
	if body != "kept" || source != "owner" {
		t.Errorf("note = %q from %q, want kept from owner", body, source)
	}
}

func TestOpenUpgradesAVersion2DatabaseAndKeepsItsSchedules(t *testing.T) {
	path := filepath.Join(t.TempDir(), "xot.db")
	old, err := sql.Open("xot_sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(`CREATE TABLE schedules (id INTEGER PRIMARY KEY, goal TEXT NOT NULL) STRICT;
		INSERT INTO schedules (goal) VALUES ('kept');
		PRAGMA user_version = 2;`)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	db := open(t, path)

	var goal string
	var pausedAt sql.NullInt64
	var countFrom int64
	if err := db.Read.QueryRow(`SELECT goal, paused_at_unix_ms, failure_count_from_unix_ms FROM schedules`).Scan(&goal, &pausedAt, &countFrom); err != nil {
		t.Fatal(err)
	}
	if goal != "kept" || pausedAt.Valid || countFrom != 0 {
		t.Errorf("schedule = %q paused %v from %d, want kept, not paused, from 0", goal, pausedAt, countFrom)
	}
}

func TestOpenUpgradesAVersion3DatabaseAndKeepsItsSchedules(t *testing.T) {
	path := filepath.Join(t.TempDir(), "xot.db")
	old, err := sql.Open("xot_sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(`CREATE TABLE schedules (id INTEGER PRIMARY KEY, goal TEXT NOT NULL) STRICT;
		INSERT INTO schedules (goal) VALUES ('kept');
		PRAGMA user_version = 3;`)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	db := open(t, path)

	var goal string
	var url, hash sql.NullString
	if err := db.Read.QueryRow(`SELECT goal, watch_url, watch_hash FROM schedules`).Scan(&goal, &url, &hash); err != nil {
		t.Fatal(err)
	}
	if goal != "kept" || url.Valid || hash.Valid {
		t.Errorf("schedule = %q url %v hash %v, want kept with no watcher", goal, url, hash)
	}
}
