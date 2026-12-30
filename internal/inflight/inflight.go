// Package inflight runs leased jobs until shutdown and drains outstanding requests.
package inflight

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"
)

type Group struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func (g *Group) Start(log *slog.Logger, claim func() (func() error, error)) {
	ctx, cancel := context.WithCancel(context.Background())
	g.cancel = cancel
	g.wg.Go(func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for ctx.Err() == nil {
			job, err := claim()
			if err == nil {
				g.wg.Go(func() {
					if err := job(); err != nil {
						log.Error("delivery", "err", err)
					}
				})
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				log.Error("claim delivery", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

func (g *Group) Stop() { g.cancel() }
func (g *Group) Wait() { g.wg.Wait() }

func Idle(db *sql.DB, table string) {
	for {
		var empty bool
		if err := db.QueryRow("SELECT NOT EXISTS (SELECT FROM " + table + ")").Scan(&empty); err != nil || empty {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}
