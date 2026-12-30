package mcp

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/progamesigner/heimdall/internal/events"
	"github.com/progamesigner/heimdall/internal/hub"
	"github.com/progamesigner/heimdall/internal/jsonrpc"
	"github.com/progamesigner/heimdall/internal/store"
	"github.com/progamesigner/heimdall/internal/testpg"
)

func toolNames(t *testing.T) (names []string) {
	t.Helper()
	var list []struct{ Name, Description string }
	if err := json.Unmarshal(tools, &list); err != nil {
		t.Fatal(err)
	}
	for _, tool := range list {
		names = append(names, tool.Name)
	}
	return names
}

// Protects the contract: exactly these nine tools are advertised, and each one works.
func TestNineTools(t *testing.T) {
	want := []string{"whoami", "agents", "send", "inbox", "ack", "reply", "assignment_get", "assignment_update", "request_approval"}
	got := toolNames(t)
	if !slices.Equal(got, want) {
		t.Fatalf("tools %v", got)
	}
	if served := slices.Sorted(maps.Keys(handlers)); !slices.Equal(served, slices.Sorted(slices.Values(want))) {
		t.Fatalf("advertised and served tools differ: %v", served)
	}
}

// Protects against a race: an agent removed after authentication can finish no call, and
// nothing it sends touches the agent that took its name.
func TestRemovedAgentCannotFinishACall(t *testing.T) {
	st, err := store.Open(t.Context(), testpg.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h, err := hub.New(t.Context(), st)
	if err != nil {
		t.Fatal(err)
	}
	handler := &Handler{Hub: h, Events: events.New(h, st.DB(), log, events.Options{AllowInsecure: true}), Log: log}
	name := "agent"
	stale, _, err := h.AddAgent(hub.AgentInput{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.RemoveAgent(stale.ID); err != nil {
		t.Fatal(err)
	}
	next, _, err := h.AddAgent(hub.AgentInput{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	send := func(typ string) string {
		r, err := h.Send(hub.Owner, hub.SendInput{To: []string{next.ID}, Type: typ, Title: "private", Content: "private"})
		if err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	args := map[string]any{"messageId": send("message"), "assignmentId": send("assignment"), "status": "running", "seqs": []int64{h.Seq()},
		"to": []string{"@owner"}, "content": "x", "action": "x"}
	const url = "http://callback.example/events"
	secret := "whsec_" + base64.StdEncoding.EncodeToString(make([]byte, 32))
	expires := time.Now().Add(time.Hour)
	if _, err := st.DB().Exec("INSERT INTO verified_callback(agent,url,verified_at) VALUES ($1,$2,$3)", next.ID, url, expires); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec("INSERT INTO event_sub(id,agent,name,url,secret,expires_at) VALUES ('sub',$1,'inbox.message',$2,$3,$4)", next.ID, url, secret, expires); err != nil {
		t.Fatal(err)
	}
	subscription := map[string]any{"name": events.EventName, "cursor": "0", "delivery": map[string]any{"mode": "webhook", "url": url, "secret": secret}}
	seq := h.Seq()
	call := func(method string, params any) (any, *jsonrpc.Error) {
		raw, _ := json.Marshal(params)
		return handler.call(httptest.NewRequest("POST", "/mcp", nil), stale, jsonrpc.Request{Method: method, Params: raw})
	}
	for _, tool := range toolNames(t) {
		result, rpcErr := call("tools/call", map[string]any{"name": tool, "arguments": args})
		if rpcErr != nil || result.(map[string]any)["isError"] != true {
			t.Errorf("%s: %v %v", tool, result, rpcErr)
		}
	}
	for _, method := range []string{"events/poll", "events/subscribe"} {
		if result, rpcErr := call(method, subscription); rpcErr == nil {
			t.Errorf("%s: %v", method, result)
		}
	}
	_, _ = call("events/unsubscribe", subscription)
	if !handler.Events.Subscribed(next.ID) {
		t.Error("unsubscribing ended another agent's subscription")
	}
	if h.Seq() != seq {
		t.Error("a removed agent recorded something")
	}
}
