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

func (g *Group) Start(log *slog.Logger, changed func() <-chan struct{}, claim func() (func() error, time.Duration, error)) {
	ctx, cancel := context.WithCancel(context.Background())
	g.cancel = cancel
	g.wg.Go(func() {
		// A job can reschedule itself without appending a hub event.
		completed := make(chan struct{}, 1)
		for ctx.Err() == nil {
			events := changed()
			job, delay, err := claim()
			if err != nil {
				if !errors.Is(err, sql.ErrNoRows) {
					log.Error("claim delivery", "err", err)
				}
				delay = time.Second
			} else if job != nil {
				g.wg.Go(func() {
					if err := job(); err != nil {
						log.Error("delivery", "err", err)
					}
					select {
					case completed <- struct{}{}:
					default:
					}
				})
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-events:
			case <-completed:
			case <-time.After(min(delay, time.Second)):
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
