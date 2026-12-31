package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/progamesigner/heimdall/internal/testpg"
)

func TestOwnerTokenEnvironment(t *testing.T) {
	switch os.Getenv("HEIMDALL_TEST_CLI") {
	case "serve":
		if err := Run([]string{"serve"}, "dev"); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	case "state":
		if err := Run([]string{"state"}, "dev"); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	}
	path := t.TempDir() + "/heimdall.yaml"
	if err := os.WriteFile(path, []byte(`version: 1
database_url: ${HEIMDALL_DATABASE_URL}
owner_token: ${HEIMDALL_OWNER_TOKEN}
public_addr: 127.0.0.1:0
owner_addr: 127.0.0.1:0
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEIMDALL_CONFIG_FILE", path)
	t.Setenv("HEIMDALL_DATABASE_URL", testpg.URL(t))
	t.Setenv("HEIMDALL_OWNER_TOKEN", "test")
	helper := func(command string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], "-test.run=^TestOwnerTokenEnvironment$")
		cmd.Env = append(os.Environ(), "HEIMDALL_TEST_CLI="+command)
		return cmd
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
		var entry struct{ Owner string }
		_ = json.NewDecoder(stderr).Decode(&entry)
		ready <- strings.TrimSuffix(entry.Owner, "/api")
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
	out, err := helper("state").CombinedOutput()
	if err != nil {
		t.Errorf("CLI state: %v: %s", err, out)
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
		if err := Run(strings.Split(args, "|"), "dev"); err != nil || got != want {
			t.Errorf("%s:\n got %s\nwant %s (%v)", args, got, want, err)
		}
	}
	got = ""
	// A script that still calls an unknown command must fail, not print help and succeed.
	for _, args := range []string{"dispatch|@muse|x", "resident|add|x", "agent|add|x|-wake|{", "agent|frob|x", "reply|M-1", "assign|@muse"} {
		if err := Run(strings.Split(args, "|"), "dev"); err == nil || got != "" {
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

func TestInvalidConfig(t *testing.T) {
	path := t.TempDir() + "/heimdall.yaml"
	t.Setenv("HEIMDALL_CONFIG_FILE", path)
	for _, data := range []string{"owner_addr: localhost", "version: 2", "version: 1\ninvalid: true", "version: 1\nowner_token: ${HEIMDALL_UNSET_TEST_TOKEN}"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("config %q: %v", data, err)
		}
	}
}
