// Package store keeps Heimdall in PostgreSQL: the append-only event log that all hub
// state is folded from, and side tables for secrets that must stay out of the log.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

//go:embed schema.sql
var schema string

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

func Open(ctx context.Context, dsn string) (*Store, error) {
	if dsn == "" {
		return nil, errors.New("HEIMDALL_DATABASE_URL is required")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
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

// Begin serializes commands through commit, including sequence allocation and schema creation.
func Begin(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(current_schema()::regnamespace::oid::bigint)`); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func (s *Store) prepare(ctx context.Context) error {
	tx, err := Begin(ctx, s.db)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var empty bool
	if err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT FROM pg_class WHERE relnamespace = current_schema()::regnamespace)`).Scan(&empty); err != nil {
		return err
	}
	if empty {
		if _, err := tx.ExecContext(ctx, schema+fmt.Sprintf("INSERT INTO schema_version (version) VALUES (%d)", schemaVersion)); err != nil {
			return err
		}
		return tx.Commit()
	}
	var version int
	if err := tx.QueryRowContext(ctx, `SELECT version FROM schema_version`).Scan(&version); err != nil {
		return err
	}
	if version != schemaVersion {
		return fmt.Errorf("database schema is version %d, but this heimdall needs %d", version, schemaVersion)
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
	tx, err := Begin(ctx, s.db)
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
	var seq, ms int64
	err = tx.QueryRowContext(ctx, `INSERT INTO events(at_ms,type,actor,data)
 VALUES (floor(extract(epoch FROM clock_timestamp())*1000),$1,$2,$3) RETURNING seq,at_ms`, typ, actor, string(raw)).Scan(&seq, &ms)
	if err != nil {
		return Event{}, err
	}
	return Event{Seq: seq, At: time.UnixMilli(ms).UTC(), Type: typ, Actor: actor, Data: raw}, nil
}

// SaveWakeSecret replaces an agent's wake credentials; empty ones need no row.
func SaveWakeSecret(tx *sql.Tx, agent string, ws WakeSecret) error {
	if ws == (WakeSecret{}) {
		_, err := tx.Exec(`DELETE FROM wake_secrets WHERE agent = $1`, agent)
		return err
	}
	_, err := tx.Exec(`INSERT INTO wake_secrets (agent, bearer, secret, token) VALUES ($1, $2, $3, $4) ON CONFLICT (agent) DO UPDATE SET bearer = excluded.bearer, secret = excluded.secret, token = excluded.token`, agent, ws.Bearer, ws.Secret, ws.Token)
	return err
}

// Disconnect ends an agent's OAuth grants and forgets its callbacks and wake credentials.
func Disconnect(tx *sql.Tx, agent string) error {
	if _, err := tx.Exec(`UPDATE oauth_grants SET revoked_ms = $1 WHERE agent = $2 AND revoked_ms IS NULL`, time.Now().UnixMilli(), agent); err != nil {
		return err
	}
	for _, table := range []string{"event_subs", "verified_callbacks", "wake_secrets", "wakes"} {
		if _, err := tx.Exec(`DELETE FROM `+table+` WHERE agent = $1`, agent); err != nil {
			return err
		}
	}
	return nil
}

// WakeSecrets returns every stored wake secret by agent.
func WakeSecrets(ctx context.Context, tx *sql.Tx) (map[string]WakeSecret, error) {
	rows, err := tx.QueryContext(ctx, `SELECT agent, bearer, secret, token FROM wake_secrets`)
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
	return Replay(ctx, s.db, seq, visit)
}

func Replay(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, seq int64, visit func(Event) error) error {
	rows, err := db.QueryContext(ctx, `SELECT seq, at_ms, type, actor, data FROM events WHERE seq > $1 ORDER BY seq`, seq)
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
