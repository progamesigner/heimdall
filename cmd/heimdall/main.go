// Command heimdall runs the Heimdall hub, or talks to a running hub's owner API.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/progamesigner/heimdall/internal/server"
	"github.com/progamesigner/heimdall/internal/store"
)

const usage = `usage:
  heimdall serve [-public 127.0.0.1:7841] [-owner 127.0.0.1:7842] [-public-url https://heimdall.example.com]
  heimdall backup <file>
  heimdall restore <file>
  heimdall owner-token
  heimdall state
  heimdall agent add <name> [-handle muse] [-kind grok_bot] [-description text] [-wake '{"type":"webhook","url":"…"}']
  heimdall agent set <agent> [-name text] [-handle muse] [-description text] [-wake '<wake json>']
  heimdall agent allow <agent> <other> [-assign]    let one agent message, or also assign work to, another
  heimdall agent disallow <agent> <other>
  heimdall agent token <agent>
  heimdall agent rm <agent>
  heimdall send <agent>[,<agent>…] <text> [-type message|question|notice] [-title text]
  heimdall assign <agent> <title> [-content text]
  heimdall assignment <T-n> [queued|completed|cancelled] [-note text]
  heimdall reply <message> <text>
  heimdall dismiss <message>
  heimdall decide <A-n> approve|deny
  heimdall connections
  heimdall connect approve <request> [-agent agent | -name name]
  heimdall connect deny <request>
  heimdall connect revoke <grant>

<agent> is an @handle or an ID.

Environment: HEIMDALL_DATA (default ~/.local/state/heimdall), HEIMDALL_OWNER_URL (default http://127.0.0.1:7842),
HEIMDALL_OWNER_TOKEN, HEIMDALL_PUBLIC_URL, HEIMDALL_LOG_LEVEL (debug logs each MCP method).`

func dataDir() string {
	if d := os.Getenv("HEIMDALL_DATA"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "heimdall")
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "heimdall:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Println(usage)
		return nil
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "serve":
		return serve(rest)
	case "backup", "restore":
		if len(rest) != 1 {
			return fmt.Errorf("%s <file>", cmd)
		}
		if cmd == "backup" {
			return store.Backup(context.Background(), filepath.Join(dataDir(), "heimdall.db"), rest[0])
		}
		return restore(context.Background(), dataDir(), rest[0])
	case "owner-token":
		t, err := ownerToken()
		if err == nil {
			fmt.Println(t)
		}
		return err
	case "state":
		return call("GET", "/api/state", nil)
	case "agent":
		return agent(rest)
	case "send":
		fs := flag.NewFlagSet("send", flag.ContinueOnError)
		typ := fs.String("type", "message", "message, question or notice")
		title := fs.String("title", "", "title; a notice needs one")
		pos, err := parse(fs, rest, 2)
		if err != nil {
			return err
		}
		return call("POST", "/api/messages", map[string]any{"to": strings.Split(pos[0], ","), "type": *typ, "title": *title, "content": pos[1]})
	case "assign":
		fs := flag.NewFlagSet("assign", flag.ContinueOnError)
		content := fs.String("content", "", "what to do, in full")
		pos, err := parse(fs, rest, 2)
		if err != nil {
			return err
		}
		return call("POST", "/api/messages", map[string]any{"to": pos[:1], "type": "assignment", "title": pos[1], "content": *content})
	case "assignment":
		fs := flag.NewFlagSet("assignment", flag.ContinueOnError)
		note := fs.String("note", "", "why")
		pos, err := parse(fs, rest, 1)
		if err != nil {
			return err
		}
		path := "/api/assignments/" + url.PathEscape(pos[0])
		if len(pos) == 1 {
			return call("GET", path, nil)
		}
		return call("PATCH", path, map[string]string{"status": pos[1], "note": *note})
	case "reply":
		if len(rest) < 2 {
			return errors.New("reply <message> <text>")
		}
		return call("POST", "/api/messages/"+url.PathEscape(rest[0])+"/reply", map[string]string{"content": strings.Join(rest[1:], " ")})
	case "dismiss":
		if len(rest) != 1 {
			return errors.New("dismiss <message>")
		}
		return call("POST", "/api/messages/"+url.PathEscape(rest[0])+"/dismiss", nil)
	case "decide":
		if len(rest) != 2 {
			return errors.New("decide <A-n> approve|deny")
		}
		return call("POST", "/api/approvals/"+rest[0]+"/decide", map[string]string{"decision": rest[1]})
	case "connections":
		return call("GET", "/api/connections", nil)
	case "connect":
		return connect(rest)
	case "help", "-h", "--help":
		fmt.Println(usage)
		return nil
	}
	return fmt.Errorf("unknown command %q\n%s", cmd, usage)
}

// parse reads flags given anywhere among the positional arguments.
func parse(fs *flag.FlagSet, args []string, want int) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) > 0 {
			pos = append(pos, args[0])
			args = args[1:]
		}
	}
	if len(pos) < want {
		return nil, fmt.Errorf("%s needs %d arguments", fs.Name(), want)
	}
	return pos, nil
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	public := fs.String("public", "127.0.0.1:7841", "address for MCP and OAuth; put this behind the tunnel")
	ownerAddr := fs.String("owner", "127.0.0.1:7842", "address for the owner API; keep it private")
	publicURL := fs.String("public-url", os.Getenv("HEIMDALL_PUBLIC_URL"), "public base URL, the OAuth issuer")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// Refuse rather than silently drop access that an older configuration still promises.
	if os.Getenv("HEIMDALL_BRIDGE") != "" {
		return errors.New("HEIMDALL_BRIDGE is no longer supported: connect agents to Huginn and Muninn directly, then unset it (see docs/upgrade.md)")
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(env("HEIMDALL_LOG_LEVEL", "info"))); err != nil {
		return fmt.Errorf("HEIMDALL_LOG_LEVEL: %w", err)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	s, err := server.Start(ctx, server.Config{DataDir: dataDir(), PublicAddr: *public, OwnerAddr: *ownerAddr, PublicURL: *publicURL, OwnerToken: os.Getenv("HEIMDALL_OWNER_TOKEN"), Log: log})
	if err != nil {
		return err
	}
	log.Info("heimdall serving", "mcp", s.PublicURL+"/mcp", "owner", s.OwnerURL+"/api", "data", dataDir())
	<-ctx.Done()
	return s.Close()
}

func agent(args []string) error {
	if len(args) < 2 {
		return errors.New("agent add|set|allow|disallow|token|rm <agent>")
	}
	cmd, rest := args[0], args[1:]
	path := "/api/agents/" + url.PathEscape(rest[0])
	switch cmd {
	case "add", "set":
		fs := flag.NewFlagSet("agent "+cmd, flag.ContinueOnError)
		for _, name := range []string{"handle", "description", "wake", map[string]string{"add": "kind", "set": "name"}[cmd]} {
			fs.String(name, "", "")
		}
		pos, err := parse(fs, rest, 1)
		if err != nil {
			return err
		}
		in := map[string]any{}
		fs.Visit(func(f *flag.Flag) {
			in[f.Name] = f.Value.String()
			if f.Name == "wake" {
				in["wake"] = json.RawMessage(f.Value.String())
				if !json.Valid([]byte(f.Value.String())) {
					err = errors.New("-wake is not valid JSON")
				}
			}
		})
		if err != nil {
			return err
		}
		if cmd == "set" {
			return call("PATCH", "/api/agents/"+url.PathEscape(pos[0]), in)
		}
		in["name"] = pos[0]
		return call("POST", "/api/agents", in)
	case "allow", "disallow":
		fs := flag.NewFlagSet("agent "+cmd, flag.ContinueOnError)
		assign := fs.Bool("assign", false, "also allow assigning work")
		pos, err := parse(fs, rest, 2)
		if err != nil {
			return err
		}
		level := "message"
		if cmd == "disallow" {
			level = ""
		} else if *assign {
			level = "assign"
		}
		return call("PATCH", "/api/agents/"+url.PathEscape(pos[0]), map[string]any{"contacts": map[string]string{pos[1]: level}})
	case "token":
		return call("POST", path+"/token", nil)
	case "rm":
		return call("DELETE", path, nil)
	}
	return errors.New("agent add|set|allow|disallow|token|rm <agent>")
}

func connect(args []string) error {
	if len(args) < 2 {
		return errors.New("connect approve|deny|revoke <id>")
	}
	switch args[0] {
	case "approve":
		fs := flag.NewFlagSet("connect approve", flag.ContinueOnError)
		as := fs.String("agent", "", "act as this existing agent")
		name := fs.String("name", "", "name of a new agent (default: the client's name)")
		pos, err := parse(fs, args[1:], 1)
		if err != nil {
			return err
		}
		return call("POST", "/api/connections/requests/"+pos[0]+"/approve", map[string]string{"agent": *as, "name": *name})
	case "deny":
		return call("POST", "/api/connections/requests/"+args[1]+"/deny", nil)
	case "revoke":
		return call("DELETE", "/api/connections/"+args[1], nil)
	}
	return errors.New("connect approve|deny|revoke <id>")
}

func ownerToken() (string, error) {
	if token := os.Getenv("HEIMDALL_OWNER_TOKEN"); token != "" {
		return token, nil
	}
	return server.OwnerToken(dataDir())
}

func request(method, path string, in any) ([]byte, error) {
	token, err := ownerToken()
	if err != nil {
		return nil, err
	}
	var body io.Reader
	if in != nil {
		raw, _ := json.Marshal(in)
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, env("HEIMDALL_OWNER_URL", "http://127.0.0.1:7842")+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var pretty bytes.Buffer
	if json.Indent(&pretty, raw, "", "  ") == nil {
		raw = pretty.Bytes()
	}
	if res.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

func call(method, path string, in any) error {
	raw, err := request(method, path, in)
	if err != nil {
		return err
	}
	if path == "/api/state" || path == "/api/connections" {
		stateRaw := raw
		if path != "/api/state" {
			stateRaw, err = request("GET", "/api/state", nil)
			if err != nil {
				return err
			}
		}
		var state struct {
			AgentNames map[string]string `json:"agentNames"`
		}
		if err := json.Unmarshal(stateRaw, &state); err != nil {
			return err
		}
		var out any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&out); err != nil {
			return err
		}
		addNames(out, state.AgentNames)
		raw, err = json.MarshalIndent(out, "", "  ")
		if err != nil {
			return err
		}
	}
	fmt.Println(strings.TrimSpace(string(raw)))
	return nil
}

// addNames puts a name next to each agent ID, so people can read the output.
func addNames(value any, names map[string]string) {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			addNames(item, names)
		}
	case map[string]any:
		for _, field := range []string{"from", "to", "agent"} {
			switch ref := v[field].(type) {
			case string:
				if name, ok := names[ref]; ok {
					v[field+"Name"] = name
				}
			case []any:
				var list []string
				for _, id := range ref {
					id, _ := id.(string)
					list = append(list, cmp.Or(names[id], id))
				}
				v[field+"Name"] = strings.Join(list, ", ")
			}
		}
		for _, item := range v {
			addNames(item, names)
		}
	}
}
