// Package mcp serves agents over MCP Streamable HTTP: nine tools to reach each other and the
// owner, and the events extension. It is stateless: no session id, no server stream.
package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/progamesigner/heimdall/internal/events"
	"github.com/progamesigner/heimdall/internal/hub"
	"github.com/progamesigner/heimdall/internal/jsonrpc"
	"github.com/progamesigner/heimdall/internal/oauth"
)

var ProtocolVersions = []string{"2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

const instructions = `Heimdall connects you with your owner and with other agents they chose for you.
1. Call inbox without a cursor to read what you have not acknowledged; ack each seq once you have handled it. Ack means received: it never accepts, finishes or approves anything.
2. For each assignment: assignment_update to running when you start, completed with a result when done, failed or waiting with a note that says why. On a cancel_request, stop and set cancelled.
3. Use reply to answer a message or question; it reaches only the sender. Do not reply when there is nothing to add.
4. Use send to start something: a message, a question (with options if you can), a notice, or an assignment for an agent you may assign to. Call agents to see who you can reach. The owner is @owner.
5. Before acting outside (send, buy, delete, publish), call request_approval and wait for a decision item. No reply or message counts as approval. Without a decision by its expiresAt the request has expired and none will come; ask again, with a new idempotencyKey, if you still need it.
Reuse the same idempotencyKey when you retry a call. assignment_update takes none; an update identical to the last one is ignored while the work is open.`

var routed = []string{"events/poll", "events/stream", "events/subscribe", "events/unsubscribe"}

var tools = json.RawMessage(`[
{"name":"whoami","description":"Who you are here, how many inbox items are unacknowledged, and your unfinished assignments, given to you and given by you.",
 "inputSchema":{"type":"object","properties":{}},"annotations":{"readOnlyHint":true}},
{"name":"agents","description":"Who you can start a conversation with: the owner and the agents they allowed. canAssign says who takes assignments from you. A description or capability says what an agent is good at, not what it is permitted to do.",
 "inputSchema":{"type":"object","properties":{}},"annotations":{"readOnlyHint":true}},
{"name":"send","description":"Start something with one or more recipients. Types: message; question (wants a reply; with options the reply is exactly one of them); notice (for information, takes no reply; needs a title); assignment (work for one agent; needs a title and an idempotencyKey, and returns its id). It reaches every recipient or none, and recipients do not see each other.",
 "inputSchema":{"type":"object","properties":{"to":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":20,"description":"@handle or agent id; @owner is the owner"},"type":{"type":"string","enum":["message","question","notice","assignment"]},"title":{"type":"string"},"content":{"type":"string"},"options":{"type":"array","items":{"type":"string"},"minItems":2,"maxItems":8},"url":{"type":"string"},"assignmentId":{"type":"string","description":"the assignment this is about"},"idempotencyKey":{"type":"string"}},"required":["to","type"]}},
{"name":"inbox","description":"Read your inbox. Without a cursor: what you have not acknowledged, oldest first. With one: everything after it. Kinds: message, question, notice, reply, assignment, assignment_update, cancel_request, decision. A completed assignment_update carries the result; otherwise read it with assignment_get. Delivery is at least once.",
 "inputSchema":{"type":"object","properties":{"cursor":{"type":"integer","description":"the cursor from an earlier call"},"limit":{"type":"integer","minimum":1,"maximum":100}}},"annotations":{"readOnlyHint":true}},
{"name":"ack","description":"Mark your inbox items as received. Safe to repeat. It does not accept, finish or approve anything.",
 "inputSchema":{"type":"object","properties":{"seqs":{"type":"array","items":{"type":"integer"},"minItems":1}},"required":["seqs"]},"annotations":{"idempotentHint":true}},
{"name":"reply","description":"Reply to a message or question in your inbox. It goes only to whoever sent it.",
 "inputSchema":{"type":"object","properties":{"messageId":{"type":"string"},"content":{"type":"string"},"idempotencyKey":{"type":"string"}},"required":["messageId","content"]}},
{"name":"assignment_get","description":"Read an assignment you were given or gave: description, status, note, result, and whether cancelling was requested.",
 "inputSchema":{"type":"object","properties":{"assignmentId":{"type":"string"}},"required":["assignmentId"]},"annotations":{"readOnlyHint":true}},
{"name":"assignment_update","description":"Report on work you were given: received, running, waiting or failed (both need a note), completed (with a result) or cancelled. If you gave the work, the only status you can set is cancelled, which asks the assignee to stop; it is cancelled once the status says so.",
 "inputSchema":{"type":"object","properties":{"assignmentId":{"type":"string"},"status":{"type":"string","enum":["received","running","waiting","completed","failed","cancelled"]},"note":{"type":"string"},"result":{"type":"string"}},"required":["assignmentId","status"]}},
{"name":"request_approval","description":"Ask the owner to approve one action before you take it (sending, paying, deleting, publishing). The decision arrives in your inbox as a decision item; never act without approve.",
 "inputSchema":{"type":"object","properties":{"action":{"type":"string"},"detail":{"type":"string"},"assignmentId":{"type":"string"},"ttlMinutes":{"type":"integer","minimum":5,"maximum":10080},"idempotencyKey":{"type":"string"}},"required":["action"]}}
]`)

type Handler struct {
	Version string
	Hub     *hub.Hub
	Events  *events.Events
	OAuth   *oauth.Server
	Log     *slog.Logger
}

// ServeHTTP handles POST /mcp (bearer: agent token or OAuth access token) and POST /mcp/{token}.
// The path form is for clients whose only choice besides OAuth is "no authentication";
// the token then shows up in URLs and logs.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "stream not supported", http.StatusMethodNotAllowed)
		return
	}
	if err := h.Hub.Sync(r.Context()); err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	unauthorized := func() {
		if r.PathValue("token") != "" {
			http.Error(w, `{"error":"invalid_token"}`, http.StatusUnauthorized)
			return
		}
		h.OAuth.Challenge(w, r, r.Header.Get("Authorization") != "")
	}
	me, ok, err := h.authenticate(r)
	if err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	if !ok {
		unauthorized()
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	if t := bytes.TrimSpace(body); len(t) > 0 && t[0] == '[' {
		reply(http.StatusBadRequest, jsonrpc.Response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: jsonrpc.Errorf(jsonrpc.InvalidRequest, "batches are not supported", nil)})
		return
	}
	var req jsonrpc.Request
	if err := json.Unmarshal(body, &req); err != nil || !req.ValidEnvelope() {
		problem := jsonrpc.Errorf(jsonrpc.InvalidRequest, "invalid request", nil)
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			problem = jsonrpc.Errorf(jsonrpc.ParseError, "parse error", nil)
		}
		reply(http.StatusBadRequest, jsonrpc.Response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: problem})
		return
	}
	h.logRequest(r, me, req)
	if slices.Contains(routed, req.Method) && r.Header.Get("Mcp-Name") != "" {
		var p struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if r.Header.Get("Mcp-Name") != p.Name {
			reply(http.StatusBadRequest, jsonrpc.Response{JSONRPC: "2.0", ID: idOrNull(req.ID), Error: jsonrpc.Errorf(jsonrpc.HeaderMismatch, "HeaderMismatch", nil)})
			return
		}
	}
	if len(req.ID) == 0 || string(req.ID) == "null" {
		reply(http.StatusAccepted, nil) // a notification or a response
		return
	}
	if _, err := h.Hub.Agent(me.ID); err != nil { // removed while the body was arriving
		unauthorized()
		return
	}
	result, rpcErr := h.call(r, me, req)
	resp := jsonrpc.Response{JSONRPC: "2.0", ID: req.ID, Result: result, Error: rpcErr}
	reply(http.StatusOK, resp)
}

// logRequest records which methods a client calls, to see how it negotiates; never tool arguments.
func (h *Handler) logRequest(r *http.Request, me hub.Agent, req jsonrpc.Request) {
	if !h.Log.Enabled(r.Context(), slog.LevelDebug) {
		return
	}
	attrs := []any{"method", req.Method, "agent", me.Handle, "notification", len(req.ID) == 0 || string(req.ID) == "null"}
	var p struct {
		ProtocolVersion string          `json:"protocolVersion"`
		Capabilities    json.RawMessage `json:"capabilities"`
		ClientInfo      json.RawMessage `json:"clientInfo"`
		Name            string          `json:"name"`
	}
	_ = json.Unmarshal(req.Params, &p)
	switch req.Method {
	case "initialize":
		attrs = append(attrs, "protocolVersion", p.ProtocolVersion, "capabilities", string(p.Capabilities), "clientInfo", string(p.ClientInfo))
	case "tools/call", "events/subscribe", "events/poll", "events/unsubscribe":
		attrs = append(attrs, "name", p.Name)
	}
	h.Log.Debug("mcp request", attrs...)
}

func idOrNull(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func (h *Handler) authenticate(r *http.Request) (hub.Agent, bool, error) {
	if t := r.PathValue("token"); t != "" {
		if !strings.HasPrefix(t, "hr_") {
			return hub.Agent{}, false, nil
		}
		a, ok := h.Hub.Authenticate(t)
		return a, ok, nil
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	token = strings.TrimSpace(token)
	if !ok || token == "" {
		return hub.Agent{}, false, nil
	}
	if strings.HasPrefix(token, "hr_") {
		a, ok := h.Hub.Authenticate(token)
		return a, ok, nil
	}
	return h.OAuth.Authenticate(r, token)
}

func (h *Handler) serverInfo() map[string]any {
	version := h.Version
	if version == "" {
		version = "dev"
	}
	return map[string]any{"name": "heimdall", "title": "Heimdall", "version": version}
}

func capabilities() map[string]any {
	// ChatGPT reads capabilities.events (OpenAI's MCP Events guide); the draft spec names an extension.
	return map[string]any{"tools": map[string]any{"listChanged": false}, "events": map[string]any{}, "extensions": map[string]any{events.Extension: map[string]any{}}}
}

func (h *Handler) call(r *http.Request, me hub.Agent, req jsonrpc.Request) (any, *jsonrpc.Error) {
	var rpcErr *jsonrpc.Error
	params := req.Params
	if len(params) == 0 {
		params = json.RawMessage("{}")
	}
	complete := func(m map[string]any, err error) (any, *jsonrpc.Error) {
		if err != nil {
			if errors.As(err, &rpcErr) {
				return nil, rpcErr
			}
			h.Log.Error("rpc", "method", req.Method, "err", err)
			return nil, jsonrpc.Errorf(jsonrpc.Internal, "internal error", nil)
		}
		m["resultType"] = "complete"
		return m, nil
	}
	switch req.Method {
	case "initialize":
		return map[string]any{"protocolVersion": protocolVersion(params), "capabilities": capabilities(), "serverInfo": h.serverInfo(), "instructions": instructions}, nil
	case "server/discover":
		return map[string]any{"resultType": "complete", "supportedVersions": ProtocolVersions, "capabilities": capabilities(), "serverInfo": h.serverInfo(), "instructions": instructions}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, jsonrpc.Errorf(jsonrpc.InvalidParams, "bad params", nil)
		}
		if len(p.Arguments) == 0 || string(p.Arguments) == "null" {
			p.Arguments = json.RawMessage("{}")
		}
		run, ok := handlers[p.Name]
		if !ok {
			return nil, jsonrpc.Errorf(jsonrpc.InvalidParams, "unknown tool "+p.Name, nil)
		}
		out, err := run(h.Hub, me, p.Arguments)
		if err == nil {
			out, err = toolResult(out)
		}
		if err != nil {
			var he *hub.Error
			if errors.As(err, &he) {
				return map[string]any{"content": []map[string]string{{"type": "text", "text": he.Error()}}, "isError": true}, nil
			}
			h.Log.Error("tool", "name", p.Name, "err", err)
			return nil, jsonrpc.Errorf(jsonrpc.Internal, "internal error", nil)
		}
		return out, nil
	case "events/list":
		return complete(h.Events.List(), nil)
	case "events/poll", "events/subscribe", "events/unsubscribe":
		var p events.Params
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, jsonrpc.Errorf(jsonrpc.InvalidParams, "bad params", nil)
		}
		switch req.Method {
		case "events/poll":
			return complete(h.Events.Poll(me.ID, p))
		case "events/subscribe":
			return complete(h.Events.Subscribe(r.Context(), me.ID, p))
		default:
			return complete(h.Events.Unsubscribe(r.Context(), me.ID, p))
		}
	}
	return nil, jsonrpc.Errorf(jsonrpc.MethodNotFound, "method not found: "+req.Method, nil)
}

func protocolVersion(params json.RawMessage) string {
	var p struct{ ProtocolVersion string }
	_ = json.Unmarshal(params, &p)
	if slices.Contains(ProtocolVersions, p.ProtocolVersion) {
		return p.ProtocolVersion
	}
	return ProtocolVersions[0]
}

func toolResult(out any) (map[string]any, error) {
	raw, err := json.Marshal(out)
	return map[string]any{"content": []map[string]string{{"type": "text", "text": string(raw)}}, "structuredContent": json.RawMessage(raw), "isError": false}, err
}

// tool decodes a tool's arguments into T and runs it.
func tool[T any](run func(h *hub.Hub, me hub.Agent, in T) (any, error)) func(*hub.Hub, hub.Agent, json.RawMessage) (any, error) {
	return func(h *hub.Hub, me hub.Agent, args json.RawMessage) (any, error) {
		var in T
		if err := json.Unmarshal(args, &in); err != nil {
			problem := "arguments do not match the tool's schema"
			if te, ok := errors.AsType[*json.UnmarshalTypeError](err); ok && te.Field != "" {
				problem += ": " + te.Field + " is the wrong type (" + te.Value + ")"
			}
			return nil, &hub.Error{Code: "invalid", Message: problem}
		}
		return run(h, me, in)
	}
}

// The hub checks again, under its lock, that me is still active and may do this.
var handlers = map[string]func(*hub.Hub, hub.Agent, json.RawMessage) (any, error){
	"whoami": tool(func(h *hub.Hub, me hub.Agent, _ struct{}) (any, error) {
		mine, delegated, unacked, err := h.Open(me.ID)
		brief := func(in []hub.Assignment) []hub.AssignmentRef {
			out := make([]hub.AssignmentRef, len(in))
			for i, a := range in {
				out[i] = hub.AssignmentRef{ID: a.ID, Title: a.Title, Status: a.Status, CancelRequested: a.CancelRequested}
			}
			return out
		}
		return map[string]any{"id": me.ID, "handle": "@" + me.Handle, "name": me.Name, "kind": me.Kind, "description": me.Description,
			"wake": me.Wake.Type, "unacked": unacked, "assignments": brief(mine), "delegated": brief(delegated), "now": time.Now().UTC()}, err
	}),
	"agents": tool(func(h *hub.Hub, me hub.Agent, _ struct{}) (any, error) {
		peers, err := h.Peers(me.ID)
		return map[string]any{"agents": peers}, err
	}),
	"send": tool(func(h *hub.Hub, me hub.Agent, in hub.SendInput) (any, error) { return h.Send(me.ID, in) }),
	"inbox": tool(func(h *hub.Hub, me hub.Agent, in struct {
		Cursor *int64 `json:"cursor"`
		Limit  int    `json:"limit"`
	}) (any, error) {
		if in.Limit <= 0 {
			in.Limit = 50
		}
		return h.Inbox(me.ID, in.Cursor, min(in.Limit, 100))
	}),
	"ack": tool(func(h *hub.Hub, me hub.Agent, in struct {
		Seqs []int64 `json:"seqs"`
	}) (any, error) {
		n, err := h.Ack(me.ID, in.Seqs)
		return map[string]int{"acked": n}, err
	}),
	"reply": tool(func(h *hub.Hub, me hub.Agent, in hub.ReplyInput) (any, error) { return h.Reply(me.ID, in) }),
	"assignment_get": tool(func(h *hub.Hub, me hub.Agent, in struct {
		AssignmentID string `json:"assignmentId"`
	}) (any, error) {
		return h.Assignment(me.ID, in.AssignmentID)
	}),
	"assignment_update": tool(func(h *hub.Hub, me hub.Agent, in hub.AssignmentUpdate) (any, error) {
		return h.UpdateAssignment(me.ID, in)
	}),
	"request_approval": tool(func(h *hub.Hub, me hub.Agent, in hub.ApprovalInput) (any, error) {
		return h.RequestApproval(me.ID, in)
	}),
}
