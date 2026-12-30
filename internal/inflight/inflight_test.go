package inflight

import (
	"database/sql"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestClaimSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g Group
		changed := make(chan struct{})
		var calls atomic.Int32
		g.Start(slog.Default(), func() <-chan struct{} { return changed }, func() (func() error, time.Duration, error) {
			if calls.Add(1) == 3 {
				return nil, 25 * time.Millisecond, nil
			}
			return nil, 0, sql.ErrNoRows
		})
		defer func() { g.Stop(); g.Wait() }()
		check := func(n int32) {
			synctest.Wait()
			if got := calls.Load(); got != n {
				t.Fatalf("claims=%d, want %d", got, n)
			}
		}
		check(1)
		time.Sleep(999 * time.Millisecond)
		check(1)
		time.Sleep(time.Millisecond)
		check(2)
		changed <- struct{}{}
		check(3)
		time.Sleep(24 * time.Millisecond)
		check(3)
		time.Sleep(time.Millisecond)
		check(4)
	})
}
