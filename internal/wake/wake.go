// Package wake nudges agents that cannot listen on their own: it batches news per
// agent and keeps each provider under its documented rate limit.
package wake

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"

	"github.com/progamesigner/heimdall/internal/db/heimdall/public/table"
	"github.com/progamesigner/heimdall/internal/hub"
	"github.com/progamesigner/heimdall/internal/inflight"
	"github.com/progamesigner/heimdall/internal/netguard"
	"github.com/progamesigner/heimdall/internal/store"
	"github.com/progamesigner/heimdall/internal/webhooks"
)

// MinInterval spaces wakes from each provider's hourly limit (Grok routines 200/h, Claude routines 30/h).
var MinInterval = map[string]time.Duration{
	"webhook": 18 * time.Second, "claude_routine": 150 * time.Second, "hc": time.Second, "command": 30 * time.Second,
}

// Runner runs a program with text on stdin; hc and command wakes use it.
type Runner func(ctx context.Context, argv []string, stdin string) (code int, out string)

func runProgram(ctx context.Context, argv []string, stdin string) (int, string) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode(), string(out)
		}
		return 1, err.Error()
	}
	return 0, string(out)
}

type Options struct {
	Debounce      time.Duration
	MinInterval   map[string]time.Duration // overrides
	ClaudeAPIBase string
	Retries       int
	Backoff       func(n int) time.Duration
	Run           Runner
	HTTP          *http.Client
	AllowInsecure bool // permits http and private webhook addresses in tests
}

type Waker struct {
	hub     *hub.Hub
	opts    Options
	webhook *http.Client
	gaps    map[string]time.Duration
	wg      inflight.Group
}

func New(h *hub.Hub, log *slog.Logger, opts Options) *Waker {
	if opts.Debounce == 0 {
		opts.Debounce = 5 * time.Second
	}
	if opts.ClaudeAPIBase == "" {
		opts.ClaudeAPIBase = "https://api.anthropic.com"
	}
	if opts.Backoff == nil {
		opts.Backoff = func(n int) time.Duration { return 500 * time.Millisecond << n }
	}
	if opts.Run == nil {
		opts.Run = runProgram
	}
	if opts.HTTP == nil {
		opts.HTTP = &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	gaps := map[string]time.Duration{}
	for k, v := range MinInterval {
		gaps[k] = v
	}
	for k, v := range opts.MinInterval {
		gaps[k] = v
	}
	w := &Waker{hub: h, opts: opts, gaps: gaps}
	w.webhook = netguard.Client(30 * time.Second)
	if opts.AllowInsecure {
		w.webhook = opts.HTTP
	}
	w.wg.Start(log, h.Changed, w.claim)
	return w
}

func (w *Waker) claim() (func() error, time.Duration, error) {
	db := w.hub.DB()
	var id string
	var seq int64
	var lease *time.Time
	var attempt int
	var delay int64
	q := table.Wake
	queued := q.Queued.ADD(pg.INTERVAL(float64(w.opts.Debounce.Microseconds()), pg.MICROSECOND))
	due := pg.TimestampzExp(pg.GREATEST(q.Lease, q.Ready, queued))
	job := pg.CTE("job").AS(pg.SELECT(q.Agent, q.Seq, q.Attempt, due.AS("due")).FROM(q).
		ORDER_BY(due.ASC(), q.Queued.ASC()).LIMIT(1).FOR(pg.UPDATE().SKIP_LOCKED()))
	at := pg.TimestampzColumn("due").From(job)
	claimed := pg.CTE("claimed").AS(q.UPDATE(q.Lease).SET(inflight.Deadline(time.Minute)).FROM(job).
		WHERE(q.Agent.EQ(q.Agent.From(job)).AND(at.LT_EQ(pg.NOW()))).RETURNING(q.Lease))
	stmt := pg.WITH(job, claimed)(pg.SELECT(q.Agent.From(job), q.Seq.From(job), q.Attempt.From(job),
		pg.SELECT(q.Lease.From(claimed)).FROM(claimed), inflight.Delay(at)).FROM(job))
	err := store.Row(db, stmt).Scan(&id, &seq, &attempt, &lease, &delay)
	if err != nil {
		return nil, 0, err
	}
	if lease == nil {
		return nil, time.Duration(delay) * time.Microsecond, nil
	}
	return func() error { return w.fire(id, seq, *lease, attempt) }, 0, nil
}

func owned(id string, lease time.Time) pg.BoolExpression {
	q := table.Wake
	return q.Agent.EQ(pg.String(id)).AND(q.Lease.EQ(pg.TimestampzT(lease)))
}

func (w *Waker) fire(id string, seq int64, lease time.Time, attempt int) error {
	q := table.Wake
	if err := w.hub.Sync(context.Background()); err != nil {
		return err
	}
	a, err := w.hub.Agent(id)
	if err != nil {
		return nil
	}
	db := w.hub.DB()
	gap := w.gaps[a.Wake.Type]
	if a.LastWake != nil && attempt == 0 {
		ready := a.LastWake.At.Add(gap)
		res, err := q.UPDATE(q.Ready, q.Lease).SET(ready, pg.NULL).WHERE(owned(id, lease).AND(pg.TimestampzT(ready).GT(pg.NOW()))).Exec(db)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
	}
	finish := func(tx *sql.Tx) error {
		// Mail arriving during delivery needs a fresh wake.
		res, err := q.DELETE().WHERE(owned(id, lease).AND(q.Seq.EQ(pg.Int64(seq)))).Exec(tx)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return release(tx, id, lease, 0, 0)
		}
		return nil
	}
	text, unacked, err := Text(w.hub, a)
	if err != nil {
		return err
	}
	if unacked == 0 || a.Wake.Type == "none" || a.Wake.Type == "mcp_events" {
		return w.hub.WhileLive(id, finish)
	}
	// Reserve the provider interval even if the process dies during the request.
	res, err := q.UPDATE(q.Ready).SET(inflight.Deadline(gap)).WHERE(owned(id, lease).AND(q.Lease.GT(pg.NOW()))).Exec(db)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	ok, detail, retry := w.deliver(a, text, unacked)
	if retry && attempt < w.opts.Retries {
		finish = func(tx *sql.Tx) error { return release(tx, id, lease, attempt+1, w.opts.Backoff(attempt)) }
	}
	return w.hub.RecordWake(id, a.Wake.Type, ok, detail, finish)
}

func release(tx *sql.Tx, id string, lease time.Time, attempt int, delay time.Duration) error {
	q := table.Wake
	res, err := q.UPDATE(q.Lease, q.Attempt, q.Ready).SET(pg.NULL, attempt, inflight.Deadline(delay)).WHERE(owned(id, lease)).Exec(tx)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (w *Waker) deliver(a hub.Agent, text string, unacked int) (ok bool, detail string, retry bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	wk := a.Wake
	switch wk.Type {
	case "webhook":
		// Grok Bot routines take a bearer key; Standard Webhooks signing is added when a whsec_ secret is set.
		body, _ := json.Marshal(map[string]any{"text": text, "agent": a.ID, "unacked": unacked})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, wk.URL, bytes.NewReader(body))
		if err != nil {
			return false, "config error: invalid webhook URL", false
		}
		if wk.Secret != "" {
			h, err := webhooks.Sign(wk.Secret, "wake_"+a.ID+"_"+strconv.FormatInt(w.hub.Seq(), 10), body, time.Now())
			if err != nil {
				return false, "config error: " + err.Error(), false
			}
			req.Header = h
		}
		if !w.opts.AllowInsecure {
			if err := netguard.CheckURL(ctx, wk.URL); err != nil {
				return false, "config error: webhook URL " + err.Error(), false
			}
		}
		req.Header.Set("content-type", "application/json")
		if wk.Bearer != "" {
			req.Header.Set("authorization", "Bearer "+wk.Bearer)
		}
		res, err := w.webhook.Do(req)
		if err != nil {
			return false, err.Error(), true
		}
		_ = res.Body.Close()
		return res.StatusCode < 300 && res.StatusCode >= 200, "HTTP " + strconv.Itoa(res.StatusCode), res.StatusCode == 429 || res.StatusCode >= 500
	case "claude_routine":
		body, _ := json.Marshal(map[string]string{"text": text})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, w.opts.ClaudeAPIBase+"/v1/claude_code/routines/"+url.PathEscape(wk.RoutineID)+"/fire", bytes.NewReader(body))
		req.Header.Set("authorization", "Bearer "+wk.Token)
		req.Header.Set("anthropic-version", "2026-10-21")
		req.Header.Set("content-type", "application/json")
		res, err := w.opts.HTTP.Do(req)
		if err != nil {
			return false, err.Error(), true
		}
		defer res.Body.Close()
		var out struct {
			SessionID string `json:"claude_code_session_id"`
			Error     struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		_ = json.NewDecoder(res.Body).Decode(&out)
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			return true, "session " + out.SessionID, false
		}
		return false, strings.TrimSpace(fmt.Sprintf("HTTP %d %s", res.StatusCode, out.Error.Type)), res.StatusCode >= 500
	case "hc":
		code, out := w.opts.Run(ctx, []string{"hc", "send", wk.Terminal, text}, "")
		if code == 0 {
			return true, "sent to " + wk.Terminal, false
		}
		return false, fmt.Sprintf("hc exit %d: %s", code, clip(out, 200)), false
	case "command":
		code, out := w.opts.Run(ctx, wk.Argv, text)
		detail := "exit " + strconv.Itoa(code)
		if out = strings.TrimSpace(out); out != "" {
			detail += ": " + clip(out, 200)
		}
		return code == 0, detail, code != 0
	}
	return false, "no wake for " + wk.Type, false
}

func clip(s string, n int) string {
	if len(s) > n {
		return strings.ToValidUTF8(s[:n], "")
	}
	return s
}

func (w *Waker) StopClaiming() { w.wg.Stop() }
func (w *Waker) Stop()         { w.wg.Stop(); w.wg.Wait() }
func (w *Waker) Idle()         { inflight.Idle(w.hub.DB(), table.Wake) }

// Text is what a woken agent reads: how much is new, the newest item, and what to do.
func Text(h *hub.Hub, a hub.Agent) (string, int, error) {
	n, unacked, err := h.Newest(a.ID)
	if err != nil || unacked == 0 {
		return "", 0, err
	}
	about := n.Kind + " from " + n.FromHandle
	if n.AssignmentID != "" {
		about += " " + n.AssignmentID
	}
	if n.Title != "" {
		about += ` "` + n.Title + `"`
	}
	return fmt.Sprintf("Heimdall: %d new item(s) for %s.\nNewest: %s: %s\nUse the heimdall MCP tools: call inbox to read everything, ack what you have read, then respond with reply, assignment_update or request_approval.",
		unacked, a.Name, about, clip(n.Content, 1500)), unacked, nil
}
