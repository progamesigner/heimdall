// Package store keeps Heimdall in PostgreSQL: the append-only event log that all hub
// state is folded from, and side tables for secrets that must stay out of the log.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"os"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/progamesigner/heimdall/internal/db/heimdall/public/table"
)

//go:generate go tool jet -dsn=$DATABASE_URL -path=../db -skip-model -ignore-tables=schema_migrations

func init() {
	// Resolve tables through the connection's search_path.
	table.UseSchema("")
}

func Row(db interface{ QueryRow(string, ...any) *sql.Row }, stmt pg.Statement) *sql.Row {
	query, args := stmt.Sql()
	return db.QueryRow(query, args...)
}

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

const silence = 10 * time.Second

// conn fails when PostgreSQL stays silent, whichever query is waiting; a long reply keeps it alive.
type conn struct{ net.Conn }

func (c conn) Read(b []byte) (int, error) {
	_ = c.SetReadDeadline(time.Now().Add(silence))
	n, err := c.Conn.Read(b)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		_ = c.Close() // pgx may read again, which would start another wait
	}
	return n, err
}

func (c conn) Write(b []byte) (int, error) {
	_ = c.SetWriteDeadline(time.Now().Add(silence))
	return c.Conn.Write(b)
}

func Open(dsn string) (*Store, error) {
	if dsn == "" {
		return nil, errors.New("database_url is required")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	// A replica that vanishes inside a transaction must not keep the command lock.
	if _, ok := cfg.RuntimeParams["idle_in_transaction_session_timeout"]; !ok {
		cfg.RuntimeParams["idle_in_transaction_session_timeout"] = "5s"
	}
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{Timeout: silence}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return conn{c}, nil
	}
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(10)
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// DB is for the side tables (subscriptions, OAuth); the event log goes through AppendTx.
func (s *Store) DB() *sql.DB { return s.db }

// Begin serializes commands through commit, including sequence allocation.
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
	e := table.Event
	query, args := e.INSERT(e.CreatedAt, e.Type, e.Actor, e.Data).
		VALUES(pg.DATE_TRUNC(pg.MILLISECOND, pg.Func("clock_timestamp")), typ, actor, string(raw)).
		RETURNING(e.Seq, e.CreatedAt).Sql()
	err = tx.QueryRowContext(ctx, query, args...).Scan(&seq, &at)
	if err != nil {
		return Event{}, err
	}
	return Event{Seq: seq, At: at.UTC(), Type: typ, Actor: actor, Data: raw}, nil
}

// SaveWakeSecret replaces an agent's wake credentials; empty ones need no row.
func SaveWakeSecret(tx *sql.Tx, agent string, ws WakeSecret) error {
	w := table.WakeSecret
	if ws == (WakeSecret{}) {
		_, err := w.DELETE().WHERE(w.Agent.EQ(pg.String(agent))).Exec(tx)
		return err
	}
	_, err := w.INSERT(w.Agent, w.Bearer, w.Secret, w.Token).VALUES(agent, ws.Bearer, ws.Secret, ws.Token).
		ON_CONFLICT(w.Agent).DO_UPDATE(pg.SET(w.Bearer.SET(w.EXCLUDED.Bearer), w.Secret.SET(w.EXCLUDED.Secret), w.Token.SET(w.EXCLUDED.Token))).Exec(tx)
	return err
}

// Disconnect ends an agent's OAuth grants and forgets its callbacks and wake credentials.
func Disconnect(tx *sql.Tx, agent string) error {
	g, sub, cb, secret, w := table.OAuthGrant, table.EventSub, table.VerifiedCallback, table.WakeSecret, table.Wake
	id := pg.String(agent)
	for _, stmt := range []pg.Statement{
		g.UPDATE(g.RevokedAt).SET(time.Now()).WHERE(g.Agent.EQ(id).AND(g.RevokedAt.IS_NULL())),
		sub.DELETE().WHERE(sub.Agent.EQ(id)),
		cb.DELETE().WHERE(cb.Agent.EQ(id)),
		secret.DELETE().WHERE(secret.Agent.EQ(id)),
		w.DELETE().WHERE(w.Agent.EQ(id)),
	} {
		if _, err := stmt.Exec(tx); err != nil {
			return err
		}
	}
	return nil
}

// WakeSecrets returns every stored wake secret by agent.
func WakeSecrets(ctx context.Context, tx *sql.Tx) (map[string]WakeSecret, error) {
	w := table.WakeSecret
	query, args := pg.SELECT(w.Agent, w.Bearer, w.Secret, w.Token).FROM(w).Sql()
	rows, err := tx.QueryContext(ctx, query, args...)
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
	e := table.Event
	query, args := pg.SELECT(e.Seq, e.CreatedAt, e.Type, e.Actor, e.Data).FROM(e).WHERE(e.Seq.GT(pg.Int64(seq))).ORDER_BY(e.Seq.ASC()).Sql()
	rows, err := db.QueryContext(ctx, query, args...)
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
