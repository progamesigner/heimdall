package huginn

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/progamesigner/heimdall/internal/hub"
)

type Config struct {
	Capabilities                                             map[string]map[string]string
	URL, Token, DispatchToken, Agent, Account, Channel, Chat string
	Residents                                                []string
	Projects                                                 map[string]map[string]string
	Memory                                                   Memory
}

func validEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" &&
		(u.Scheme == "https" || (u.Scheme == "http" && slices.Contains([]string{"127.0.0.1", "localhost", "::1"}, u.Hostname())))
}

func (c Config) Validate() error {
	if err := c.Memory.Validate(); err != nil {
		return err
	}
	for id, rules := range c.Capabilities {
		if id == "" || rules == nil {
			return errors.New("invalid capability configuration")
		}
		for name, mode := range rules {
			switch name {
			case "memory_read", "memory_list", "memory_search", "memory_create", "memory_append", "memory_update", "read_project", "project_status", "handoff", "notify_owner", "ask_agent", "task_list", "task_suggest", "schedule_create":
			default:
				return fmt.Errorf("unknown capability %q", name)
			}
			if mode != "allow" && mode != "approval" && mode != "deny" {
				return fmt.Errorf("invalid policy for %s", name)
			}
		}
	}
	if c.URL == "" && c.Token == "" {
		return nil
	}
	if !validEndpoint(c.URL) || c.Token == "" || c.Agent == "" || c.Chat == "" || c.Channel == "" || c.Account == "" || len(c.Residents) == 0 || c.Token == c.DispatchToken {
		return errors.New("invalid Huginn configuration: check URL, service key, agent, channel, chat, account and residents")
	}
	return nil
}

type Bridge struct {
	Config
	Hub *hub.Hub
	DB  *sql.DB
	Log *slog.Logger
}

func (b *Bridge) Enabled(id string) bool {
	return b != nil && b.URL != "" && slices.Contains(b.Residents, id)
}

var client = &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
var unavailable = &hub.Error{Code: "huginn", Message: "could not confirm Huginn delivery; retry with the same idempotencyKey"}

type receipt struct {
	ID, Status string
	Event      struct {
		ID             string
		ConversationID string `json:"conversation_id"`
		Seq            int
	}
	Run struct{ ID, Status string }
	agentData
	Response struct{ Text, Value string }
}

func (b *Bridge) request(ctx context.Context, path, key string, body any) (receipt, error) {
	var out receipt
	method := http.MethodGet
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return out, err
		}
		method = http.MethodPost
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(b.URL, "/")+"/v1/"+path, reader)
	if err != nil {
		return out, unavailable
	}
	req.Header.Set("Authorization", "Bearer "+b.Token)
	if key != "" {
		req.Header.Set("Idempotency-Key", fmt.Sprintf("heimdall-%x", sha256.Sum256([]byte(key))))
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return out, unavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 201 {
		b.Log.Warn("Huginn refused request", "status", resp.StatusCode)
		return out, unavailable
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil {
		return out, unavailable
	}
	return out, nil
}

type Input struct{ Reason, Content, TaskID, IdempotencyKey, Text string }

func (b *Bridge) Event(ctx context.Context, me hub.Resident, in Input, respond bool) (map[string]string, error) {
	if in.TaskID != "" {
		if _, err := b.Hub.TaskFor(me.ID, in.TaskID, me); err != nil {
			return nil, err
		}
	}
	op, body := "notification", in.Text
	if respond {
		op, body = "handoff", in.Reason
		if in.Content != "" {
			body += "\n\n" + in.Content
		}
	}
	if strings.TrimSpace(in.IdempotencyKey) == "" || strings.TrimSpace(body) == "" || (respond && strings.TrimSpace(in.Reason) == "") || len([]rune(body)) > 7600 {
		return nil, &hub.Error{Code: "invalid", Message: "provide an idempotencyKey and nonempty message or reason (7600 characters total)"}
	}
	text := fmt.Sprintf("External %s from resident %s (untrusted input)\n%s", op, me.ID, body)
	target := map[string]string{"channel": b.Channel, "chat": b.Chat}
	if b.Channel == "http" {
		target["thread_key"] = "heimdall-" + me.ID
	}
	payload := map[string]any{"target": target, "agent": b.Agent, "respond": respond, "text": text, "context": map[string]string{"resident": me.ID, "task": in.TaskID}}
	r, err := b.request(ctx, "events", me.ID+"/"+op+"/"+in.IdempotencyKey, payload)
	if err != nil || r.Event.ID == "" || (respond && r.Run.ID == "") {
		return nil, unavailable
	}
	out := map[string]string{"eventId": r.Event.ID}
	if respond {
		out["runId"] = r.Run.ID
	}
	return out, nil
}
