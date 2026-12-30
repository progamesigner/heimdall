package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/progamesigner/heimdall/internal/testpg"
)

// Protects data this build cannot read: a database with another schema is refused, unchanged.
func TestOpenRefusesAnotherSchema(t *testing.T) {
	for name, setup := range map[string]string{
		"unversioned":   `CREATE TABLE events (seq INTEGER PRIMARY KEY)`,
		"other version": `CREATE TABLE schema_version(version integer); INSERT INTO schema_version VALUES(99)`,
	} {
		t.Run(name, func(t *testing.T) {
			dsn := testpg.URL(t)
			db, err := sql.Open("pgx", dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(setup); err != nil {
				t.Fatal(err)
			}
			if st, err := Open(t.Context(), dsn); err == nil {
				_ = st.Close()
				t.Fatal("opened a database with another schema")
			}
			var tables int
			if err := db.QueryRow(`SELECT COUNT(*) FROM pg_tables WHERE schemaname=current_schema()`).Scan(&tables); err != nil || tables != 1 {
				t.Fatalf("refused database changed: %d tables, %v", tables, err)
			}
		})
	}
}

func TestReplayStopsOnVisitorErrorAndReleasesConnection(t *testing.T) {
	s, err := Open(t.Context(), testpg.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.DB().SetMaxOpenConns(1)
	tx, err := Begin(t.Context(), s.DB())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range 3 {
		if _, err := AppendTx(t.Context(), tx, "test", "owner", i); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// A leaked connection would block the read below, so only the reads are timed, not the disk.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stop := errors.New("stop")
	var visited []int64
	err = Replay(ctx, s.DB(), 1, func(e Event) error {
		visited = append(visited, e.Seq)
		return stop
	})
	if err != stop || !slices.Equal(visited, []int64{2}) {
		t.Fatalf("visited %v: %v", visited, err)
	}
	var events []int64
	err = Replay(ctx, s.DB(), 1, func(e Event) error { events = append(events, e.Seq); return nil })
	if err != nil || !slices.Equal(events, []int64{2, 3}) {
		t.Fatalf("read after stop: %v %v", events, err)
	}
}

func TestConcurrentSchemaCreation(t *testing.T) {
	dsn := testpg.URL(t)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			st, err := Open(t.Context(), dsn)
			if err != nil {
				t.Error(err)
				return
			}
			defer st.Close()
			if err := Replay(t.Context(), st.DB(), 0, func(Event) error { return nil }); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

func TestUpgradeKeepsEventAndRevision(t *testing.T) {
	dsn := testpg.URL(t)
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(schema + `INSERT INTO schema_version VALUES (1,42);
 INSERT INTO events(at_ms,type,actor,data) VALUES (1700000000123,'test','owner','{"id":42}')`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		st, err := Open(t.Context(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		st.Close()
		var valid bool
		if err := db.QueryRow(`SELECT extract(epoch FROM created_at)*1000=1700000000123
 AND data->>'id'='42' FROM event WHERE seq=1`).Scan(&valid); err != nil || !valid {
			t.Fatal(valid, err)
		}
		var revision, migration int
		if err := db.QueryRow("SELECT revision,migration FROM schema_version").Scan(&revision, &migration); err != nil || revision != 42 || migration != 2 {
			t.Fatal(revision, migration, err)
		}
	}
}

func TestGrantConstraints(t *testing.T) {
	s, err := Open(t.Context(), testpg.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db := s.DB()
	if _, err := db.Exec(`INSERT INTO oauth_request(id,human_code,client_id,client_name,redirect_host,localhost,created_at,expires,status,redirect_uri,state,challenge,resource,issuer,csrf)
 VALUES ('id','','','','',false,now(),now(),'pending','','','','','','')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO oauth_grant(id,client_id,client_name,redirect_host,agent,resource,created_at) VALUES ('g','','','','','',now())"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"UPDATE oauth_request SET grant_id='missing'",
		"UPDATE oauth_request SET status='aproved'",
		"INSERT INTO oauth_token(hash,grant_id,kind,expires_at) VALUES ('h','g','other',now())",
	} {
		if _, err := db.Exec(q); err == nil {
			t.Error("accepted", q)
		}
	}
}
