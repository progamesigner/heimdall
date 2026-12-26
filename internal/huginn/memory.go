package huginn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/progamesigner/heimdall/internal/hub"
)

type Memory struct {
	URL, Token string
	Notes      map[string]map[string]string
	Grants     map[string]map[string]MemoryGrant
}

type MemoryGrant struct {
	Path        string
	Permissions []string
}

var errMemory = &hub.Error{Code: "unavailable", Message: "Memory unavailable or version changed. Check access and current state before retrying."}

const noteLimit = 64 << 10

func validPath(path string) bool {
	return path != "." && fs.ValidPath(path) && !strings.ContainsAny(path, "\\\x00\r\n")
}

func validNote(path string) bool {
	return validPath(path) && strings.HasSuffix(path, ".md")
}

func validAlias(alias string) bool {
	return validPath(alias) && !strings.Contains(alias, "/")
}

func (g MemoryGrant) valid() bool {
	return validNote(g.Path) || strings.HasSuffix(g.Path, "/") && validPath(strings.TrimSuffix(g.Path, "/"))
}

func (m Memory) Validate() error {
	if (len(m.Notes) > 0 || len(m.Grants) > 0) && !validEndpoint(m.URL) {
		return errors.New("Muninn requires HTTPS or loopback HTTP")
	}
	for id, notes := range m.Notes {
		for alias, path := range notes {
			if id == "" || !validAlias(alias) || !validNote(path) {
				return errors.New("invalid Muninn note mapping")
			}
		}
	}
	for id, grants := range m.Grants {
		for alias, grant := range grants {
			if id == "" || !validAlias(alias) || !grant.valid() || len(grant.Permissions) == 0 {
				return errors.New("invalid Muninn grant: use an alias, a .md file or directory ending in /, and explicit permissions")
			}
			for _, p := range grant.Permissions {
				if descriptions[p] == "" {
					return errors.New("unknown Muninn permission")
				}
			}
		}
	}
	return nil
}

type memoryReply struct {
	Content    *string
	Version    string
	Items      []string
	Hits       []struct{ Path string }
	NextCursor string `json:"next_cursor"`
}

func (m Memory) request(ctx context.Context, name string, args map[string]any) (*memoryReply, error) {
	args["agent"], args["user"] = "default", "default"
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.URL, bytes.NewReader(body))
	if err != nil {
		return nil, errMemory
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if m.Token != "" {
		req.Header.Set("Authorization", "Bearer "+m.Token)
	}
	client := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errMemory
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errMemory
	}

	// Muninn repeats content in the text and structured blocks.
	const maxReply = 512 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	var reply struct {
		JSONRPC string
		ID      int
		Error   json.RawMessage
		Result  struct {
			IsError           bool
			StructuredContent *memoryReply
		}
	}
	if err != nil || len(raw) > maxReply || json.Unmarshal(raw, &reply) != nil ||
		reply.JSONRPC != "2.0" || reply.ID != 1 || reply.Error != nil || reply.Result.IsError || reply.Result.StructuredContent == nil {
		return nil, errMemory
	}
	return reply.Result.StructuredContent, nil
}

func (m Memory) read(ctx context.Context, path string, version bool) (*memoryReply, error) {
	n, err := m.request(ctx, "read_memory_note", map[string]any{
		"path": path, "offset": nil, "limit": nil, "backlinks": false, "include_version": version,
	})
	if err != nil || n.Content == nil || len(*n.Content) > noteLimit || version && !validAlias(n.Version) {
		return nil, errMemory
	}
	return n, nil
}

func (m Memory) Read(ctx context.Context, resident, project string) (string, error) {
	path := m.Notes[resident][project]
	if resident == "" || !validAlias(project) || !validNote(path) {
		return "", errMemory
	}
	n, err := m.read(ctx, path, false)
	if err != nil {
		return "", err
	}
	return *n.Content, nil
}

type memoryArgs struct {
	Alias, Path, Query, Version, Content string
	Cursor                               *string
}

func (m Memory) Call(ctx context.Context, id, name string, args json.RawMessage) (any, error) {
	op, ok := strings.CutPrefix(name, "memory_")
	var a memoryArgs
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if !ok || descriptions[op] == "" || id == "" || !json.Valid(args) || dec.Decode(&a) != nil || !validAlias(a.Alias) {
		return nil, errMemory
	}
	g := m.Grants[id][a.Alias]
	if !g.valid() || !slices.Contains(g.Permissions, op) {
		return nil, errMemory
	}
	if op == "list" || op == "search" {
		return m.find(ctx, g.Path, op, a)
	}
	if strings.HasSuffix(g.Path, "/") {
		if !validNote(a.Path) {
			return nil, errMemory
		}
	} else if a.Path != "" {
		return nil, errMemory
	}
	path := g.Path + a.Path
	if op == "read" {
		n, err := m.read(ctx, path, true)
		if err != nil {
			return nil, err
		}
		return map[string]string{"content": *n.Content, "version": n.Version}, nil
	}
	if a.Content == "" || len(a.Content) > noteLimit || (op == "create" && a.Version != "") || (op != "create" && !validAlias(a.Version)) {
		return nil, errMemory
	}
	// Muninn forbids append with a version, so compare and swap the combined note.
	if op == "append" {
		n, err := m.read(ctx, path, true)
		if err != nil || n.Version != a.Version || len(*n.Content)+len(a.Content) > noteLimit {
			return nil, errMemory
		}
		a.Content = *n.Content + a.Content
	}
	write := map[string]any{"path": path, "content": a.Content, "append": false, "expected_absent": op == "create", "expected_version": nil}
	if op != "create" {
		write["expected_version"] = a.Version
	}
	n, err := m.request(ctx, "write_memory_note", write)
	if err != nil || !validAlias(n.Version) {
		return nil, errMemory
	}
	return map[string]string{"version": n.Version}, nil
}

func (m Memory) find(ctx context.Context, root, op string, a memoryArgs) (any, error) {
	if a.Path != "" || a.Cursor != nil && len(*a.Cursor) > 128 {
		return nil, errMemory
	}
	args := map[string]any{"path_prefix": strings.TrimSuffix(root, "/"), "cursor": a.Cursor, "limit": 50}
	tool := "list_memory_notes"
	if op == "search" {
		if strings.TrimSpace(a.Query) == "" || len(a.Query) > 512 {
			return nil, errMemory
		}
		tool = "recall_memory_notes"
		args["query"], args["regex"], args["filters"] = a.Query, nil, []string{}
		args["modified_after"], args["modified_before"] = nil, nil
	} else {
		args["glob"], args["order"], args["view"] = nil, "name_asc", "files"
	}
	r, err := m.request(ctx, tool, args)
	if err != nil {
		return nil, err
	}
	paths := r.Items
	if op == "search" {
		paths = []string{}
		for _, hit := range r.Hits {
			paths = append(paths, hit.Path)
		}
	}
	items := []string{}
	for _, path := range paths {
		relative, ok := strings.CutPrefix(path, root)
		if ok && (strings.HasSuffix(root, "/") && validNote(relative) || validNote(root) && relative == "") {
			items = append(items, relative)
		}
	}
	out := map[string]any{"items": items}
	if r.NextCursor != "" && len(r.NextCursor) <= 128 && !strings.ContainsAny(r.NextCursor, "/\\") {
		out["cursor"] = r.NextCursor
	}
	return out, nil
}
