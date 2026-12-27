package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestUpgradeBaselinePreservesOAuthData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "heimdall.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	baseline, err := migrationFiles.ReadFile("migrations/0001_baseline.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(baseline)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
  CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at_ms INTEGER NOT NULL);
  INSERT INTO schema_migrations VALUES (1, 0);
  INSERT INTO oauth_grants VALUES ('grant', 'client', 'app', 'app.example', 'app', 'https://hub.example/mcp', 0, NULL);
  INSERT INTO oauth_tokens VALUES ('token-hash', 'grant', 'access', 1000, NULL);
 `); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := st.DB().QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != len(migrations) {
		t.Fatal("schema did not advance", version)
	}
	var grant string
	if err := st.DB().QueryRow(`SELECT grant_id FROM oauth_tokens WHERE hash = 'token-hash'`).Scan(&grant); err != nil {
		t.Fatal(err)
	}
	if grant != "grant" {
		t.Fatal("existing OAuth token changed", grant)
	}
	if _, err := st.DB().Exec(`INSERT INTO oauth_spent_codes VALUES ('code-hash', 'grant', 1000)`); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.DB().QueryRow(`SELECT grant_id FROM oauth_spent_codes WHERE hash = 'code-hash'`).Scan(&grant); err != nil {
		t.Fatal(err)
	}
	if grant != "grant" {
		t.Fatal("spent code did not survive reopening", grant)
	}
}

func TestReplayStopsOnVisitorErrorAndReleasesConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "replay.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := range 3 {
		if _, err := s.Append(ctx, "test", "owner", i, nil); err != nil {
			t.Fatal(err)
		}
	}
	stop := errors.New("stop")
	var visited []int64
	err = s.Replay(ctx, 1, func(e Event) error {
		visited = append(visited, e.Seq)
		return stop
	})
	if err != stop || !slices.Equal(visited, []int64{2}) {
		t.Fatalf("visited %v: %v", visited, err)
	}
	events, err := s.Since(ctx, 1)
	if err != nil || len(events) != 2 || events[1].Seq != 3 {
		t.Fatalf("read after stop: %v %v", events, err)
	}
}
