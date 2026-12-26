package hub_test

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/progamesigner/heimdall/internal/hub"
)

func TestBoundApprovalSingleUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	h := open(t, path)
	me, _, _ := h.AddResident(hub.ResidentInput{Name: "a"})
	other, _, _ := h.AddResident(hub.ResidentInput{Name: "b"})
	request := func(binding string) string {
		a, _, err := h.RequestApproval(me.ID, hub.ApprovalInput{Action: "update", Binding: binding}, me)
		if err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	id := request("exact")
	if h.ConsumeApproval(me, id, "exact") == nil {
		t.Fatal("pending permission")
	}
	for _, i := range []string{id, request("")} {
		if _, err := h.DecideApproval(i, "approve", time.Now()); err != nil {
			t.Fatal(err)
		}
		if i != id && h.ConsumeApproval(me, i, "") == nil {
			t.Fatal("ordinary approval granted tool access")
		}
	}
	if h.ConsumeApproval(other, id, "exact") == nil || h.ConsumeApproval(me, id, "changed") == nil {
		t.Fatal("different subject or arguments")
	}
	var successes atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if h.ConsumeApproval(me, id, "exact") == nil {
				successes.Add(1)
			}
		})
	}
	wg.Wait()
	if successes.Load() != 1 {
		t.Fatal(successes.Load())
	}
	if open(t, path).ConsumeApproval(me, id, "exact") == nil {
		t.Fatal("reused after replay")
	}
}
