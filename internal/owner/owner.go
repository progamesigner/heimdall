// Package owner is the owner's API for the Herdr mod and the CLI. Bind it to localhost or
// the tailnet; never expose it through the public tunnel.
package owner

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/progamesigner/heimdall/internal/events"
	"github.com/progamesigner/heimdall/internal/hub"
	"github.com/progamesigner/heimdall/internal/oauth"
)

type API struct {
	Hub      *hub.Hub
	Stopping <-chan struct{}
	Events   *events.Events
	OAuth    *oauth.Server
	Token    string
	Log      *slog.Logger
}

// PublicWake is a wake config without its secrets.
type PublicWake struct {
	Type      string `json:"type"`
	URL       string `json:"url,omitempty"`
	RoutineID string `json:"routineId,omitempty"`
	Terminal  string `json:"terminal,omitempty"`
	Command   string `json:"command,omitempty"`
}

type PublicAgent struct {
	hub.Agent
	Wake       PublicWake `json:"wake"`
	Unacked    int        `json:"unacked"`
	Subscribed bool       `json:"subscribed"`
}

func (a *API) public(ag hub.Agent) PublicAgent {
	_, unacked, _ := a.Hub.Newest(ag.ID)
	return publicAgent(ag, unacked, a.Events.Subscribed(ag.ID))
}

func publicAgent(ag hub.Agent, unacked int, subscribed bool) PublicAgent {
	w := PublicWake{Type: ag.Wake.Type, URL: ag.Wake.URL, RoutineID: ag.Wake.RoutineID, Terminal: ag.Wake.Terminal}
	if len(ag.Wake.Argv) > 0 {
		w.Command = ag.Wake.Argv[0]
	}
	ag.Wake = hub.Wake{}
	return PublicAgent{Agent: ag, Wake: w, Unacked: unacked, Subscribed: subscribed}
}

type State struct {
	hub.Snapshot
	Agents []PublicAgent `json:"agents"`
	// Raven's Rest still reads these names.
	Residents     []PublicAgent     `json:"residents"`
	ResidentNames map[string]string `json:"residentNames"`
}

// Snapshot is the owner's whole view, with pending OAuth connections among what needs them.
func (a *API) Snapshot() (State, error) {
	now := time.Now()
	s := State{Snapshot: a.Hub.Snapshot(now), Agents: []PublicAgent{}}
	subscribed, err := a.Events.Subscribers(now)
	if err != nil {
		return State{}, err
	}
	for _, ag := range a.Hub.Agents() {
		s.Agents = append(s.Agents, publicAgent(ag, s.Unacked[ag.ID], subscribed[ag.ID]))
	}
	s.Residents, s.ResidentNames = s.Agents, s.AgentNames
	pending, err := a.OAuth.Pending()
	if err != nil {
		return State{}, err
	}
	for _, p := range pending {
		text := fmt.Sprintf("%s wants to connect, returning to %s · code %s", p.ClientName, p.RedirectHost, p.Code)
		s.NeedsYou = append(s.NeedsYou, hub.Need{Kind: "connect", ID: p.ID, From: p.ClientName, Text: text, At: p.Created})
	}
	slices.SortStableFunc(s.NeedsYou, func(a, b hub.Need) int { return a.At.Compare(b.At) })
	return s, nil
}

// checkWake refuses what the waker would never deliver to.
func checkWake(in hub.AgentInput) error {
	if in.Wake != nil && in.Wake.Type == "webhook" && !strings.HasPrefix(in.Wake.URL, "https://") {
		return &hub.Error{Code: "invalid", Message: "wake.url must be https"}
	}
	return nil
}

func (a *API) Routes(mux *http.ServeMux) {
	route := func(pattern string, fn func(r *http.Request) (int, any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			given := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if a.Token == "" || subtle.ConstantTimeCompare([]byte(given), []byte(a.Token)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
			if err := a.Hub.Sync(r.Context()); err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "database unavailable"})
				return
			}
			status, out, err := fn(r)
			if err != nil {
				var he *hub.Error
				if errors.As(err, &he) {
					codes := map[string]int{"not_found": 404, "conflict": 409, "forbidden": 403, "expired": 410, "too_large": 413}
					status := codes[he.Code]
					if status == 0 {
						status = http.StatusBadRequest
					}
					writeJSON(w, status, map[string]string{"error": he.Code, "message": he.Message})
					return
				}
				a.Log.Error("owner api", "path", r.URL.Path, "err", err)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
				return
			}
			writeJSON(w, status, out)
		})
	}
	ok := map[string]bool{"ok": true}

	route("GET /api/state", func(r *http.Request) (int, any, error) {
		s, err := a.Snapshot()
		return http.StatusOK, s, err
	})
	route("GET /api/wait", func(r *http.Request) (int, any, error) {
		since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		secs, err := strconv.Atoi(r.URL.Query().Get("timeout"))
		if err != nil || secs <= 0 {
			secs = 25
		}
		changed := a.Hub.Changed()
		if a.Hub.Seq() <= since {
			select {
			case <-changed:
			case <-a.Stopping:
			case <-time.After(time.Duration(min(secs, 55)) * time.Second):
				if err := a.Hub.Sync(r.Context()); err != nil {
					return 0, nil, err
				}
			case <-r.Context().Done():
			}
		}
		return 200, map[string]int64{"seq": a.Hub.Seq()}, nil
	})
	route("POST /api/agents", input(201, func(_ string, in hub.AgentInput) (any, error) {
		if err := checkWake(in); err != nil {
			return nil, err
		}
		ag, token, err := a.Hub.AddAgent(in)
		if err != nil {
			return nil, err
		}
		return map[string]any{"agent": a.public(ag), "token": token}, nil
	}))
	route("PATCH /api/agents/{id}", input(200, func(id string, in hub.AgentInput) (any, error) {
		if err := checkWake(in); err != nil {
			return nil, err
		}
		ag, err := a.Hub.UpdateAgent(id, in)
		if err != nil {
			return nil, err
		}
		return a.public(ag), nil
	}))
	route("DELETE /api/agents/{id}", func(r *http.Request) (int, any, error) {
		return 200, ok, a.Hub.RemoveAgent(r.PathValue("id"))
	})
	route("POST /api/agents/{id}/token", func(r *http.Request) (int, any, error) {
		t, err := a.Hub.RotateToken(r.PathValue("id"))
		return 200, map[string]string{"token": t}, err
	})
	route("POST /api/messages", input(201, func(_ string, in hub.SendInput) (any, error) {
		return a.Hub.Send(hub.Owner, in)
	}))
	route("POST /api/messages/{id}/reply", input(201, func(id string, in hub.ReplyInput) (any, error) {
		in.MessageID = id
		return a.Hub.Reply(hub.Owner, in)
	}))
	dismiss := func(r *http.Request) (int, any, error) { return 200, ok, a.Hub.Dismiss(r.PathValue("id")) }
	route("POST /api/messages/{id}/dismiss", dismiss)
	route("GET /api/assignments/{id}", func(r *http.Request) (int, any, error) {
		as, err := a.Hub.Assignment(hub.Owner, r.PathValue("id"))
		return 200, as, err
	})
	route("PATCH /api/assignments/{id}", input(200, func(id string, in hub.AssignmentUpdate) (any, error) {
		in.AssignmentID = id
		return a.Hub.UpdateAssignment(hub.Owner, in)
	}))
	route("POST /api/approvals/{id}/decide", input(200, func(id string, in struct{ Decision string }) (any, error) {
		return a.Hub.DecideApproval(id, in.Decision, time.Now)
	}))
	// Raven's Rest still calls these two.
	route("POST /api/questions/{id}/answer", input(200, func(id string, in struct{ Answer string }) (any, error) {
		return a.Hub.Reply(hub.Owner, hub.ReplyInput{MessageID: id, Content: in.Answer})
	}))
	route("POST /api/notices/{id}/dismiss", dismiss)
	route("GET /api/connections", func(r *http.Request) (int, any, error) {
		g, err := a.OAuth.Grants()
		if g == nil {
			g = []oauth.Grant{}
		}
		if err != nil {
			return 0, nil, err
		}
		pending, err := a.OAuth.Pending()
		return http.StatusOK, map[string]any{"pending": pending, "grants": g}, err
	})
	route("POST /api/connections/requests/{id}/approve", input(200, func(id string, in struct{ Agent, Name string }) (any, error) {
		return ok, a.OAuth.Approve(id, in.Agent, in.Name)
	}))
	route("POST /api/connections/requests/{id}/deny", func(r *http.Request) (int, any, error) {
		return 200, ok, a.OAuth.Deny(r.PathValue("id"))
	})
	route("DELETE /api/connections/{id}", func(r *http.Request) (int, any, error) {
		return 200, ok, a.OAuth.Revoke(r.PathValue("id"))
	})
}

func input[T any](status int, run func(string, T) (any, error)) func(*http.Request) (int, any, error) {
	return func(r *http.Request) (int, any, error) {
		var v T
		raw, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
		if err != nil {
			return 0, nil, err
		}
		if len(raw) > 1<<20 {
			return 0, nil, &hub.Error{Code: "too_large", Message: "body exceeds 1 MiB"}
		}
		if len(bytes.TrimSpace(raw)) > 0 && json.Unmarshal(raw, &v) != nil {
			return 0, nil, &hub.Error{Code: "invalid", Message: "invalid JSON"}
		}
		out, err := run(r.PathValue("id"), v)
		return status, out, err
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
