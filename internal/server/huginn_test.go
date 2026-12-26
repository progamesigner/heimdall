package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/progamesigner/heimdall/internal/huginn"
	"github.com/progamesigner/heimdall/internal/server"
)

func TestHuginnBridge(t *testing.T) {
	const key = "internal-only"
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer service" || r.Header.Get("X-Huginn-User") != "" {
			t.Error("wrong identity")
		}
		if r.Method == "POST" && r.Header.Get("Idempotency-Key") == "" {
			t.Error("missing key")
		}
		var body map[string]any
		if r.Method == "POST" {
			json.NewDecoder(r.Body).Decode(&body)
		}
		switch r.URL.Path {
		case "/v1/events":
			if body["respond"] != true || !strings.Contains(body["text"].(string), "check memory") || body["agent"] != "research" {
				t.Error(body)
			}
			w.Write([]byte(`{"run":{"id":"run1"},"event":{"id":"e1","text":"private"}}`))
		case "/v1/interactions":
			if body["account"] != "owner" || body["prompt"] == nil {
				t.Error(body)
			}
			w.Write([]byte(`{"id":"q1","status":"pending"}`))
		case "/v1/interactions/q1":
			w.Write([]byte(`{"id":"q1","status":"resolved","response":{"text":"tomorrow"}}`))
		default:
			t.Error(r.URL.Path)
			http.NotFound(w, r)
		}
	})
	upstream := httptest.NewServer(mux)
	t.Cleanup(upstream.Close)
	dir := t.TempDir()
	setup := start(t, func(c *server.Config) { c.DataDir = dir })
	token := addResident(t, setup, "Dots", nil)
	me, _ := setup.Hub.Authenticate(token)
	if err := setup.Close(); err != nil {
		t.Fatal(err)
	}
	h := start(t, func(c *server.Config) {
		c.DataDir = dir
		c.Huginn = huginn.Config{URL: upstream.URL, Token: "service", DispatchToken: key, Agent: "research", Account: "owner", Channel: "telegram", Chat: "42", Residents: []string{me.ID}, Projects: map[string]map[string]string{me.ID: {"odin": "in progress"}}}
	})
	other := addResident(t, h, "other", nil)
	args := map[string]any{"reason": "check memory", "idempotencyKey": "first"}
	for _, name := range []string{"project_status", "handoff", "dispatch"} {
		if h.tool(other, name, args)["isError"] != true {
			t.Fatal("unexpected access", name)
		}
	}
	if h.tool(token, "project_status", nil)["structuredContent"].(map[string]any)["odin"] != "in progress" {
		t.Fatal("missing project")
	}
	got := h.tool(token, "handoff", args)["structuredContent"].(map[string]any)
	if got["runId"] != "run1" || len(got) != 2 {
		t.Fatal(got)
	}
	if res := h.tool(token, "ask_owner", map[string]string{"text": "when?"}); res["isError"] != false {
		t.Fatal(res)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		raw, _ := json.Marshal(h.Hub.Inbox(me.ID, 0, 10))
		if strings.Contains(string(raw), "tomorrow") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("no answer")
}
