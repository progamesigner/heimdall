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
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Migrations only go forward; to undo one, add another.
var migrations = []string{"0001_baseline.sql", "0002_spent_codes.sql", "0003_wake_secrets.sql", "0004_interactions.sql", "0005_grant_tools.sql"}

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
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// DB is for the side tables (subscriptions, OAuth); the event log goes through Append.
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) migrate(ctx context.Context) error {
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
	for v := current + 1; v <= len(migrations); v++ {
		raw, err := migrationFiles.ReadFile("migrations/" + migrations[v-1])
		if err != nil {
			return err
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		for stmt := range strings.SplitSeq(string(raw), ";") {
			if strings.TrimSpace(stripComments(stmt)) == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("migration %d: %w", v, err)
			}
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

func stripComments(stmt string) string {
	var keep []string
	for line := range strings.SplitSeq(stmt, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			keep = append(keep, line)
		}
	}
	return strings.Join(keep, "\n")
}

// WakeSecret holds the credentials a wake config needs; they live in a side table, not the log.
type WakeSecret struct {
	Bearer, Secret, Token string
}

// Append writes one event and returns it with its sequence number.
func (s *Store) Append(ctx context.Context, typ, actor string, data any) (Event, error) {
	return s.AppendWake(ctx, typ, actor, data, "", nil)
}

// AppendWake writes one event and, when ws is set, the resident's wake secret in the same transaction.
func (s *Store) AppendWake(ctx context.Context, typ, actor string, data any, resident string, ws *WakeSecret) (Event, error) {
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
	if ws != nil {
		q, args := `DELETE FROM wake_secrets WHERE resident = ?`, []any{resident}
		if *ws != (WakeSecret{}) {
			q, args = `INSERT OR REPLACE INTO wake_secrets (resident, bearer, secret, token) VALUES (?, ?, ?, ?)`, []any{resident, ws.Bearer, ws.Secret, ws.Token}
		}
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return Event{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Event{}, err
	}
	return Event{Seq: seq, At: at, Type: typ, Actor: actor, Data: raw}, nil
}

// WakeSecrets returns every stored wake secret by resident.
func (s *Store) WakeSecrets(ctx context.Context) (map[string]WakeSecret, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT resident, bearer, secret, token FROM wake_secrets`)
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
	rows, err := s.db.QueryContext(ctx, `SELECT seq, at_ms, type, actor, data FROM events WHERE seq > ? ORDER BY seq`, seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var ms int64
		var data string
		if err := rows.Scan(&e.Seq, &ms, &e.Type, &e.Actor, &data); err != nil {
			return nil, err
		}
		e.At = time.UnixMilli(ms).UTC()
		e.Data = json.RawMessage(data)
		out = append(out, e)
	}
	return out, rows.Err()
}

// RevokeResident removes connections and callback secrets before a resident ID can be reused.
func (s *Store) RevokeResident(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_grants SET revoked_ms = ? WHERE resident = ? AND revoked_ms IS NULL`, time.Now().UnixMilli(), id); err != nil {
		return err
	}
	for _, table := range []string{"event_subs", "verified_callbacks", "wake_secrets"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE resident = ?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
