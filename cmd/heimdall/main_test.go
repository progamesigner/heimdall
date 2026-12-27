package main

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/progamesigner/heimdall/internal/server"
)

func TestOwnerTokenEnvironment(t *testing.T) {
	switch os.Getenv("HEIMDALL_TEST_CLI") {
	case "serve":
		if err := run([]string{"serve", "-public", "127.0.0.1:0", "-owner", "127.0.0.1:0"}); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	case "owner-token", "state":
		if err := run([]string{os.Getenv("HEIMDALL_TEST_CLI")}); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}
	for _, override := range []string{"", "ho_test_override"} {
		t.Run("override="+override, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HEIMDALL_DATA", dir)
			t.Setenv("HEIMDALL_OWNER_TOKEN", override)
			fileToken, err := server.OwnerToken(dir)
			if err != nil {
				t.Fatal(err)
			}
			want := fileToken
			if override != "" {
				want = override
			}
			helper := func(command string) *exec.Cmd {
				cmd := exec.Command(os.Args[0], "-test.run=^TestOwnerTokenEnvironment$")
				cmd.Env = append(os.Environ(), "HEIMDALL_TEST_CLI="+command)
				return cmd
			}
			out, err := helper("owner-token").CombinedOutput()
			if err != nil {
				t.Fatalf("owner-token: %v: %s", err, out)
			}
			if strings.TrimSpace(string(out)) != want {
				t.Errorf("owner-token did not print effective token")
			}
			cmd := helper("serve")
			stderr, err := cmd.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cmd.Process.Signal(syscall.SIGTERM); _ = cmd.Wait() })
			ready := make(chan string, 1)
			go func() {
				scanner := bufio.NewScanner(stderr)
				for scanner.Scan() {
					for _, field := range strings.Fields(scanner.Text()) {
						if strings.HasPrefix(field, "owner=") {
							ready <- strings.TrimSuffix(strings.TrimPrefix(field, "owner="), "/api")
							return
						}
					}
				}
				ready <- ""
			}()
			select {
			case ownerURL := <-ready:
				if ownerURL == "" {
					t.Fatal("serve exited before ready")
				}
				t.Setenv("HEIMDALL_OWNER_URL", ownerURL)
			case <-time.After(10 * time.Second):
				t.Fatal("serve did not start")
			}
			out, err = helper("state").CombinedOutput()
			if err != nil {
				t.Errorf("CLI state: %v: %s", err, out)
			}
			stored, err := os.ReadFile(dir + "/owner-token")
			if err != nil || strings.TrimSpace(string(stored)) != fileToken {
				t.Fatal("override changed stored token", err)
			}
		})
	}
}

// Protects the CLI's mapping: each command sends the request the owner API documents.
func TestCLIRequests(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = strings.TrimSpace(r.Method + " " + r.URL.Path + " " + string(body))
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	t.Setenv("HEIMDALL_OWNER_URL", srv.URL)
	t.Setenv("HEIMDALL_OWNER_TOKEN", "test")
	for args, want := range map[string]string{
		"agent|add|Muse Bot|-handle|muse|-kind|gpt": `POST /api/agents {"handle":"muse","kind":"gpt","name":"Muse Bot"}`,
		"agent|set|@muse|-wake|{\"type\":\"none\"}": `PATCH /api/agents/@muse {"wake":{"type":"none"}}`,
		"agent|set|@muse|-description|":             `PATCH /api/agents/@muse {"description":""}`,
		"agent|allow|@muse|@duet":                   `PATCH /api/agents/@muse {"contacts":{"@duet":"message"}}`,
		"agent|allow|@muse|@duet|-assign":           `PATCH /api/agents/@muse {"contacts":{"@duet":"assign"}}`,
		"agent|disallow|@muse|@duet":                `PATCH /api/agents/@muse {"contacts":{"@duet":""}}`,
		"agent|token|@muse":                         `POST /api/agents/@muse/token`,
		"agent|rm|@muse":                            `DELETE /api/agents/@muse`,
		"send|@muse,@duet|hi|-type|question":        `POST /api/messages {"content":"hi","title":"","to":["@muse","@duet"],"type":"question"}`,
		"assign|@muse|Review|-content|all of it":    `POST /api/messages {"content":"all of it","title":"Review","to":["@muse"],"type":"assignment"}`,
		"assignment|T-1":                            `GET /api/assignments/T-1`,
		"assignment|T-1|queued|-note|again":         `PATCH /api/assignments/T-1 {"note":"again","status":"queued"}`,
		"reply|M-1|two|words":                       `POST /api/messages/M-1/reply {"content":"two words"}`,
		"dismiss|M-1":                               `POST /api/messages/M-1/dismiss`,
		"decide|A-1|approve":                        `POST /api/approvals/A-1/decide {"decision":"approve"}`,
		"connect|approve|req|-agent|@muse":          `POST /api/connections/requests/req/approve {"agent":"@muse","name":""}`,
		"connect|deny|req":                          `POST /api/connections/requests/req/deny`,
		"connect|revoke|grant":                      `DELETE /api/connections/grant`,
	} {
		if err := run(strings.Split(args, "|")); err != nil || got != want {
			t.Errorf("%s:\n got %s\nwant %s (%v)", args, got, want, err)
		}
	}
	got = ""
	// A script that still calls a removed command must fail, not print help and succeed.
	for _, args := range []string{"dispatch|@muse|x", "resident|add|x", "agent|add|x|-wake|{", "agent|frob|x", "reply|M-1", "assign|@muse"} {
		if err := run(strings.Split(args, "|")); err == nil || got != "" {
			t.Errorf("%s: err %v, sent %q", args, err, got)
		}
	}
}

// Protects readability: IDs in the output keep their value and gain a name next to them.
func TestCLIShowsNamesNextToIDs(t *testing.T) {
	state := map[string]any{"messages": []any{map[string]any{"from": "id-a", "to": []any{"id-b", "owner"}}}}
	addNames(state, map[string]string{"id-a": "Muse", "id-b": "Duet"})
	m := state["messages"].([]any)[0].(map[string]any)
	if m["fromName"] != "Muse" || m["toName"] != "Duet, owner" || m["from"] != "id-a" {
		t.Fatal(m)
	}
}

// An upgrade must not start while a bridge file still grants access that no longer exists.
func TestServeRefusesRemovedBridge(t *testing.T) {
	t.Setenv("HEIMDALL_DATA", t.TempDir())
	t.Setenv("HEIMDALL_BRIDGE", "bridge.json")
	if err := run([]string{"serve", "-public", "127.0.0.1:0", "-owner", "127.0.0.1:0"}); err == nil || !strings.Contains(err.Error(), "docs/upgrade.md") {
		t.Fatalf("started with a bridge configured: %v", err)
	}
}
