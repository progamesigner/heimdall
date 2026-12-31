package server_test

import (
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/progamesigner/heimdall/internal/hub"
	"github.com/progamesigner/heimdall/internal/server"
	"github.com/progamesigner/heimdall/internal/testpg"
	"github.com/progamesigner/heimdall/internal/wake"
)

func pair(t *testing.T, opts ...opt) (*harness, *harness) {
	t.Helper()
	dsn := testpg.URL(t)
	opts = append(opts, func(c *server.Config) { c.DatabaseURL = dsn; c.PublicURL = "https://hub.example" })
	return start(t, opts...), start(t, opts...)
}

func TestReplicaReadsAndRevocation(t *testing.T) {
	a, b := pair(t)
	token := addAgent(t, a, "app", nil)
	a.assign("app", "first")
	if got := b.inbox(token); len(got) != 1 || got[0]["title"] != "first" {
		t.Fatal(got)
	}
	id := a.agentID("app")
	next, err := a.Hub.RotateToken(id)
	if err != nil {
		t.Fatal(err)
	}
	if b.rpc(token, "tools/list", nil).Status != http.StatusUnauthorized || b.rpc(next, "tools/list", nil).Status != http.StatusOK {
		t.Fatal("stale token mapping")
	}
	if err := a.Hub.RemoveAgent(id); err != nil {
		t.Fatal(err)
	}
	if b.rpc(next, "tools/list", nil).Status != http.StatusUnauthorized {
		t.Fatal("removed agent authenticated")
	}
}

// Protects reads that share a sync: each still sees what was committed before it asked.
func TestSharedSyncIsFresh(t *testing.T) {
	a, b := pair(t)
	addAgent(t, a, "app", nil)
	id := a.agentID("app")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				r, err := a.Hub.Send(hub.Owner, hub.SendInput{To: []string{id}, Type: "assignment", Title: "x"})
				if err == nil {
					err = b.Hub.Sync(t.Context())
				}
				if err == nil {
					_, err = b.Hub.Assignment(hub.Owner, r.ID)
				}
				if err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
}

func TestReplicaWrites(t *testing.T) {
	a, b := pair(t)
	addAgent(t, a, "app", nil)
	id := a.agentID("app")
	var wg sync.WaitGroup
	for _, h := range []*harness{a, b} {
		for i := range 80 {
			wg.Go(func() {
				in := hub.SendInput{To: []string{id}, Content: "message"}
				if i%2 == 0 {
					in.IdempotencyKey = "same"
				}
				if _, err := h.Hub.Send(hub.Owner, in); err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
	var pages []hub.Page
	for _, h := range []*harness{a, b} {
		if err := h.Hub.Sync(t.Context()); err != nil {
			t.Fatal(err)
		}
		page, err := h.Hub.Inbox(id, nil, 100)
		if err != nil || len(page.Items) != 81 || h.Hub.Seq() != 82 {
			t.Fatalf("items=%d seq=%d err=%v", len(page.Items), h.Hub.Seq(), err)
		}
		for i, it := range page.Items {
			if it.Seq != int64(i+2) {
				t.Fatalf("item %d seq %d", i, it.Seq)
			}
		}
		pages = append(pages, page)
	}
	now := time.Now()
	if !reflect.DeepEqual(pages[0], pages[1]) || !reflect.DeepEqual(a.Hub.Snapshot(now), b.Hub.Snapshot(now)) {
		t.Fatal("projections differ")
	}
}

func TestReplicaOAuth(t *testing.T) {
	a, b := pair(t)
	const redirect = "https://app.example/cb"
	client := register(t, a, redirect)
	for _, refresh := range []bool{false, true} {
		p := newPKCE()
		changed := a.Hub.Changed()
		id, csrf := authorize(t, b, client, redirect, p, url.Values{"resource": {"https://hub.example/mcp"}})
		select {
		case <-changed:
		case <-time.After(3 * time.Second):
			t.Fatal("new request did not wake owner")
		}
		loc := approveInBrowser(t, a, id, csrf, nil)
		repeat := func() {
			res, err := noFollow.Get(b.PublicURL + "/oauth/authorize/continue?request=" + id)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusFound || res.Header.Get("Location") != loc.String() {
				t.Fatal("redirect changed")
			}
		}
		repeat()
		form := url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "code": {loc.Query().Get("code")}, "code_verifier": {p.verifier}}
		if refresh {
			status, out := exchange(t, b, form)
			if status != http.StatusOK {
				t.Fatal(status)
			}
			form = url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {out["refresh_token"].(string)}}
		}
		var wg sync.WaitGroup
		var status [2]int
		for i, h := range []*harness{a, b} {
			wg.Go(func() { status[i], _ = exchange(t, h, form) })
		}
		wg.Wait()
		slices.Sort(status[:])
		if status != [2]int{http.StatusOK, http.StatusBadRequest} {
			t.Fatalf("refresh=%t statuses=%v", refresh, status)
		}
		repeat()
		if status, _ := exchange(t, b, form); status != http.StatusBadRequest {
			t.Fatal("replay succeeded")
		}
		grants, err := a.OAuth.Grants()
		if err != nil || len(grants) == 0 || grants[0].Revoked == nil {
			t.Fatal("replay did not revoke grant", err)
		}
	}
}

func TestReplicaWake(t *testing.T) {
	rx := newReceiver(t, nil)
	dsn := testpg.URL(t)
	opts := wake.Options{AllowInsecure: true, Debounce: 300 * time.Millisecond, Retries: 1}
	same := func(c *server.Config) { c.DatabaseURL = dsn; c.Wake = opts }
	a, b := start(t, same), start(t, same)
	tok := addAgent(t, a, "app", &hub.Wake{Type: "webhook", URL: rx.URL, Bearer: "old"})
	if b.rpc(tok, "tools/list", nil).Status != http.StatusOK {
		t.Fatal("agent missing")
	}
	if _, err := a.Hub.UpdateAgent("@app", hub.AgentInput{Wake: &hub.Wake{Type: "webhook", URL: rx.URL, Bearer: "new"}}); err != nil {
		t.Fatal(err)
	}
	// Both assignments must be queued before either replica can claim the burst.
	a.Waker.Stop()
	b.Waker.Stop()
	a.assign("app", "one")
	b.assign("app", "two")
	a.Waker = wake.New(a.Hub, slog.Default(), opts)
	b.Waker = wake.New(b.Hub, slog.Default(), opts)
	b.Waker.Idle()
	if got := rx.all(); len(got) != 1 || got[0].Header.Get("Authorization") != "Bearer new" || got[0].JSON["unacked"] != float64(2) {
		t.Fatal("unexpected wake", len(got))
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	c := start(t, same)
	c.Waker.Idle()
	if rx.count() != 1 {
		t.Fatal("restart redelivered completed wake")
	}
}

func TestReplicaReclaimsDelivery(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	rx := newReceiver(t, func(g got) (int, any) {
		if g.JSON["type"] == "verification" {
			return challengeEcho(g)
		}
		block := false
		first.Do(func() { block = true; close(entered) })
		if block {
			<-release
		}
		return http.StatusOK, nil
	})
	a, b := pair(t)
	defer close(release)
	b.Events.Stop()
	b.Events.Wait()
	token := addAgent(t, a, "dots", nil)
	a.rpc(token, "events/subscribe", map[string]any{"name": "inbox.message", "delivery": map[string]any{"mode": "webhook", "url": rx.URL, "secret": secret(t)}})
	a.assign("dots", "work")
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery did not start")
	}
	a.Events.Stop()
	if _, err := b.DB().Exec("UPDATE delivery SET lease=now()"); err != nil {
		t.Fatal(err)
	}
	b.Events.Start()
	b.Events.Settle()
	got := rx.all()
	if len(got) != 3 || got[1].Header.Get("webhook-id") != "evt_2" || got[2].Header.Get("webhook-id") != "evt_2" {
		t.Fatal("failed to reclaim the same event")
	}
}
