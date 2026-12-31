// Package events implements the MCP Events extension (io.modelcontextprotocol/events):
// an agent's inbox delivered as signed webhooks, or read by polling.
package events

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"

	"github.com/progamesigner/heimdall/internal/db/heimdall/public/table"
	"github.com/progamesigner/heimdall/internal/hub"
	"github.com/progamesigner/heimdall/internal/inflight"
	"github.com/progamesigner/heimdall/internal/jsonrpc"
	"github.com/progamesigner/heimdall/internal/netguard"
	"github.com/progamesigner/heimdall/internal/store"
	"github.com/progamesigner/heimdall/internal/webhooks"
)

const (
	Extension = "io.modelcontextprotocol/events"
	EventName = "inbox.message"
	maxBody   = 256 * 1024
)

const (
	defaultTTL = time.Hour
	minTTL     = time.Minute
	maxTTL     = 24 * time.Hour
)

var eventTypes = []map[string]any{{
	"name":        EventName,
	"description": "A new item in your Heimdall inbox: a message, question, notice, reply, assignment or change to one, or an approval decision. Call the inbox tool to read and ack it.",
	"delivery":    []string{"webhook", "poll"},
	"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
	"payloadSchema": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"seq": map[string]any{"type": "integer"}, "kind": map[string]any{"type": "string"}, "from": map[string]any{"type": "string"},
			"assignmentId": map[string]any{"type": "string"}, "title": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"},
		},
		"required": []string{"seq", "kind"},
	},
}}

type sub struct {
	id, agent, name, url, secret string
}

type Options struct {
	// AllowInsecure permits http and private callback addresses. Tests only.
	AllowInsecure bool
	// Backoff before retry n (1-based); defaults to 250ms·2ⁿ.
	Backoff func(n int) time.Duration
}

type Events struct {
	hub    *hub.Hub
	db     *sql.DB
	log    *slog.Logger
	opts   Options
	client *http.Client
	wg     inflight.Group
}

func New(h *hub.Hub, db *sql.DB, log *slog.Logger, opts Options) *Events {
	ev := &Events{hub: h, db: db, log: log, opts: opts, client: netguard.Client(10 * time.Second)}
	if opts.AllowInsecure {
		ev.client = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if ev.opts.Backoff == nil {
		ev.opts.Backoff = func(n int) time.Duration { return 250 * time.Millisecond << n }
	}
	return ev
}

func (ev *Events) Start()  { ev.wg.Start(ev.log, ev.hub.Changed, ev.claim) }
func (ev *Events) Stop()   { ev.wg.Stop() }
func (ev *Events) Wait()   { ev.wg.Wait() }
func (ev *Events) Settle() { inflight.Idle(ev.db, table.Delivery) }

func (ev *Events) List() map[string]any { return map[string]any{"events": eventTypes} }

type Params struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Cursor    *string         `json:"cursor"`
	MaxEvents int             `json:"maxEvents"`
	TTLMs     *int64          `json:"ttlMs"`
	Delivery  struct {
		Mode   string `json:"mode"`
		URL    string `json:"url"`
		Secret string `json:"secret"`
	} `json:"delivery"`
}

func checkName(name string) error {
	if name != EventName {
		return jsonrpc.Errorf(jsonrpc.NotFound, "unknown event "+name, map[string]string{"kind": "event"})
	}
	return nil
}

// Occurrence is one event as MCP Events delivers it.
func Occurrence(it hub.Item) map[string]any {
	text := it.Content
	if len(text) > 8000 {
		text = strings.ToValidUTF8(text[:8000], "")
	}
	return map[string]any{
		"eventId":   "evt_" + strconv.FormatInt(it.Seq, 10),
		"name":      EventName,
		"timestamp": it.At,
		"data":      map[string]any{"seq": it.Seq, "kind": it.Kind, "from": it.From, "assignmentId": it.AssignmentID, "title": it.Title, "content": text},
		"cursor":    strconv.FormatInt(it.Seq, 10),
	}
}

func (ev *Events) Poll(agent string, p Params) (map[string]any, error) {
	if err := checkName(p.Name); err != nil {
		return nil, err
	}
	after := ev.hub.Seq()
	if p.Cursor != nil {
		n, err := strconv.ParseInt(*p.Cursor, 10, 64)
		if err != nil || n < 0 {
			return nil, jsonrpc.Errorf(jsonrpc.InvalidParams, "bad cursor", nil)
		}
		after = n
	}
	limit := p.MaxEvents
	if limit <= 0 {
		limit = 50
	}
	page, err := ev.hub.Inbox(agent, &after, min(limit, 200))
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(page.Items))
	for _, it := range page.Items {
		out = append(out, Occurrence(it))
	}
	return map[string]any{"events": out, "cursor": strconv.FormatInt(page.Cursor, 10), "truncated": false, "hasMore": page.HasMore, "nextPollMs": 30000}, nil
}

func subID(agent, url, name string, args json.RawMessage) string {
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	raw, _ := json.Marshal([]any{agent, url, name, args})
	sum := sha256.Sum256(raw)
	return "sub_" + hex.EncodeToString(sum[:])[:24]
}

func (ev *Events) checkURL(ctx context.Context, raw string) error {
	if raw == "" {
		return jsonrpc.Errorf(jsonrpc.InvalidParams, "delivery.url is required", nil)
	}
	if ev.opts.AllowInsecure {
		return nil
	}
	if err := netguard.CheckURL(ctx, raw); err != nil {
		return jsonrpc.Errorf(jsonrpc.InvalidParams, "delivery.url "+err.Error(), nil)
	}
	return nil
}

// Subscribe upserts a webhook subscription. A new callback URL must echo a challenge first.
func (ev *Events) Subscribe(ctx context.Context, agent string, p Params) (map[string]any, error) {
	if err := checkName(p.Name); err != nil {
		return nil, err
	}
	if _, err := ev.hub.Agent(agent); err != nil {
		return nil, err
	}
	d := p.Delivery
	if d.Mode != "webhook" {
		return nil, jsonrpc.Errorf(jsonrpc.InvalidParams, "only webhook delivery is supported by events/subscribe", nil)
	}
	if _, err := webhooks.Key(d.Secret); err != nil {
		return nil, jsonrpc.Errorf(jsonrpc.InvalidParams, "delivery.secret must be whsec_ + base64 of 24-64 bytes", nil)
	}
	if err := ev.checkURL(ctx, d.URL); err != nil {
		return nil, err
	}
	s := sub{id: subID(agent, d.URL, p.Name, p.Arguments), agent: agent, name: p.Name, url: d.URL, secret: d.Secret}
	var verified string
	v := table.VerifiedCallback
	query, args := pg.SELECT(v.Agent).FROM(v).WHERE(v.Agent.EQ(pg.String(agent)).AND(v.URL.EQ(pg.String(d.URL)))).Sql()
	err := ev.db.QueryRowContext(ctx, query, args...).Scan(&verified)
	needsVerification := errors.Is(err, sql.ErrNoRows)
	if needsVerification {
		if err := ev.verify(ctx, s); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	ttl := defaultTTL
	if p.TTLMs != nil {
		ttl = min(max(time.Duration(*p.TTLMs)*time.Millisecond, minTTL), maxTTL)
	}
	expires := time.Now().Add(ttl).UTC().Truncate(time.Millisecond)
	if err := ev.hub.WhileLive(agent, func(tx *sql.Tx) error {
		if needsVerification {
			if _, err := v.INSERT(v.Agent, v.URL, v.VerifiedAt).VALUES(agent, d.URL, time.Now()).
				ON_CONFLICT(v.Agent, v.URL).DO_UPDATE(pg.SET(v.VerifiedAt.SET(v.EXCLUDED.VerifiedAt))).ExecContext(ctx, tx); err != nil {
				return err
			}
		}
		sub := table.EventSub
		_, err := sub.INSERT(sub.ID, sub.Agent, sub.Name, sub.URL, sub.Secret, sub.ExpiresAt).
			VALUES(s.id, agent, s.name, s.url, s.secret, expires).ON_CONFLICT(sub.ID).
			DO_UPDATE(pg.SET(sub.Secret.SET(sub.EXCLUDED.Secret), sub.ExpiresAt.SET(sub.EXCLUDED.ExpiresAt))).ExecContext(ctx, tx)
		return err
	}); err != nil {
		return nil, err
	}
	return map[string]any{"id": s.id, "refreshBefore": expires, "cursor": strconv.FormatInt(ev.hub.Seq(), 10), "truncated": false}, nil
}

func (ev *Events) verify(ctx context.Context, s sub) error {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	challenge := hex.EncodeToString(b)
	id := make([]byte, 8)
	_, _ = rand.Read(id)
	status, body := ev.post(ctx, s, "msg_verification_"+hex.EncodeToString(id), map[string]string{"type": "verification", "challenge": challenge})
	var echo struct {
		Challenge string `json:"challenge"`
	}
	_ = json.Unmarshal(body, &echo)
	if status >= 200 && status < 300 && subtle.ConstantTimeCompare([]byte(echo.Challenge), []byte(challenge)) == 1 {
		return nil
	}
	reason := "challenge_failed"
	if status <= 0 {
		reason = "connection_refused"
	}
	return jsonrpc.Errorf(jsonrpc.CallbackEndpoint, "callback verification failed", map[string]string{"reason": reason})
}

func (ev *Events) Unsubscribe(ctx context.Context, agent string, p Params) (map[string]any, error) {
	if err := checkName(p.Name); err != nil {
		return nil, err
	}
	sub := table.EventSub
	_, err := sub.DELETE().WHERE(sub.Agent.EQ(pg.String(agent)).AND(sub.Name.EQ(pg.String(p.Name))).AND(sub.URL.EQ(pg.String(p.Delivery.URL)))).ExecContext(ctx, ev.db)
	return map[string]any{}, err
}

// Subscribers reads all active subscriptions at the same instant for the owner view.
func (ev *Events) Subscribers(now time.Time) (map[string]bool, error) {
	sub := table.EventSub
	query, args := pg.SELECT(sub.Agent).DISTINCT().FROM(sub).WHERE(sub.ExpiresAt.GT(pg.TimestampzT(now))).Sql()
	rows, err := ev.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	active := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		active[id] = true
	}
	return active, rows.Err()
}

// Subscribed reports whether the agent has a live subscription.
func (ev *Events) Subscribed(agent string) bool {
	var n int
	sub := table.EventSub
	_ = store.Row(ev.db, pg.SELECT(pg.COUNT(sub.ID)).FROM(sub).WHERE(sub.Agent.EQ(pg.String(agent)).AND(sub.ExpiresAt.GT(pg.TimestampzT(time.Now()))))).Scan(&n)
	return n > 0
}

func (ev *Events) claim() (func() error, time.Duration, error) {
	var s sub
	var seq int64
	var lease *time.Time
	var attempt int
	var delay int64
	d, subs := table.Delivery, table.EventSub
	due := pg.TimestampzExp(pg.COALESCE(d.Lease, pg.NOW()))
	job := pg.CTE("job").AS(pg.SELECT(d.Sub, d.Seq, d.Attempt, due.AS("due")).FROM(d).
		ORDER_BY(due.ASC(), d.Seq.ASC()).LIMIT(1).FOR(pg.UPDATE().SKIP_LOCKED()))
	at := pg.TimestampzColumn("due").From(job)
	claimed := pg.CTE("claimed").AS(d.UPDATE(d.Lease).SET(inflight.Deadline(time.Minute)).FROM(job).
		WHERE(d.Sub.EQ(d.Sub.From(job)).AND(d.Seq.EQ(d.Seq.From(job))).AND(at.LT_EQ(pg.NOW()))).RETURNING(d.Lease))
	stmt := pg.WITH(job, claimed)(pg.SELECT(subs.ID, subs.Agent, subs.Name, subs.URL, subs.Secret, d.Seq.From(job), d.Attempt.From(job),
		pg.SELECT(d.Lease.From(claimed)).FROM(claimed), inflight.Delay(at)).
		FROM(job.INNER_JOIN(subs, subs.ID.EQ(d.Sub.From(job)))))
	err := store.Row(ev.db, stmt).Scan(&s.id, &s.agent, &s.name, &s.url, &s.secret, &seq, &attempt, &lease, &delay)
	if err != nil {
		return nil, 0, err
	}
	if lease == nil {
		return nil, time.Duration(delay) * time.Microsecond, nil
	}
	owned := d.Sub.EQ(pg.String(s.id)).AND(d.Seq.EQ(pg.Int64(seq))).AND(d.Lease.EQ(pg.TimestampzT(*lease)))
	return func() error {
		if err := ev.hub.Sync(context.Background()); err != nil {
			return err
		}
		cursor := seq - 1
		page, err := ev.hub.Inbox(s.agent, &cursor, 1)
		if err != nil && !hub.IsCode(err, "not_found") {
			return err
		}
		if len(page.Items) == 0 || page.Items[0].Seq != seq {
			return sql.ErrNoRows
		}
		occ := Occurrence(page.Items[0])
		status, _ := ev.post(context.Background(), s, occ["eventId"].(string), occ)
		ok := status >= http.StatusOK && status < http.StatusMultipleChoices
		if !ok && status != http.StatusGone && status != http.StatusRequestEntityTooLarge && attempt < 4 {
			_, err = d.UPDATE(d.Attempt, d.Lease).SET(d.Attempt.ADD(pg.Int(1)), inflight.Deadline(ev.opts.Backoff(attempt))).WHERE(owned).Exec(ev.db)
			return err
		}
		return ev.hub.RecordWake(s.agent, "mcp_events", ok, "HTTP "+strconv.Itoa(status), func(tx *sql.Tx) error {
			res, err := d.DELETE().WHERE(owned).Exec(tx)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return sql.ErrNoRows
			}
			if status == http.StatusGone {
				_, err = subs.DELETE().WHERE(subs.ID.EQ(pg.String(s.id))).Exec(tx)
			}
			return err
		})
	}, 0, nil
}

func (ev *Events) post(ctx context.Context, s sub, webhookID string, payload any) (int, []byte) {
	body, _ := json.Marshal(payload)
	if len(body) > maxBody {
		return http.StatusRequestEntityTooLarge, nil
	}

	status, resp := -1, []byte(nil)
	headers, err := webhooks.Sign(s.secret, webhookID, body, time.Now())
	if err == nil {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
		req.Header = headers
		req.Header.Set("content-type", "application/json")
		req.Header.Set("x-mcp-subscription-id", s.id)
		if res, err := ev.client.Do(req); err == nil {
			resp, _ = io.ReadAll(io.LimitReader(res.Body, 64*1024))
			_ = res.Body.Close()
			status = res.StatusCode
		}
	}
	return status, resp
}

// Cleanup removes expired webhook secrets and cascades to their queued deliveries.
func (ev *Events) Cleanup(ctx context.Context) error {
	tx, err := store.Begin(ctx, ev.db)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	sub := table.EventSub
	if _, err := sub.DELETE().WHERE(sub.ExpiresAt.LT_EQ(pg.TimestampzT(time.Now()))).ExecContext(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}
