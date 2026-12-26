package huginn

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/progamesigner/heimdall/internal/hub"
)

func agentBridge(t *testing.T, handler http.HandlerFunc) *Bridge {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	rules := map[string]string{"ask_agent": "allow", "task_suggest": "allow", "task_list": "allow", "schedule_create": "approval"}
	return &Bridge{Config: Config{URL: srv.URL, Token: "service", Channel: "http", Chat: "scope", Account: "owner", Agent: "research", Residents: []string{"a", "b"}, Capabilities: map[string]map[string]string{"a": rules, "b": rules}}, Log: slog.Default()}
}

func TestAgentAnswerBoundToResidentAndRun(t *testing.T) {
	var requests atomic.Int32
	b := agentBridge(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer service" {
			t.Error("missing auth")
		}
		switch r.URL.Path {
		case "/v1/events":
			var in struct {
				Text, Agent string
				Respond     bool
				Target      map[string]string
			}
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.Agent != "research" || !in.Respond || in.Target["channel"] != "http" || in.Target["chat"] != "scope" || !strings.HasPrefix(in.Target["thread_key"], "heimdall-ask-") || r.Header.Get("Idempotency-Key") == "" {
				t.Error(in)
			}
			fmt.Fprint(w, `{"run":{"id":"run1"},"event":{"id":"e1","conversation_id":"conv1","seq":42}}`)
		case "/v1/runs/run1":
			fmt.Fprint(w, `{"run":{"id":"run1","status":"succeeded","output":{"text":"private output"}}}`)
		case "/v1/conversations/conv1/events":
			if r.URL.Query().Get("after") == "42" {
				fmt.Fprint(w, `{"data":[
     {"conversation_id":"conv1","run_id":"wrong","author":"agent","author_name":"research","kind":"message","content":{"text":"unrelated","complete":true}},
     {"conversation_id":"conv1","run_id":"run1","author":"agent","author_name":"research","kind":"message","content":{"text":"unfinished","complete":false}},
     {"conversation_id":"conv1","run_id":"run1","author":"agent","author_name":"research","kind":"message","content":{"text":"hidden","sensitive":true,"complete":true}},
     {"conversation_id":"wrong","run_id":"run1","author":"agent","author_name":"research","kind":"message","content":{"text":"other","complete":true}}
     ],"next_cursor":"next+"}`)
				return
			}
			if r.URL.Query().Get("cursor") != "next+" || r.URL.Query().Has("after") {
				t.Error(r.URL)
			}
			fmt.Fprint(w, `{"data":[{"conversation_id":"conv1","run_id":"run1","author":"agent","author_name":"research","kind":"message","content":{"text":"ready","complete":true}}]}`)
		default:
			t.Error(r.URL)
			http.NotFound(w, r)
		}
	})
	ask := func(id, raw string) (any, error) {
		return b.AgentCall(t.Context(), hub.Resident{ID: id}, "ask_agent", json.RawMessage(raw))
	}
	start, err := ask("a", `{"question":"Status?","idempotencyKey":"one"}`)
	if err != nil {
		t.Fatal(err)
	}
	token := start.(map[string]string)["receipt"]
	poll := fmt.Sprintf(`{"receipt":%q}`, token)
	if _, err := ask("b", poll); err == nil {
		t.Fatal("receipt transferred to another resident")
	}
	if _, err := ask("a", strings.Replace(poll, "run1", "other", 1)); err == nil {
		t.Fatal("modified receipt")
	}
	if _, err := ask("a", `{"runId":"run1"}`); err == nil || requests.Load() != 1 {
		t.Fatal("unbound access")
	}
	result, err := ask("a", poll)
	if err != nil || fmt.Sprint(result) != "map[answer:ready status:succeeded]" {
		t.Fatal(result, err)
	}
	b.Channel = "telegram"
	if _, err := ask("a", `{"question":"Status?","idempotencyKey":"two"}`); err == nil {
		t.Fatal("shared conversation accepted")
	}
}

func TestAgentTasksAndSchedules(t *testing.T) {
	b := agentBridge(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/tasks" {
			q := r.URL.Query()
			if q.Get("chat") != "scope" || q.Get("agent") != "research" || q.Get("channel") != "telegram" || q.Get("limit") != "10" {
				t.Error(q)
			}
			fmt.Fprint(w, `{"data":[
    {"agent":"research","target":{"channel":"telegram","chat":"scope"},"title":"shared","status":"active","state":"working","goal":"private"},
    {"agent":"other","target":{"channel":"telegram","chat":"scope"},"title":"private"},
    {"agent":"research","target":{"channel":"telegram","chat":"other"},"title":"private"}]}`)
			return
		}
		var body map[string]any
		if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&body) != nil || body["agent"] != "research" || fmt.Sprint(body["target"]) != "map[channel:telegram chat:scope]" {
			t.Error(body)
		}
		switch r.URL.Path {
		case "/v1/events":
			if body["respond"] != true || !strings.Contains(fmt.Sprint(body["text"]), "owner review") {
				t.Error(body)
			}
			fmt.Fprint(w, `{"event":{"id":"e1"},"run":{"id":"r1"}}`)
		case "/v1/schedules":
			if body["cron"] != "0 8 * * *" || body["timezone"] != "Asia/Taipei" || r.Header.Get("Idempotency-Key") != "" {
				t.Error(body)
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id":"s1","next_run_at":"2027-01-01T00:00:00Z","prompt":"private"}`)
		default:
			t.Error(r.URL)
			http.NotFound(w, r)
		}
	})
	b.Channel = "telegram"
	for _, tc := range []struct{ name, args, contains string }{
		{"task_list", `{}`, "shared"},
		{"task_suggest", `{"title":"Release","idempotencyKey":"one"}`, "r1"},
		{"schedule_create", `{"cron":"0 8 * * *","timezone":"Asia/Taipei","prompt":"Review"}`, "2027-01-01"},
	} {
		got, err := b.AgentCall(t.Context(), hub.Resident{ID: "a"}, tc.name, json.RawMessage(tc.args))
		if err != nil || strings.Contains(fmt.Sprint(got), "private") || !strings.Contains(fmt.Sprint(got), tc.contains) {
			t.Error(tc.name, got, err)
		}
	}
}

func TestAgentInputScope(t *testing.T) {
	b := agentBridge(t, func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected request %s", r.URL) })
	for name, raw := range b.AgentTools() {
		var schema struct {
			Name        string
			InputSchema map[string]any
		}
		if json.Unmarshal(raw, &schema) != nil || schema.Name != name || schema.InputSchema["type"] != "object" {
			t.Fatal(name)
		}
		if _, err := b.AgentCall(t.Context(), hub.Resident{ID: "excluded"}, name, json.RawMessage("{}")); err == nil {
			t.Fatal(name)
		}
	}
	delete(b.Capabilities["a"], "task_list")
	if _, err := b.AgentCall(t.Context(), hub.Resident{ID: "a"}, "task_list", json.RawMessage("{}")); err == nil {
		t.Fatal("missing grant")
	}
	b.Capabilities["a"]["task_list"] = "allow"
	for _, tc := range []struct{ name, args string }{
		{"task_list", `{"chat":"other"}`},
		{"task_suggest", `{"title":"x","agent":"other","idempotencyKey":"key"}`},
		{"schedule_create", `{"prompt":"a","at":"2027-01-01T00:00:00"}`},
		{"schedule_create", `{"prompt":"a","cron":"* * * * *","rrule":"FREQ=DAILY"}`},
		{"schedule_create", `{"prompt":"a","cron":"* * * * *","executor":"other"}`},
		{"ask_agent", `{"question":"x","idempotencyKey":"one","receipt":"x"}`},
	} {
		if _, err := b.AgentCall(t.Context(), hub.Resident{ID: "a"}, tc.name, json.RawMessage(tc.args)); err == nil {
			t.Error(tc.name, tc.args)
		}
	}
}
