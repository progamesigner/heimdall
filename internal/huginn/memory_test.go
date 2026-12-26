package huginn

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestMemoryReadUsesOnlyOwnerMapping(t *testing.T) {
	var calls atomic.Int32
	const path = "Agents/projects/odin/INDEX.md"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "POST" || r.URL.Path != "/mcp" || r.Header.Get("Authorization") != "Bearer private" ||
			r.Header.Get("Accept") != "application/json, text/event-stream" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("wrong endpoint, authentication or MCP headers")
		}
		var req struct {
			JSONRPC, Method string
			ID              int
			Params          struct {
				Name      string
				Arguments map[string]any
			}
		}
		err := json.NewDecoder(r.Body).Decode(&req)
		args := req.Params.Arguments
		if err != nil || req.JSONRPC != "2.0" || req.Method != "tools/call" || req.ID != 1 ||
			req.Params.Name != "read_memory_note" || args["agent"] != "default" || args["user"] != "default" ||
			args["path"] != path || args["backlinks"] != false || args["include_version"] != false {
			t.Errorf("unexpected request %+v", req)
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"content":"Status %d","version":"private"}}}`, calls.Load())
	}))
	defer srv.Close()
	m := Memory{URL: srv.URL + "/mcp", Token: "private", Notes: map[string]map[string]string{
		"a": {"odin": path, "bad": "../private.md"},
	}}
	for _, pair := range [][2]string{{"b", "odin"}, {"a", "bad"}, {"a", path}, {"a", "../odin"}, {"a", "ODIN"}, {"a", ""}} {
		if got, err := m.Read(t.Context(), pair[0], pair[1]); err == nil || got != "" {
			t.Errorf("read %q unexpectedly allowed", pair)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("denied reads reached Muninn")
	}
	for _, want := range []string{"Status 1", "Status 2"} {
		if got, err := m.Read(t.Context(), "a", "odin"); err != nil || got != want {
			t.Fatalf("got %q, %v", got, err)
		}
	}
}

func TestMemoryErrorsStayPrivate(t *testing.T) {
	for _, body := range []string{
		"redirect", "private",
		`{"jsonrpc":"2.0","id":1,"error":{"message":"private"}}`,
		`{"jsonrpc":"2.0","id":1,"result":{"isError":true,"structuredContent":{"content":"private"}}}`,
		`{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"content":"` + strings.Repeat("x", 65537) + `"}}}`,
		`{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"content":"private"}}}` + strings.Repeat(" ", 524288),
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mcp" {
				t.Error("followed redirect")
				return
			}
			if body == "redirect" {
				http.Redirect(w, r, "/private", 307)
				return
			}
			fmt.Fprint(w, body)
		}))
		m := Memory{URL: srv.URL + "/mcp", Notes: map[string]map[string]string{"a": {"odin": "private.md"}}}
		got, err := m.Read(t.Context(), "a", "odin")
		srv.Close()
		if got != "" || err == nil || strings.Contains(err.Error(), "private") {
			t.Fatalf("got %q, %v", got, err)
		}
	}
}

func TestMemoryEndpoint(t *testing.T) {
	cfg := Config{Memory: Memory{Notes: map[string]map[string]string{"id": {"alias": "note.md"}}}}
	for _, u := range []string{"", "http://muninn.example.com", "https://user@example.com", "https://example.com/?token=bad"} {
		cfg.Memory.URL = u
		if cfg.Validate() == nil {
			t.Fatalf("accepted %q", u)
		}
	}
	cfg.Memory.URL = "http://127.0.0.1:8000/mcp"
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestMemoryGrants(t *testing.T) {
	var calls atomic.Int32
	const base = "Agents/projects/preview/"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Params struct {
				Name      string
				Arguments map[string]any
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		a := req.Params.Arguments
		if a["agent"] != "default" || a["user"] != "default" {
			t.Error("wrong scope")
		}
		var out any
		switch req.Params.Name {
		case "read_memory_note":
			if a["include_version"] != true || a["backlinks"] != false || a["path"] != base+"log.md" {
				t.Errorf("read args %v", a)
			}
			out = map[string]string{"content": "Original", "version": "v1"}
		case "write_memory_note":
			if a["append"] != false || a["path"] != base+"log.md" {
				t.Error(a)
			}
			switch a["content"] {
			case "New":
				if a["expected_absent"] != true || a["expected_version"] != nil {
					t.Error(a)
				}
			case "Replacement", "Original appended":
				if a["expected_absent"] != false || a["expected_version"] != "v1" {
					t.Error(a)
				}
			case "Conflict":
				fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"text":"conflict at Agents/private/path.md"}]}}`)
				return
			default:
				t.Error(a)
			}
			out = map[string]string{"version": "v2", "content": "Original", "path": base + "log.md"}
		case "list_memory_notes", "recall_memory_notes":
			if a["path_prefix"] != "Agents/projects/preview" || a["limit"] != float64(50) {
				t.Error(a)
			}
			if req.Params.Name == "recall_memory_notes" && (a["query"] != "status" || a["filters"] == nil || a["regex"] != nil) {
				t.Error(a)
			}
			out = map[string]any{
				"items":       []string{base + "log.md", base + "../secret.md", base + "a.txt", "Agents/projects/preview-old/log.md"},
				"hits":        []map[string]any{{"path": base + "log.md", "snippets": []string{"secret"}}, {"path": "Agents/private/secret.md"}},
				"next_cursor": "NTA=",
			}
		default:
			t.Error(req.Params.Name)
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"structuredContent": out}})
	}))
	defer srv.Close()
	m := Memory{URL: srv.URL, Grants: map[string]map[string]MemoryGrant{
		"a": {"folder": {Path: base, Permissions: []string{"list", "read", "search", "create", "update"}}},
		"b": {"log": {Path: base + "log.md", Permissions: []string{"append"}}},
	}}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(m.Tools("a")) != 5 || len(m.Tools("b")) != 1 || len(m.Tools("c")) != 0 {
		t.Fatal("incorrect tool visibility")
	}
	for name, schema := range m.Tools("b") {
		if name != "memory_append" || !json.Valid(schema) || strings.Contains(string(schema), "Agents") || strings.Contains(string(schema), "folder") {
			t.Error(string(schema))
		}
	}
	check := func(id, op, args, want string) {
		t.Helper()
		got, err := m.Call(t.Context(), id, "memory_"+op, json.RawMessage(args))
		raw, _ := json.Marshal(got)
		if want == "" {
			if err == nil || got != nil || strings.Contains(err.Error(), "Agents") {
				t.Errorf("%s: %s %v", op, raw, err)
			}
		} else if err != nil || string(raw) != want {
			t.Errorf("%s: %s %v", op, raw, err)
		}
	}
	for _, path := range []string{"", "/log.md", "../log.md", "a/./log.md", "a/../../log.md", "a\\log.md", "note.txt", "log.md\x00.md"} {
		check("a", "read", fmt.Sprintf(`{"alias":"folder","path":%q}`, path), "")
	}
	check("a", "list", `{"alias":"folder","user":"other"}`, "")
	check("b", "read", `{"alias":"log"}`, "")
	check("b", "append", `{"alias":"log","path":"new.md","content":"x","version":"v1"}`, "")
	check("a", "update", `{"alias":"folder","path":"log.md","content":"x"}`, "")
	check("a", "create", `{"alias":"folder","path":"log.md","content":"x","version":"v1"}`, "")
	if calls.Load() != 0 {
		t.Error("invalid request reached Muninn")
	}
	check("a", "read", `{"alias":"folder","path":"log.md"}`, `{"content":"Original","version":"v1"}`)
	check("a", "list", `{"alias":"folder"}`, `{"cursor":"NTA=","items":["log.md"]}`)
	check("a", "search", `{"alias":"folder","query":"status"}`, `{"cursor":"NTA=","items":["log.md"]}`)
	check("a", "create", `{"alias":"folder","path":"log.md","content":"New"}`, `{"version":"v2"}`)
	check("a", "update", `{"alias":"folder","path":"log.md","content":"Replacement","version":"v1"}`, `{"version":"v2"}`)
	check("a", "update", `{"alias":"folder","path":"log.md","content":"Conflict","version":"old"}`, "")
	check("b", "append", `{"alias":"log","content":" appended","version":"v1"}`, `{"version":"v2"}`)
	check("b", "append", `{"alias":"log","content":" appended","version":"old"}`, "")
	if calls.Load() != 9 {
		t.Error("unexpected upstream calls", calls.Load())
	}
}

func TestMemoryInvalidGrants(t *testing.T) {
	for _, g := range []MemoryGrant{
		{Path: "../outside/", Permissions: []string{"read"}},
		{Path: "/absolute.md", Permissions: []string{"read"}},
		{Path: "folder", Permissions: []string{"read"}},
		{Path: "folder/", Permissions: []string{"delete"}},
		{Path: "note.md"},
	} {
		m := Memory{URL: "https://example.com/mcp", Grants: map[string]map[string]MemoryGrant{"a": {"x": g}}}
		if m.Validate() == nil {
			t.Errorf("allowed %+v", g)
		}
	}
}
