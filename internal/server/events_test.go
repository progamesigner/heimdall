package server_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"net/http"

	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/progamesigner/heimdall/internal/hub"
	"github.com/progamesigner/heimdall/internal/server"
	"github.com/progamesigner/heimdall/internal/webhooks"
)

func timeNow() time.Time { return time.Now() }

func secret(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return "whsec_" + base64.StdEncoding.EncodeToString(b)
}

func signed(secret string, g got) bool {
	ts, _ := strconv.ParseInt(g.Header.Get("webhook-timestamp"), 10, 64)
	want, err := webhooks.Sign(secret, g.Header.Get("webhook-id"), g.Body, time.Unix(ts, 0))
	return err == nil && time.Since(time.Unix(ts, 0)) < time.Minute && g.Header.Get("webhook-signature") == want.Get("webhook-signature")
}

func TestEventsSubscribeDeliverRetryIsolateUnsubscribe(t *testing.T) {
	h := start(t)
	token := addAgent(t, h, "dots", &hub.Wake{Type: "mcp_events"})
	addAgent(t, h, "grok", nil)
	sec := secret(t)
	var failures atomic.Int32
	rx := newReceiver(t, func(g got) (int, any) {
		if g.JSON["type"] == "verification" {
			return 200, map[string]any{"challenge": g.JSON["challenge"]}
		}
		if failures.Load() > 0 {
			failures.Add(-1)
			return 503, map[string]any{}
		}
		return 200, map[string]any{}
	})
	delivery := map[string]any{"mode": "webhook", "url": rx.URL + "/hook", "secret": sec}
	sub := func(params map[string]any, name string) rpcResult {
		return h.rpc(token, "events/subscribe", params, "Mcp-Name", name)
	}
	if c := errCode(sub(map[string]any{"name": "inbox.message", "arguments": map[string]any{}, "delivery": delivery}, "other")); c != -32020 {
		t.Fatal("header mismatch", c)
	}
	if c := errCode(sub(map[string]any{"name": "nope", "delivery": delivery}, "nope")); c != -32023 {
		t.Fatal("unknown event", c)
	}
	short := map[string]any{"mode": "webhook", "url": rx.URL, "secret": "whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 8))}
	if c := errCode(sub(map[string]any{"name": "inbox.message", "delivery": short}, "inbox.message")); c != -32602 {
		t.Fatal("short secret", c)
	}
	s1 := sub(map[string]any{"name": "inbox.message", "arguments": map[string]any{}, "delivery": delivery, "ttlMs": 600000}, "inbox.message").Body["result"].(map[string]any)
	id := s1["id"].(string)
	if !strings.HasPrefix(id, "sub_") {
		t.Fatal(s1)
	}
	if rx.count() != 1 || !strings.HasPrefix(rx.all()[0].Header.Get("webhook-id"), "msg_verification_") {
		t.Fatal("expected one verification request")
	}
	s2 := sub(map[string]any{"name": "inbox.message", "arguments": map[string]any{}, "delivery": delivery}, "inbox.message").Body["result"].(map[string]any)
	if s2["id"] != id || rx.count() != 1 {
		t.Fatal("refresh must keep the id and not re-verify")
	}

	task := h.assign("dots", "Check the board")
	h.assign("grok", "not for dots")
	h.Events.Settle()
	var ev *got
	for _, g := range rx.all() {
		if d, ok := g.JSON["data"].(map[string]any); ok && d["assignmentId"] == task {
			ev = &g
		}
		if d, ok := g.JSON["data"].(map[string]any); ok && d["title"] == "not for dots" {
			t.Fatal("another agent's event was delivered")
		}
	}
	if ev == nil || ev.Header.Get("webhook-id") != ev.JSON["eventId"] || ev.Header.Get("x-mcp-subscription-id") != id {
		t.Fatalf("delivery %+v", ev)
	}
	for _, g := range rx.all() {
		if !signed(sec, g) {
			t.Fatal("every request must verify")
		}
	}

	failures.Store(2)
	// A probe must not consume a simulated webhook failure.
	probe, err := http.Get(rx.URL + "/hook")
	if err != nil {
		t.Fatal(err)
	}
	_ = probe.Body.Close()
	before := rx.count()
	h.assign("dots", "retry me")
	h.Events.Settle()
	if rx.count()-before != 3 || failures.Load() != 0 {
		t.Fatal("expected two failures and a successful delivery")
	}
	until(t, func() bool { r, _ := h.Hub.Agent(h.agentID("dots")); return r.LastWake != nil && r.LastWake.OK })

	poll := h.rpc(token, "events/poll", map[string]any{"name": "inbox.message", "cursor": "0"}, "Mcp-Name", "inbox.message").Body["result"].(map[string]any)
	if evs := poll["events"].([]any); len(evs) != 2 || evs[0].(map[string]any)["name"] != "inbox.message" {
		t.Fatal(poll)
	}

	h.rpc(token, "events/unsubscribe", map[string]any{"name": "inbox.message", "delivery": map[string]any{"url": delivery["url"]}}, "Mcp-Name", "inbox.message")
	n := rx.count()
	h.assign("dots", "after unsubscribe")
	h.Events.Settle()
	if rx.count() != n {
		t.Fatal("delivered after unsubscribe")
	}
}

func TestEventsRefuseBadChallengeAndPrivateCallbacks(t *testing.T) {
	h := start(t)
	token := addAgent(t, h, "dots", nil)
	rx := newReceiver(t, func(got) (int, any) { return 200, map[string]any{"challenge": "wrong"} })
	r := h.rpc(token, "events/subscribe", map[string]any{"name": "inbox.message", "delivery": map[string]any{"mode": "webhook", "url": rx.URL, "secret": secret(t)}})
	e := r.Body["error"].(map[string]any)
	if e["code"].(float64) != -32027 || e["data"].(map[string]any)["reason"] != "challenge_failed" {
		t.Fatal(e)
	}

	prod := start(t, func(c *server.Config) { c.AllowInsecure = false })
	pt := addAgent(t, prod, "dots", nil)
	for url, want := range map[string]string{"http://example.com/x": "https", "https://127.0.0.1/x": "public", "https://localhost/x": "public"} {
		r := prod.rpc(pt, "events/subscribe", map[string]any{"name": "inbox.message", "delivery": map[string]any{"mode": "webhook", "url": url, "secret": secret(t)}})
		if msg := r.Body["error"].(map[string]any)["message"].(string); !strings.Contains(msg, want) {
			t.Errorf("%s: %s", url, msg)
		}
	}
}

func TestExpiredSubscriptionsAreNotDelivered(t *testing.T) {
	h := start(t)
	token := addAgent(t, h, "dots", nil)
	rx := newReceiver(t, challengeEcho)
	h.rpc(token, "events/subscribe", map[string]any{"name": "inbox.message", "delivery": map[string]any{"mode": "webhook", "url": rx.URL, "secret": secret(t)}, "ttlMs": 60000})
	db := h.DB()
	if _, err := db.ExecContext(context.Background(), `UPDATE event_sub SET expires_at = $1`, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	h.assign("dots", "x")
	h.Events.Settle()
	if rx.count() != 1 {
		t.Fatal("only the verification may arrive", rx.count())
	}
	if err := h.Events.Cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM event_sub").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestRefusedDeliveriesAreNotRetried(t *testing.T) {
	for _, status := range []int{http.StatusGone, http.StatusRequestEntityTooLarge} {
		h := start(t)
		token := addAgent(t, h, "dots", nil)
		rx := newReceiver(t, func(g got) (int, any) {
			if g.JSON["type"] == "verification" {
				return challengeEcho(g)
			}
			return status, map[string]any{}
		})
		h.rpc(token, "events/subscribe", map[string]any{"name": "inbox.message", "delivery": map[string]any{"mode": "webhook", "url": rx.URL, "secret": secret(t)}})
		h.assign("dots", "x")
		h.Events.Settle()
		if h.Events.Subscribed(h.agentID("dots")) == (status == http.StatusGone) {
			t.Error("only 410 ends the subscription", status)
		}
		if rx.count() != 2 {
			t.Error("retried", status, rx.count())
		}
	}
}
