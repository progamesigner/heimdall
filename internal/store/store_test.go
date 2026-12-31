package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/progamesigner/heimdall/internal/testpg"
)

func TestReplayStopsOnVisitorErrorAndReleasesConnection(t *testing.T) {
	s, err := Open(testpg.URL(t))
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

func TestSessionAndGrantConstraints(t *testing.T) {
	s, err := Open(testpg.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db := s.DB()
	var idle string
	if err := db.QueryRow("SHOW idle_in_transaction_session_timeout").Scan(&idle); err != nil || idle != "5s" {
		t.Fatal(idle, err)
	}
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

func TestSilentDatabaseFails(t *testing.T) {
	t.Parallel()
	s, err := Open(testpg.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Now()
	if _, err := s.DB().Exec("SELECT pg_sleep(15)"); err == nil || time.Since(start) > silence+3*time.Second {
		t.Fatal("waited past the limit", time.Since(start), err)
	}
}
