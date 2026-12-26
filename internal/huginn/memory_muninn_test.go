package huginn

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Exercise Muninn's real path, search and conditional write semantics in an empty vault.
func TestMemoryMuninn(t *testing.T) {
	bin := os.Getenv("HEIMDALL_TEST_MUNINN_BIN")
	if bin == "" {
		t.Skip("set HEIMDALL_TEST_MUNINN_BIN to a Muninn executable")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	cmd := exec.CommandContext(t.Context(), bin)
	cmd.Env = []string{"MUNINN_ROOT_DIR=" + t.TempDir(), "MUNINN_LOCK_DIR=" + t.TempDir(), "MUNINN_HTTP_BIND=" + addr, "MUNINN_TRANSPORT=http", "MUNINN_HTTP_BEARER=test-only", "MUNINN_RECALL_BACKEND=simple"}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	base := "http://" + addr
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := http.Get(base + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("test Muninn failed to start")
		}
		time.Sleep(50 * time.Millisecond)
	}
	m := Memory{URL: base + "/mcp", Token: "test-only", Grants: map[string]map[string]MemoryGrant{
		"bot": {"news": {Path: "Agents/@/news/", Permissions: []string{"create", "list", "read", "search", "append", "update"}}},
	}}
	call := func(op, args string, ok bool) map[string]any {
		t.Helper()
		out, err := m.Call(t.Context(), "bot", "memory_"+op, json.RawMessage(args))
		if (err == nil) != ok {
			t.Fatalf("%s: %v", op, err)
		}
		raw, _ := json.Marshal(out)
		var result map[string]any
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	const note = `{"alias":"news","path":"status.md"`
	version := call("create", note+`,"content":"Ready"}`, true)["version"].(string)
	call("create", note+`,"content":"Duplicate"}`, false)
	if got := call("read", note+`}`, true); got["version"] != version || got["content"] != "Ready" {
		t.Fatal(got)
	}
	for _, op := range []string{"list", "search"} {
		args := `{"alias":"news"}`
		if op == "search" {
			args = `{"alias":"news","query":"Ready"}`
		}
		got, _ := json.Marshal(call(op, args, true))
		if !strings.Contains(string(got), `"status.md"`) || strings.Contains(string(got), "Agents") {
			t.Fatal(string(got))
		}
	}
	appendArgs := note + `,"content":" today","version":"` + version + `"}`
	next := call("append", appendArgs, true)["version"].(string)
	call("append", appendArgs, false)
	if got := call("read", note+`}`, true)["content"]; got != "Ready today" {
		t.Fatal(got)
	}
	call("update", appendArgs, false)
	call("update", note+`,"content":"Done","version":"`+next+`"}`, true)
	if got := call("read", note+`}`, true)["content"]; got != "Done" {
		t.Fatal(got)
	}
}
