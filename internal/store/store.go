// Package store keeps Heimdall in SQLite: the append-only event log that all hub
// state is folded from, and side tables for secrets that must stay out of the log.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/url"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

// schemaVersion marks files that schema.sql created; change both together.
const schemaVersion = 1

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

// Open opens the SQLite file at path and creates its schema if it is new.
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
	if err := s.prepare(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// DB is for the side tables (subscriptions, OAuth); the event log goes through Append.
func (s *Store) DB() *sql.DB { return s.db }

// prepare creates the schema in an empty file and refuses one that holds a different schema.
func (s *Store) prepare(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var tables int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema`).Scan(&tables); err != nil {
		return err
	}
	if tables > 0 {
		return checkSchema(ctx, tx)
	}
	if _, err := tx.ExecContext(ctx, schema+fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

func checkSchema(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) error {
	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version != schemaVersion {
		return fmt.Errorf("database schema is version %d, but this heimdall needs %d; use a new data directory", version, schemaVersion)
	}
	return nil
}

// WakeSecret holds the credentials a wake config needs; they live in a side table, not the log.
type WakeSecret struct {
	Bearer, Secret, Token string
}

// Append writes one event and returns it with its sequence number. also, when set, changes side
// tables or adds events in the same transaction.
func (s *Store) Append(ctx context.Context, typ, actor string, data any, also func(*sql.Tx) error) (Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Event{}, err
	}
	defer tx.Rollback()
	e, err := AppendTx(ctx, tx, typ, actor, data)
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
	return e, nil
}

// AppendTx writes one event in the caller's transaction.
func AppendTx(ctx context.Context, tx *sql.Tx, typ, actor string, data any) (Event, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return Event{}, err
	}
	at := time.Now().UTC().Truncate(time.Millisecond)
	var seq int64
	err = tx.QueryRowContext(ctx, `INSERT INTO events (at_ms, type, actor, data) VALUES (?, ?, ?, ?) RETURNING seq`,
		at.UnixMilli(), typ, actor, string(raw)).Scan(&seq)
	if err != nil {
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
