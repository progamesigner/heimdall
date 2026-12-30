package owner

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/progamesigner/heimdall/internal/events"
	"github.com/progamesigner/heimdall/internal/hub"
	"github.com/progamesigner/heimdall/internal/oauth"
	"github.com/progamesigner/heimdall/internal/store"
	"github.com/progamesigner/heimdall/internal/testpg"
)

func TestPublicOldSnapshotDoesNotUseSameNameReplacement(t *testing.T) {
	api, st := newAPI(t)
	h := api.Hub
	old, _, err := h.AddAgent(hub.AgentInput{Name: ptr("Same")})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.RemoveAgent(old.ID); err != nil {
		t.Fatal(err)
	}
	next, _, err := h.AddAgent(hub.AgentInput{Name: ptr("Same")})
	if err != nil || next.ID == old.ID {
		t.Fatalf("replacement: %+v %v", next, err)
	}
	if _, err := h.Send(hub.Owner, hub.SendInput{To: []string{next.ID}, Content: "new private message"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec("INSERT INTO event_sub(id,agent,name,url,secret,expires_at) VALUES ($1, $2, $3, $4, $5, $6)", "new-sub", next.ID, events.EventName, "https://example.com", "secret", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	stale := api.public(old)
	current := api.public(next)
	if stale.ID != old.ID || stale.Name != old.Name || stale.Unacked != 0 || stale.Subscribed {
		t.Fatalf("old public snapshot includes replacement state: %+v", stale)
	}
	if current.Unacked != 1 || !current.Subscribed {
		t.Fatalf("missing current state: %+v", current)
	}
}

func newAPI(t testing.TB) (*API, *store.Store) {
	t.Helper()
	st, err := store.Open(t.Context(), testpg.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h, err := hub.New(t.Context(), st)
	if err != nil {
		t.Fatal(err)
	}
	api := API{Hub: h, Events: events.New(h, st.DB(), log, events.Options{}), OAuth: oauth.New(h, st.DB(), log, oauth.Config{})}
	return &api, st
}

func BenchmarkOwnerSnapshot(b *testing.B) {
	api, st := newAPI(b)
	for i := range 100 {
		r, _, err := api.Hub.AddAgent(hub.AgentInput{Name: ptr("Assistant")})
		if err != nil {
			b.Fatal(err)
		}
		if i == 0 {
			if _, err := st.DB().Exec("INSERT INTO event_sub(id,agent,name,url,secret,expires_at) VALUES ($1, $2, $3, $4, $5, $6)", "active", r.ID, events.EventName, "https://example.com", "secret", time.Now().Add(time.Hour)); err != nil {
				b.Fatal(err)
			}
		}
	}
	for b.Loop() {
		s, err := api.Snapshot()
		if err != nil {
			b.Fatal(err)
		}
		n := 0
		for _, r := range s.Agents {
			if r.Subscribed {
				n++
			}
		}
		if len(s.Agents) != 100 || n != 1 {
			b.Fatal(len(s.Agents), n)
		}
	}
}

func TestSnapshotSubscriptionExpiry(t *testing.T) {
	api, st := newAPI(t)
	for _, name := range []string{"expired", "active"} {
		r, _, err := api.Hub.AddAgent(hub.AgentInput{Name: ptr(name)})
		if err != nil {
			t.Fatal(err)
		}
		expiry := time.Now().Add(-time.Hour)
		if name == "active" {
			expiry = time.Now().Add(time.Hour)
		}
		if _, err := st.DB().Exec("INSERT INTO event_sub(id,agent,name,url,secret,expires_at) VALUES ($1, $2, $3, $4, $5, $6)", name, r.ID, events.EventName, "https://example.com", "secret", expiry); err != nil {
			t.Fatal(err)
		}
	}
	s, err := api.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Agents) != 2 {
		t.Fatal(s.Agents)
	}
	for _, r := range s.Agents {
		if r.Subscribed != (r.Name == "active") {
			t.Errorf("%s subscribed=%v", r.Name, r.Subscribed)
		}
	}
}

func ptr(s string) *string { return &s }
