package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/progamesigner/heimdall/internal/huginn"
	"github.com/progamesigner/heimdall/internal/server"
)

func TestCapabilityBoundary(t *testing.T) {
	var writes atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /mcp", func(w http.ResponseWriter, r *http.Request) {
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
		if a["path"] != "Agents/@/odin.md" || a["agent"] != "default" || a["user"] != "default" {
			t.Error(a)
		}
		switch req.Params.Name {
		case "read_memory_note":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"content":"status","version":"v1"}}}`))
		case "write_memory_note":
			writes.Add(1)
			if a["expected_version"] != "v1" || a["content"] != "done" {
				t.Error(a)
			}
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"version":"v2"}}}`))
		default:
			t.Error(req.Params.Name)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	var resident, token string
	t.Run("provision", func(t *testing.T) {
		h := start(t, func(c *server.Config) { c.DataDir = dir })
		token = addResident(t, h, "assistant", nil)
		me, _ := h.Hub.Authenticate(token)
		resident = me.ID
	})
	h := start(t, func(c *server.Config) {
		c.DataDir = dir
		c.Huginn = huginn.Config{
			URL: srv.URL, Token: "test", Agent: "research", Chat: "odin", Channel: "http", Account: "owner", Residents: []string{resident},
			Memory:       huginn.Memory{URL: srv.URL + "/mcp", Grants: map[string]map[string]huginn.MemoryGrant{resident: {"odin": {Path: "Agents/@/odin.md", Permissions: []string{"read", "update", "create"}}}}},
			Capabilities: map[string]map[string]string{resident: {"memory_update": "approval", "memory_create": "deny", "task_list": "allow", "schedule_create": "approval"}},
		}
	})
	other := addResident(t, h, "other", nil)
	list := func(tok string) string {
		raw, _ := json.Marshal(h.rpc(tok, "tools/list", nil).Body)
		return string(raw)
	}
	defs := list(token)
	for _, name := range []string{"memory_read", "memory_update", "approvalId", "task_list", "schedule_create"} {
		if !strings.Contains(defs, name) {
			t.Fatal("not advertised", name, defs)
		}
	}
	for _, name := range []string{"memory_create", "handoff", "ask_agent", "Agents/@/"} {
		if strings.Contains(defs, name) {
			t.Fatal("unexpected disclosure", name)
		}
	}
	if strings.Contains(list(other), "memory_read") {
		t.Fatal("foreign grant")
	}
	grant := func(selected ...string) string {
		const redirect = "https://app.example/cb"
		client := register(t, h, redirect)
		p := newPKCE()
		request, csrf := authorize(t, h, client, redirect, p, nil)
		loc := approveInBrowser(t, h, request, csrf, url.Values{"resident": {resident}, "tools." + resident: selected})
		status, tok := exchange(t, h, url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "code": {loc.Query().Get("code")}, "redirect_uri": {redirect}, "code_verifier": {p.verifier}})
		if status != 200 {
			t.Fatal(status)
		}
		return tok["access_token"].(string)
	}
	readOnly := grant("memory_read", "memory_create")
	if names := list(readOnly); !strings.Contains(names, "memory_read") || strings.Contains(names, "memory_update") || strings.Contains(names, "memory_create") {
		t.Fatal(names)
	}
	if res := h.tool(readOnly, "memory_read", map[string]string{"alias": "odin"}); res["isError"] != false {
		t.Fatal(res)
	}
	args := map[string]string{"alias": "odin", "version": "v1", "content": "done"}
	for _, tok := range []string{other, readOnly} {
		if res := h.tool(tok, "memory_update", args); res["isError"] != true {
			t.Fatal("unlisted tool succeeded", res)
		}
	}
	if len(h.Hub.NeedsYou(time.Now())) != 0 {
		t.Fatal("denied request prompted owner")
	}
	if !h.OAuth.Revoke(firstGrant(t, h)) || h.rpc(readOnly, "tools/list", nil).Status != 401 {
		t.Fatal("revocation")
	}
	writer := grant("memory_update")
	pending := h.tool(writer, "memory_update", args)
	if pending["isError"] != false {
		t.Fatal(pending)
	}
	id := pending["structuredContent"].(map[string]any)["approvalId"].(string)
	args["approvalId"] = id
	if h.tool(writer, "memory_update", args)["isError"] != true {
		t.Fatal("ran before approval")
	}
	if _, err := h.Hub.DecideApproval(id, "approve", time.Now()); err != nil {
		t.Fatal(err)
	}
	args["content"] = "changed"
	if h.tool(writer, "memory_update", args)["isError"] != true || writes.Load() != 0 {
		t.Fatal("changed operation accepted")
	}
	args["content"] = "done"
	if res := h.tool(writer, "memory_update", args); res["isError"] != false {
		t.Fatal(res)
	}
	if h.tool(writer, "memory_update", args)["isError"] != true || writes.Load() != 1 {
		t.Fatal("reused approval")
	}
}
