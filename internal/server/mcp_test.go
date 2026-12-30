package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/progamesigner/heimdall/internal/server"
	"github.com/progamesigner/heimdall/internal/testpg"
)

func errCode(r rpcResult) float64 {
	e, _ := r.Body["error"].(map[string]any)
	c, _ := e["code"].(float64)
	return c
}

func TestAuthTransportAndVersions(t *testing.T) {
	h := start(t)
	token := addAgent(t, h, "grok", nil)
	if r := h.rpc("", "tools/list", nil); r.Status != 401 || !strings.Contains(r.Header.Get("WWW-Authenticate"), "resource_metadata=") {
		t.Fatalf("no token: %d %q", r.Status, r.Header.Get("WWW-Authenticate"))
	}
	if r := h.rpc("hr_bad", "tools/list", nil); r.Status != 401 || !strings.Contains(r.Header.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("bad token: %d", r.Status)
	}
	init := h.rpc(token, "initialize", map[string]any{"protocolVersion": "2025-06-18"})
	res := init.Body["result"].(map[string]any)
	if res["protocolVersion"] != "2025-06-18" {
		t.Fatal(res)
	}
	if ext := res["capabilities"].(map[string]any)["extensions"].(map[string]any); ext["io.modelcontextprotocol/events"] == nil {
		t.Fatal("events extension missing")
	}
	if v := h.rpc(token, "initialize", map[string]any{"protocolVersion": "1999-01-01"}).Body["result"].(map[string]any)["protocolVersion"]; v != "2026-07-28" {
		t.Fatal(v)
	}
	do := func(method, body string) int {
		req, _ := http.NewRequest(method, h.mcpURL(), strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if s := do("GET", ""); s != 405 {
		t.Fatal("GET", s)
	}
	if s := do("POST", `{"jsonrpc":"2.0","method":"notifications/initialized"}`); s != 202 {
		t.Fatal("notification", s)
	}
	if s := do("POST", `[]`); s != 400 {
		t.Fatal("batch", s)
	}
	if c := errCode(h.rpc(token, "nope/nope", nil)); c != -32601 {
		t.Fatal(c)
	}
}

func TestTokenInPathForNoAuthClients(t *testing.T) {
	h := start(t)
	token := addAgent(t, h, "dots", nil)
	call := func(path string) (int, map[string]any) {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami","arguments":{}}}`
		res, err := http.Post(h.PublicURL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	status, out := call("/mcp/" + token)
	if status != 200 || out["result"].(map[string]any)["structuredContent"].(map[string]any)["id"] != h.agentID("dots") {
		t.Fatal(status, out)
	}
	if s, _ := call("/mcp/hr_wrong"); s != 401 {
		t.Fatal(s)
	}
	if s, _ := call("/mcp/" + token + "/extra"); s != 404 {
		t.Fatal(s)
	}
}

// The acceptance flow. Protects delivery between agents end to end: B is away when A writes,
// the hub restarts, and the answer still finds A, matched to its question.
func TestMessageWaitsForAnOfflineAgentAndTheReplyComesBack(t *testing.T) {
	dsn := testpg.URL(t)
	same := func(c *server.Config) { c.DatabaseURL = dsn }
	h := start(t, same)
	a, b, c := addAgent(t, h, "a", nil), addAgent(t, h, "b", nil), addAgent(t, h, "c", nil)
	if status, out := h.owner("PATCH", "/api/agents/@a", map[string]any{"contacts": map[string]string{"@b": "message"}}); status != 200 {
		t.Fatal(status, out)
	}
	peers := structured(h.tool(a, "agents", map[string]any{}))["agents"].([]any)
	if len(peers) != 2 || peers[1].(map[string]any)["handle"] != "@b" {
		t.Fatal(peers)
	}
	sent := structured(h.tool(a, "send", map[string]any{"to": []string{"@b"}, "type": "question", "content": "Is the build green?", "idempotencyKey": "k"}))
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	h = start(t, same)
	again := structured(h.tool(a, "send", map[string]any{"to": []string{"@b"}, "type": "question", "content": "Is the build green?", "idempotencyKey": "k"}))
	if again["id"] != sent["id"] || again["replayed"] != true {
		t.Fatal("retry after the restart sent a second message", again)
	}
	items := h.inbox(b)
	if len(items) != 1 || items[0]["messageId"] != sent["id"] || items[0]["fromHandle"] != "@a" {
		t.Fatal(items)
	}
	h.tool(b, "ack", map[string]any{"seqs": []any{items[0]["seq"]}})
	h.tool(b, "reply", map[string]any{"messageId": sent["id"], "content": "Yes"})
	if len(h.inbox(b)) != 0 {
		t.Fatal("acknowledged item came back")
	}
	reply := h.inbox(a)
	if len(reply) != 1 || reply[0]["replyTo"] != sent["id"] || reply[0]["content"] != "Yes" || reply[0]["inReplyTo"] != "Is the build green?" {
		t.Fatal(reply)
	}
	if len(h.inbox(c)) != 0 || h.tool(c, "reply", map[string]any{"messageId": sent["id"], "content": "x"})["isError"] != true {
		t.Fatal("a bystander saw or joined the exchange")
	}
}

// Protects delegation end to end: the result reaches whoever gave the work, across a restart.
func TestAssignmentRunsToItsResult(t *testing.T) {
	dsn := testpg.URL(t)
	same := func(c *server.Config) { c.DatabaseURL = dsn }
	h := start(t, same)
	a, b, c := addAgent(t, h, "a", nil), addAgent(t, h, "b", nil), addAgent(t, h, "c", nil)
	h.owner("PATCH", "/api/agents/@a", map[string]any{"contacts": map[string]string{"@b": "assign"}})
	id := structured(h.tool(a, "send", map[string]any{"to": []string{"@b"}, "type": "assignment", "title": "Haiku", "content": "About ravens", "idempotencyKey": "k"}))["id"]
	if items := h.inbox(b); items[0]["assignmentId"] != id || items[0]["content"] != "About ravens" {
		t.Fatal(items)
	}
	h.tool(b, "assignment_update", map[string]any{"assignmentId": id, "status": "running"})
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	h = start(t, same)
	who := structured(h.tool(b, "whoami", map[string]any{}))
	if open := who["assignments"].([]any); len(open) != 1 || open[0].(map[string]any)["status"] != "running" {
		t.Fatal("a fresh session cannot see its work", who)
	}
	h.tool(b, "assignment_update", map[string]any{"assignmentId": id, "status": "completed", "result": "Black wings turn home"})
	if ref := h.inbox(a)[0]["assignment"].(map[string]any); ref["status"] != "completed" || ref["result"] != "Black wings turn home" {
		t.Fatal(ref)
	}
	if got := structured(h.tool(a, "assignment_get", map[string]any{"assignmentId": id})); got["result"] != "Black wings turn home" {
		t.Fatal(got)
	}
	late := h.tool(b, "assignment_update", map[string]any{"assignmentId": id, "status": "running"})
	if late["isError"] != true || !strings.Contains(late["content"].([]any)[0].(map[string]any)["text"].(string), "conflict") {
		t.Fatal(late)
	}
	if h.tool(c, "assignment_get", map[string]any{"assignmentId": id})["isError"] != true {
		t.Fatal("an ID alone opened the assignment")
	}
}

func TestBodyLimit(t *testing.T) {
	h := start(t)
	token := addAgent(t, h, "grok", nil)
	req, _ := http.NewRequest("POST", h.mcpURL(), bytes.NewReader(bytes.Repeat([]byte("a"), 2<<20)))
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 413 {
		t.Fatal(res.StatusCode)
	}
}
