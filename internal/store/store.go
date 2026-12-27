// Package store keeps Heimdall in SQLite: the append-only event log that all hub
// state is folded from, and side tables for secrets that must stay out of the log.
package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"net/url"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Migrations only go forward; to undo one, add another.
var migrations = []string{"0001_baseline.sql", "0002_spent_codes.sql", "0003_wake_secrets.sql", "0004_interactions.sql", "0005_grant_tools.sql", "0006_remove_bridge.sql", "0007_agents.sql"}

// Event is one row of the log.
type Event struct {
	Seq   int64           `json:"seq"`
	At    time.Time       `json:"at"`
	Type  string          `json:"type"`
	Actor string          `json:"actor"`
	Data  json.RawMessage `json:"data"`
}

type Store struct {
	db *sql.DB
}

// Open opens the SQLite file at path and brings its schema up to date.
func Open(ctx context.Context, path string) (*Store, error) {
	q := url.Values{}
	// busy_timeout first: switching to WAL needs a lock another process may hold.
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_txlock", "immediate")
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	// One connection serializes writers, which SQLite needs anyway.
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(ctx, path); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// DB is for the side tables (subscriptions, OAuth); the event log goes through Append.
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) migrate(ctx context.Context, path string) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at_ms INTEGER NOT NULL)`); err != nil {
		return err
	}
	var current int
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current); err != nil {
		return err
	}
	if current > len(migrations) {
		return fmt.Errorf("database schema is version %d, newer than this heimdall knows (%d); upgrade heimdall", current, len(migrations))
	}
	if current > 0 && current < len(migrations) {
		// Older builds cannot read a migrated file, so keep one they can restore.
		if err := Backup(ctx, path, fmt.Sprintf("%s.v%d-%d.bak", path, current, time.Now().UnixMilli())); err != nil {
			return fmt.Errorf("back up before migrating: %w", err)
		}
	}
	for v := current + 1; v <= len(migrations); v++ {
		raw, err := migrationFiles.ReadFile("migrations/" + migrations[v-1])
		if err != nil {
			return err
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(raw)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %d: %w", v, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at_ms) VALUES (?, ?)`, v, time.Now().UnixMilli()); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// WakeSecret holds the credentials a wake config needs; they live in a side table, not the log.
type WakeSecret struct {
	Bearer, Secret, Token string
}

// Append writes one event and returns it with its sequence number. also, when set, changes side
// tables in the same transaction.
func (s *Store) Append(ctx context.Context, typ, actor string, data any, also func(*sql.Tx) error) (Event, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return Event{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Event{}, err
	}
	defer tx.Rollback()
	at := time.Now().UTC().Truncate(time.Millisecond)
	var seq int64
	err = tx.QueryRowContext(ctx, `INSERT INTO events (at_ms, type, actor, data) VALUES (?, ?, ?, ?) RETURNING seq`,
		at.UnixMilli(), typ, actor, string(raw)).Scan(&seq)
	if err != nil {
		return Event{}, err
	}
	if also != nil {
		if err := also(tx); err != nil {
			return Event{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Event{}, err
	}
	return Event{Seq: seq, At: at, Type: typ, Actor: actor, Data: raw}, nil
}

// SaveWakeSecret replaces an agent's wake credentials; empty ones need no row.
func SaveWakeSecret(tx *sql.Tx, agent string, ws WakeSecret) error {
	if ws == (WakeSecret{}) {
		_, err := tx.Exec(`DELETE FROM wake_secrets WHERE agent = ?`, agent)
		return err
	}
	_, err := tx.Exec(`INSERT OR REPLACE INTO wake_secrets (agent, bearer, secret, token) VALUES (?, ?, ?, ?)`, agent, ws.Bearer, ws.Secret, ws.Token)
	return err
}

// Disconnect ends an agent's OAuth grants and forgets its callbacks and wake credentials.
func Disconnect(tx *sql.Tx, agent string) error {
	if _, err := tx.Exec(`UPDATE oauth_grants SET revoked_ms = ? WHERE agent = ? AND revoked_ms IS NULL`, time.Now().UnixMilli(), agent); err != nil {
		return err
	}
	for _, table := range []string{"event_subs", "verified_callbacks", "wake_secrets"} {
		if _, err := tx.Exec(`DELETE FROM `+table+` WHERE agent = ?`, agent); err != nil {
			return err
		}
	}
	return nil
}

// WakeSecrets returns every stored wake secret by agent.
func (s *Store) WakeSecrets(ctx context.Context) (map[string]WakeSecret, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent, bearer, secret, token FROM wake_secrets`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]WakeSecret{}
	for rows.Next() {
		var id string
		var ws WakeSecret
		if err := rows.Scan(&id, &ws.Bearer, &ws.Secret, &ws.Token); err != nil {
			return nil, err
		}
		out[id] = ws
	}
	return out, rows.Err()
}

// Since returns every event after seq, oldest first.
func (s *Store) Since(ctx context.Context, seq int64) ([]Event, error) {
	var out []Event
	err := s.Replay(ctx, seq, func(e Event) error { out = append(out, e); return nil })
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Replay holds the database connection while visiting events in log order.
func (s *Store) Replay(ctx context.Context, seq int64, visit func(Event) error) error {
	rows, err := s.db.QueryContext(ctx, `SELECT seq, at_ms, type, actor, data FROM events WHERE seq > ? ORDER BY seq`, seq)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var e Event
		var ms int64
		var data []byte
		if err := rows.Scan(&e.Seq, &ms, &e.Type, &e.Actor, &data); err != nil {
			return err
		}
		e.At = time.UnixMilli(ms).UTC()
		e.Data = data
		if err := visit(e); err != nil {
			return err
		}
	}
	return rows.Err()
}
