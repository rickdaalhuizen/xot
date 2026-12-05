package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/mattn/go-sqlite3"
)

//go:embed schema.sql
var schema string

const driverName = "xot_sqlite3"

// busy_timeout comes first so the statements after it wait for a lock instead of failing.
const pragmas = `
PRAGMA busy_timeout = 5000;
PRAGMA journal_mode = WAL;
PRAGMA synchronous = FULL;
PRAGMA foreign_keys = ON;
PRAGMA wal_autocheckpoint = 1000;
`

func init() {
	sql.Register(driverName, &sqlite3.SQLiteDriver{
		ConnectHook: func(conn *sqlite3.SQLiteConn) error {
			_, err := conn.Exec(pragmas, nil)
			return err
		},
	})
}

type DB struct {
	// Write holds one connection: a statement on it outside Tx blocks while a Tx is open.
	Write *sql.DB
	Read  *sql.DB
}

func Open(path string) (*DB, error) {
	write, err := sql.Open(driverName, path)
	if err != nil {
		return nil, err
	}
	write.SetMaxOpenConns(1)
	read, err := sql.Open(driverName, path)
	if err != nil {
		return nil, err
	}
	db := &DB{Write: write, Read: read}
	if err := db.migrate(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func (db *DB) Close() error {
	return errors.Join(db.Read.Close(), db.Write.Close())
}

func (db *DB) migrate(ctx context.Context) error {
	var version int
	if err := db.Write.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > 4 {
		return fmt.Errorf("store: schema version %d is newer than this binary", version)
	}
	if version == 0 {
		return db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, schema+"PRAGMA user_version = 4;")
			return err
		})
	}
	if version < 2 {
		err := db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `ALTER TABLE memory_notes ADD COLUMN source TEXT NOT NULL DEFAULT 'owner' CHECK (length(source) >= 1); PRAGMA user_version = 2;`)
			return err
		})
		if err != nil {
			return err
		}
	}
	if version < 3 {
		err := db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `ALTER TABLE schedules ADD COLUMN paused_at_unix_ms INTEGER CHECK (paused_at_unix_ms IS NULL OR paused_at_unix_ms >= 0);
				ALTER TABLE schedules ADD COLUMN failure_count_from_unix_ms INTEGER NOT NULL DEFAULT 0 CHECK (failure_count_from_unix_ms >= 0);
				PRAGMA user_version = 3;`)
			return err
		})
		if err != nil {
			return err
		}
	}
	if version < 4 {
		return db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `ALTER TABLE schedules ADD COLUMN watch_url TEXT CHECK (watch_url IS NULL OR length(watch_url) BETWEEN 1 AND 2048);
				ALTER TABLE schedules ADD COLUMN watch_hash TEXT CHECK (watch_hash IS NULL OR length(watch_hash) = 64);
				PRAGMA user_version = 4;`)
			return err
		})
	}
	return nil
}

func (db *DB) Tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := db.Write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) Setting(ctx context.Context, key string) (string, error) {
	var value string
	err := db.Read.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	return value, err
}

func (db *DB) USDMicros(ctx context.Context, key string) (int64, error) {
	text, err := db.Setting(ctx, key)
	if err != nil {
		return 0, err
	}
	usd, err := strconv.ParseFloat(text, 64)
	if err != nil || usd < 0 || math.IsInf(usd, 0) || math.IsNaN(usd) {
		return 0, fmt.Errorf("setting %s = %q is not an amount in USD", key, text)
	}
	return int64(math.Round(usd * 1_000_000)), nil
}

func (db *DB) SetSetting(ctx context.Context, key, value string) error {
	_, err := db.Write.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at_unix_ms) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at_unix_ms = excluded.updated_at_unix_ms`,
		key, value, time.Now().UnixMilli())
	return err
}

// Backup writes a consistent copy of the database to path, which must not exist yet.
func (db *DB) Backup(ctx context.Context, path string) error {
	_, err := db.Write.ExecContext(ctx, `VACUUM INTO ?`, path)
	return err
}
