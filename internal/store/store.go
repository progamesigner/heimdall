// Package store keeps Heimdall in PostgreSQL: the append-only event log that all hub
// state is folded from, and side tables for secrets that must stay out of the log.
package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

//go:embed schema.sql
var schema string

//go:embed migrations/*.sql
var migrations embed.FS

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
	db.SetMaxOpenConns(10)
	s := &Store{db: db}
	if err := s.prepare(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// DB is for the side tables (subscriptions, OAuth); the event log goes through AppendTx.
func (s *Store) DB() *sql.DB { return s.db }

// Begin serializes commands through commit, including sequence allocation and schema creation.
func Begin(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	return begin(ctx, db, false)
}

func begin(ctx context.Context, db *sql.DB, migrating bool) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	if migrating {
		if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout = '3s'"); err != nil {
			tx.Rollback()
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(current_schema()::regnamespace::oid::bigint)`); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func (s *Store) prepare(ctx context.Context) error {
	tx, err := begin(ctx, s.db, true)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var empty bool
	if err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT FROM pg_class WHERE relnamespace = current_schema()::regnamespace)`).Scan(&empty); err != nil {
		return err
	}
	if empty {
		if _, err := tx.ExecContext(ctx, schema+"INSERT INTO schema_version (version) VALUES (1)"); err != nil {
			return err
		}
	}
	// v0.2.0 requires version 1 and uses revision to invalidate the hub cache.
	var version, applied int
	if err := tx.QueryRowContext(ctx, `SELECT version, COALESCE((to_jsonb(v)->>'migration')::integer,0) FROM schema_version v`).Scan(&version, &applied); err != nil {
		return err
	}
	files, err := migrations.ReadDir("migrations")
	if err != nil {
		return err
	}
	// The contract release removes only the v0.2.0 interface.
	if version == 2 && applied == 3 {
		return tx.Commit()
	}
	if version != 1 || applied < 0 || applied > len(files) {
		return fmt.Errorf("unsupported database schema version %d migration %d", version, applied)
	}
	for i := applied + 1; i <= len(files); i++ {
		path := fmt.Sprintf("migrations/%03d.sql", i)
		script, err := migrations.ReadFile(path)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, string(script)); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE schema_version SET migration=$1", i); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// WakeSecret holds the credentials a wake config needs; they live in a side table, not the log.
type WakeSecret struct {
	Bearer, Secret, Token string
}

// AppendTx writes one event in the caller's transaction.
func AppendTx(ctx context.Context, tx *sql.Tx, typ, actor string, data any) (Event, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return Event{}, err
	}
	var seq int64
	var at time.Time
	err = tx.QueryRowContext(ctx, `INSERT INTO event(created_at,type,actor,data)
 VALUES (date_trunc('milliseconds',clock_timestamp()),$1,$2,$3) RETURNING seq,created_at`, typ, actor, string(raw)).Scan(&seq, &at)
	if err != nil {
		return Event{}, err
	}
	return Event{Seq: seq, At: at.UTC(), Type: typ, Actor: actor, Data: raw}, nil
}

// SaveWakeSecret replaces an agent's wake credentials; empty ones need no row.
func SaveWakeSecret(tx *sql.Tx, agent string, ws WakeSecret) error {
	if ws == (WakeSecret{}) {
		_, err := tx.Exec(`DELETE FROM wake_secret WHERE agent = $1`, agent)
		return err
	}
	_, err := tx.Exec(`INSERT INTO wake_secret (agent, bearer, secret, token) VALUES ($1, $2, $3, $4) ON CONFLICT (agent) DO UPDATE SET bearer = excluded.bearer, secret = excluded.secret, token = excluded.token`, agent, ws.Bearer, ws.Secret, ws.Token)
	return err
}

// Disconnect ends an agent's OAuth grants and forgets its callbacks and wake credentials.
func Disconnect(tx *sql.Tx, agent string) error {
	if _, err := tx.Exec(`UPDATE oauth_grant SET revoked_at = $1 WHERE agent = $2 AND revoked_at IS NULL`, time.Now(), agent); err != nil {
		return err
	}
	for _, table := range []string{"event_sub", "verified_callback", "wake_secret", "wake"} {
		if _, err := tx.Exec(`DELETE FROM `+table+` WHERE agent = $1`, agent); err != nil {
			return err
		}
	}
	return nil
}

// WakeSecrets returns every stored wake secret by agent.
func WakeSecrets(ctx context.Context, tx *sql.Tx) (map[string]WakeSecret, error) {
	rows, err := tx.QueryContext(ctx, `SELECT agent, bearer, secret, token FROM wake_secret`)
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

// Replay holds the database connection while visiting events in log order.
func Replay(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, seq int64, visit func(Event) error) error {
	rows, err := db.QueryContext(ctx, `SELECT seq, created_at, type, actor, data FROM event WHERE seq > $1 ORDER BY seq`, seq)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var e Event
		var at time.Time
		var data []byte
		if err := rows.Scan(&e.Seq, &at, &e.Type, &e.Actor, &data); err != nil {
			return err
		}
		e.At = at.UTC()
		e.Data = data
		if err := visit(e); err != nil {
			return err
		}
	}
	return rows.Err()
}
