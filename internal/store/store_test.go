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

// Protects data this build cannot read: a database with another schema is refused, unchanged.
func TestOpenRefusesAnotherSchema(t *testing.T) {
	for name, setup := range map[string]string{
		"unversioned":   `CREATE TABLE events (seq INTEGER PRIMARY KEY)`,
		"other version": `CREATE TABLE events (seq INTEGER PRIMARY KEY); PRAGMA user_version = 99`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "heimdall.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(setup); err != nil {
				t.Fatal(err)
			}
			if st, err := Open(t.Context(), path); err == nil {
				_ = st.Close()
				t.Fatal("opened a database with another schema")
			}
			if err := Backup(t.Context(), path, path+".bak"); err == nil {
				t.Fatal("backed up a database that cannot be restored")
			}
			var tables int
			if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE type = 'table'`).Scan(&tables); err != nil || tables != 1 {
				t.Fatalf("refused database changed: %d tables, %v", tables, err)
			}
		})
	}
}

func TestReplayStopsOnVisitorErrorAndReleasesConnection(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "replay.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := range 3 {
		if _, err := s.Append(t.Context(), "test", "owner", i, nil); err != nil {
			t.Fatal(err)
		}
	}
	// A leaked connection would block the read below, so only the reads are timed, not the disk.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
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
