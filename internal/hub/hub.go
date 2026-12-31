// Package hub validates commands from the owner and from agents, appends them to the event
// log and keeps the projection current. Everything else reads state through it.
package hub

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/progamesigner/heimdall/internal/db/heimdall/public/table"
	"github.com/progamesigner/heimdall/internal/store"
	"github.com/progamesigner/heimdall/internal/webhooks"
)

// Error is a refused command. Code is one of invalid, not_found, conflict, forbidden, expired.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func fail(code, format string, args ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// IsCode reports whether err is a hub.Error with that code.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

type Hub struct {
	store *store.Store
	// write is held from validation to fold, so commands see every earlier one.
	write sync.Mutex
	// Readers of the current projection can proceed during a commit.
	mu       sync.RWMutex
	state    *state
	revision int64
	changed  chan struct{} // closed and replaced on every change
	next     *syncRound    // not started yet, so whoever asks now may share it
}

type syncRound struct {
	done chan struct{}
	err  error
}

// New replays the log into memory.
func New(ctx context.Context, st *store.Store) (*Hub, error) {
	h := &Hub{store: st, state: newState(), changed: make(chan struct{})}
	if err := h.sync(ctx); err != nil {
		return nil, err
	}
	return h, nil
}

func (h *Hub) DB() *sql.DB { return h.store.DB() }

// Sync reads everything committed before the call. Callers that arrive while one waits share it.
func (h *Hub) Sync(ctx context.Context) error {
	h.mu.Lock()
	r := h.next
	if r == nil {
		r = &syncRound{done: make(chan struct{})}
		h.next = r
		go func() {
			h.write.Lock()
			defer h.write.Unlock()
			h.mu.Lock()
			h.next = nil
			h.mu.Unlock()
			r.err = h.sync(context.Background())
			close(r.done)
		}()
	}
	h.mu.Unlock()
	select {
	case <-r.done:
		return r.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *Hub) sync(ctx context.Context) error {
	tx, err := h.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return h.catchUp(ctx, tx)
}

func (h *Hub) catchUp(ctx context.Context, tx *sql.Tx) error {
	var revision int64
	v := table.SchemaVersion
	query, args := pg.SELECT(v.Revision).FROM(v).Sql()
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&revision); err != nil {
		return err
	}
	var events []Ev
	err := store.Replay(ctx, tx, h.state.seq, func(raw store.Event) error {
		e, err := decode(raw)
		if err != nil {
			return fmt.Errorf("event %d: %w", raw.Seq, err)
		}
		events = append(events, e)
		return nil
	})
	if err != nil {
		return err
	}
	if len(events) == 0 && revision == h.revision {
		return nil
	}
	secrets, err := store.WakeSecrets(ctx, tx)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, e := range events {
		h.state.apply(e)
	}
	for id, a := range h.state.agents {
		a.Wake.fill(secrets[id])
	}
	h.revision = revision
	h.poke()
	return nil
}

// Changed closes when the log or pending authorizations change.
func (h *Hub) Changed() <-chan struct{} {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.changed
}

func (h *Hub) poke() {
	close(h.changed)
	h.changed = make(chan struct{})
}

// commit runs one command: prepare validates against current state and returns the event to
// record, or nil for nothing to do. Agents removed since they authenticated are refused.
func (h *Hub) commit(actor string, prepare func(s *state) (string, *Data, error)) error {
	return h.transact(actor, func(s *state, _ *sql.Tx) (string, *Data, error) { return prepare(s) })
}

func (h *Hub) transact(actor string, prepare func(*state, *sql.Tx) (string, *Data, error)) error {
	h.write.Lock()
	defer h.write.Unlock()
	ctx := context.Background()
	tx, err := store.Begin(ctx, h.DB())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := h.catchUp(ctx, tx); err != nil {
		return err
	}
	s := h.state
	if actor != Owner && !s.live(actor) {
		return noAgent(actor)
	}
	typ, d, err := prepare(s, tx)
	if err != nil {
		return err
	}
	if d == nil {
		return tx.Commit()
	}
	events := []Ev{{Type: typ, D: *d}}
	removed := ""
	if typ == "agent.removed" {
		removed = d.ID
		events = append(events, s.abandoned(removed)...)
		if err := store.Disconnect(tx, removed); err != nil {
			return err
		}
	}
	if d.wakeSecret != nil {
		if err := store.SaveWakeSecret(tx, d.ID, *d.wakeSecret); err != nil {
			return err
		}
	}
	for i, u := range events {
		raw, err := store.AppendTx(ctx, tx, u.Type, actor, u.D)
		if pe, ok := errors.AsType[*pgconn.PgError](err); ok && pe.Code == "22P05" {
			return fail("invalid", "text cannot contain the NUL character (\\u0000)")
		}
		if err != nil {
			return err
		}
		u.Seq, u.At, u.Actor = raw.Seq, raw.At, actor
		events[i] = u
		for _, id := range s.recipients(u) {
			if id == removed || !s.live(id) {
				continue
			}
			if err := enqueue(tx, s.agents[id], u.Seq); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, e := range events {
		s.apply(e)
	}
	h.poke()
	return nil
}

func noAgent(id string) error { return fail("not_found", "no agent %s", id) }

func hash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return "hr_" + base64.RawURLEncoding.EncodeToString(b)
}

func checkText(v, field string, max int, required bool) error {
	if required && strings.TrimSpace(v) == "" {
		return fail("invalid", "%s is required", field)
	}
	if utf8.RuneCountInString(v) > max {
		return fail("invalid", "%s is longer than %d characters", field, max)
	}
	return nil
}

var wakeTypes = []string{"none", "webhook", "claude_routine", "mcp_events", "hc", "command"}

func ValidateWake(w *Wake) (Wake, error) {
	if w == nil {
		return Wake{Type: "none"}, nil
	}
	if !slices.Contains(wakeTypes, w.Type) {
		return Wake{}, fail("invalid", "wake.type must be one of %s", strings.Join(wakeTypes, ", "))
	}
	switch w.Type {
	case "webhook":
		u, err := url.Parse(w.URL)
		if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return Wake{}, fail("invalid", "wake.url must be an http(s) URL with a host")
		}
		if w.Secret != "" {
			if _, err := webhooks.Key(w.Secret); err != nil {
				return Wake{}, fail("invalid", "wake.secret: %s", err)
			}
		}
	case "claude_routine":
		if w.RoutineID == "" || w.Token == "" {
			return Wake{}, fail("invalid", "wake.routineId and wake.token are required")
		}
	case "hc":
		if w.Terminal == "" {
			return Wake{}, fail("invalid", "wake.terminal is required")
		}
	case "command":
		if len(w.Argv) == 0 {
			return Wake{}, fail("invalid", "wake.argv is required")
		}
	}
	return *w, nil
}

// ---- reads ----

func (h *Hub) Seq() int64 {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.state.seq
}

// Authenticate maps an agent token to its active agent.
func (h *Hub) Authenticate(token string) (Agent, bool) {
	digest := hash(token)
	h.mu.RLock()
	defer h.mu.RUnlock()
	a := h.state.agents[h.state.tokens[digest]]
	if a == nil || !a.Active {
		return Agent{}, false
	}
	return *a, true
}

// Agent returns an active agent by ID or handle.
func (h *Hub) Agent(address string) (Agent, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	id, ok := h.state.resolve(address)
	if !ok || id == Owner {
		return Agent{}, noAgent(address)
	}
	return *h.state.agents[id], nil
}

func (h *Hub) Agents() []Agent {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := []Agent{}
	for _, a := range h.state.agents {
		if a.Active {
			out = append(out, *a)
		}
	}
	slices.SortFunc(out, func(a, b Agent) int { return a.JoinedAt.Compare(b.JoinedAt) })
	return out
}

func (h *Hub) WhileLive(id string, fn func(*sql.Tx) error) error {
	return h.transact(id, func(_ *state, tx *sql.Tx) (string, *Data, error) { return "", nil, fn(tx) })
}

func enqueue(tx *sql.Tx, a *Agent, seq int64) error {
	if a.Wake.Type != "none" && a.Wake.Type != "mcp_events" {
		w := table.Wake
		queued := pg.CASE().WHEN(w.Lease.IS_NULL()).THEN(w.Queued).ELSE(w.EXCLUDED.Queued)
		if _, err := w.INSERT(w.Agent, w.Seq).VALUES(a.ID, seq).ON_CONFLICT(w.Agent).
			DO_UPDATE(pg.SET(w.Seq.SET(w.EXCLUDED.Seq), w.Attempt.SET(pg.Int(0)), w.Queued.SET(pg.TimestampzExp(queued)))).Exec(tx); err != nil {
			return err
		}
	}
	d, sub := table.Delivery, table.EventSub
	_, err := d.INSERT(d.Sub, d.Seq).QUERY(pg.SELECT(sub.ID, pg.Int64(seq)).FROM(sub).
		WHERE(sub.Agent.EQ(pg.String(a.ID)).AND(sub.Name.EQ(pg.String("inbox.message"))).AND(sub.ExpiresAt.GT(pg.TimestampzT(time.Now()))))).Exec(tx)
	return err
}

// read runs fn on a consistent view, for an actor that is still active.
func (h *Hub) read(actor string, fn func(s *state) error) error {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if actor != Owner && !h.state.live(actor) {
		return noAgent(actor)
	}
	return fn(h.state)
}

// Inbox reads an agent's items after a cursor, or its unacknowledged ones without a cursor.
func (h *Hub) Inbox(actor string, after *int64, limit int) (page Page, err error) {
	err = h.read(actor, func(s *state) error {
		page = s.page(actor, after, max(1, limit))
		return nil
	})
	return page, err
}

// Newest returns the latest unacknowledged item, if any, and how many there are.
func (h *Hub) Newest(actor string) (item Item, unacked int, err error) {
	err = h.read(actor, func(s *state) error {
		if unacked = s.unacked(actor); unacked > 0 {
			entries := s.inboxes[actor].entries
			i := len(entries) - 1
			for entries[i].acked {
				i--
			}
			item = s.item(&entries[i], actor)
		}
		return nil
	})
	return item, unacked, err
}

// Peer is another participant as an agent may know it.
type Peer struct {
	ID           string   `json:"id"`
	Handle       string   `json:"handle"`
	Name         string   `json:"name"`
	Description  string   `json:"description,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	CanAssign    bool     `json:"canAssign"`
}

// Peers lists who an agent may start a conversation with; it reveals nobody else.
func (h *Hub) Peers(actor string) (peers []Peer, err error) {
	err = h.read(actor, func(s *state) error {
		peers = []Peer{{ID: Owner, Handle: "@" + Owner, Name: "Owner", Description: "The person you work for."}}
		for id, level := range s.agents[actor].Contacts {
			if a := s.agents[id]; a != nil && a.Active {
				peers = append(peers, Peer{ID: a.ID, Handle: "@" + a.Handle, Name: a.Name, Description: a.Description, Capabilities: a.Capabilities, CanAssign: level == CanAssign})
			}
		}
		slices.SortFunc(peers[1:], func(a, b Peer) int { return strings.Compare(a.Handle, b.Handle) })
		return nil
	})
	return peers, err
}

// Assignment returns work the actor gave or was given; an ID alone grants nothing.
func (h *Hub) Assignment(actor, id string) (out Assignment, err error) {
	err = h.read(actor, func(s *state) error {
		a, err := s.assignmentFor(actor, id)
		if err == nil {
			out = *a
		}
		return err
	})
	return out, err
}

func (s *state) assignmentFor(actor, id string) (*Assignment, error) {
	a := s.assignments[id]
	if !a.readableBy(actor) {
		return nil, fail("not_found", "no assignment %s for you", id)
	}
	return a, nil
}

func oldest(a, b Assignment) int { return a.CreatedAt.Compare(b.CreatedAt) }

// abandoned returns the events that end what only a removed agent could finish: they fail the work
// it was doing and dismiss the questions it asked the owner.
func (s *state) abandoned(id string) []Ev {
	var work []Assignment
	for _, a := range s.open[id] {
		if a.To == id {
			work = append(work, *a)
		}
	}
	slices.SortFunc(work, oldest)
	note := "the agent doing this work was removed"
	var out []Ev
	for _, a := range work {
		out = append(out, Ev{Type: "assignment.updated", D: Data{ID: a.ID, Status: "failed", Note: &note}})
	}
	var asked []Need
	for _, n := range s.needs {
		if n.Kind == "question" && n.From == id {
			asked = append(asked, n)
		}
	}
	slices.SortFunc(asked, inOrder)
	for _, n := range asked {
		out = append(out, Ev{Type: "message.dismissed", D: Data{ID: n.ID}})
	}
	return out
}

// Open returns an agent's unfinished work, oldest first: given to it, and given by it.
func (h *Hub) Open(actor string) (mine, delegated []Assignment, unacked int, err error) {
	err = h.read(actor, func(s *state) error {
		for _, a := range s.open[actor] {
			if a.To == actor {
				mine = append(mine, *a)
			} else {
				delegated = append(delegated, *a)
			}
		}
		slices.SortFunc(mine, oldest)
		slices.SortFunc(delegated, oldest)
		unacked = s.unacked(actor)
		return nil
	})
	return mine, delegated, unacked, err
}

// Snapshot is the hub's part of the owner's view.
type Snapshot struct {
	Seq         int64             `json:"seq"`
	AgentNames  map[string]string `json:"agentNames"` // includes removed agents, for old records
	NeedsYou    []Need            `json:"needsYou"`
	Assignments []Assignment      `json:"assignments"`
	Messages    []Message         `json:"messages"`
	Approvals   []Approval        `json:"approvals"`
	Unacked     map[string]int    `json:"-"`
}

func (h *Hub) Snapshot(now time.Time) Snapshot {
	h.mu.RLock()
	defer h.mu.RUnlock()
	s := h.state
	names, unacked := make(map[string]string, len(s.agents)), make(map[string]int, len(s.inboxes))
	for id, a := range s.agents {
		names[id] = a.Name
	}
	for id, box := range s.inboxes {
		unacked[id] = box.unacked
	}
	older := slices.DeleteFunc(slices.Clone(s.ownerMessages), func(m *Message) bool { return slices.Contains(s.recentMessages, m) })
	return Snapshot{Seq: s.seq, AgentNames: names, NeedsYou: s.needsYou(now), Unacked: unacked,
		Assignments: s.recentAssignments.newestFirst(), Messages: append(s.recentMessages.newestFirst(), older.newestFirst()...), Approvals: s.recentApprovals.newestFirst()}
}

// ---- agents, managed by the owner ----

// AgentInput creates or, with every field optional, changes an agent. Contacts maps another
// agent's ID or handle to "message", "assign" or "" (none), and changes only those named.
type AgentInput struct {
	Name         *string           `json:"name"`
	Handle       *string           `json:"handle"`
	Kind         string            `json:"kind"`
	Description  *string           `json:"description"`
	Capabilities *[]string         `json:"capabilities"`
	Contacts     map[string]string `json:"contacts"`
	Wake         *Wake             `json:"wake"`
}

var handlePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

func (in AgentInput) data(s *state, id string) (*Data, error) {
	d := &Data{ID: id, Description: in.Description, Capabilities: in.Capabilities}
	if in.Name != nil {
		if err := checkText(*in.Name, "name", 60, true); err != nil {
			return nil, err
		}
		d.Name = *in.Name
	}
	if in.Handle != nil {
		d.Handle = strings.TrimPrefix(strings.ToLower(*in.Handle), "@")
		if !handlePattern.MatchString(d.Handle) || d.Handle == Owner || d.Handle == "all" {
			return nil, fail("invalid", "handle must be 1 to 32 of a-z, 0-9, _ and -, and not owner or all")
		}
		if holder := s.handles[d.Handle]; holder != "" && holder != id {
			return nil, fail("conflict", "@%s is taken", d.Handle)
		}
	}
	if in.Description != nil {
		if err := checkText(*in.Description, "description", 1000, false); err != nil {
			return nil, err
		}
	}
	if in.Capabilities != nil {
		if len(*in.Capabilities) > 20 {
			return nil, fail("invalid", "capabilities has at most 20 entries")
		}
		for _, c := range *in.Capabilities {
			if err := checkText(c, "capability", 100, true); err != nil {
				return nil, err
			}
		}
	}
	for address, level := range in.Contacts {
		other, ok := s.resolve(address)
		if !ok || other == id || other == Owner {
			return nil, fail("not_found", "no other agent %s", address)
		}
		if level != "" && level != CanMessage && level != CanAssign {
			return nil, fail("invalid", "contact level must be message, assign or empty")
		}
		if d.Contacts == nil {
			d.Contacts = map[string]string{}
		}
		d.Contacts[other] = level
	}
	if in.Wake != nil {
		w, err := ValidateWake(in.Wake)
		if err != nil {
			return nil, err
		}
		d.Wake, d.wakeSecret = w.split()
	}
	return d, nil
}

// AddAgent returns the agent and its token, which is shown only this once.
func (h *Hub) AddAgent(in AgentInput) (Agent, string, error) {
	token, id := newToken(), uuid.NewString()
	err := h.commit(Owner, func(s *state) (string, *Data, error) { return in.add(s, id, token) })
	if err != nil {
		return Agent{}, "", err
	}
	a, err := h.Agent(id)
	return a, token, err
}

// Grant commits a new identity and its authorization together.
func (h *Hub) Grant(address, name string, fn func(*sql.Tx, string) error) error {
	return h.transact(Owner, func(s *state, tx *sql.Tx) (string, *Data, error) {
		if address != "" {
			id, ok := s.resolve(address)
			if !ok || id == Owner {
				return "", nil, noAgent(address)
			}
			return "", nil, fn(tx, id)
		}
		id := uuid.NewString()
		typ, d, err := (AgentInput{Name: &name, Kind: "oauth"}).add(s, id, newToken())
		if err != nil {
			return "", nil, err
		}
		return typ, d, fn(tx, id)
	})
}

func (in AgentInput) add(s *state, id, token string) (string, *Data, error) {
	if in.Name == nil {
		return "", nil, fail("invalid", "name is required")
	}
	if in.Wake == nil {
		in.Wake = &Wake{Type: "none"}
	}
	if in.Kind == "" {
		in.Kind = "generic"
	}
	if err := checkText(in.Kind, "kind", 40, true); err != nil {
		return "", nil, err
	}
	d, err := in.data(s, id)
	if err != nil {
		return "", nil, err
	}
	d.Kind, d.TokenHash = in.Kind, hash(token)
	if d.Handle == "" {
		d.Handle = s.freeHandle(d.Name)
	}
	return "agent.added", d, nil
}

// changeAgent records one owner change to the agent at an address and returns the result.
func (h *Hub) changeAgent(address, typ string, prepare func(s *state, id string) (*Data, error)) (Agent, error) {
	var id string
	err := h.commit(Owner, func(s *state) (string, *Data, error) {
		var ok bool
		if id, ok = s.resolve(address); !ok || id == Owner {
			return "", nil, noAgent(address)
		}
		d, err := prepare(s, id)
		return typ, d, err
	})
	if err != nil || typ == "agent.removed" {
		return Agent{}, err
	}
	return h.Agent(id)
}

func (h *Hub) UpdateAgent(address string, in AgentInput) (Agent, error) {
	return h.changeAgent(address, "agent.updated", in.data)
}

func (h *Hub) RotateToken(address string) (string, error) {
	token := newToken()
	_, err := h.changeAgent(address, "agent.updated", func(_ *state, id string) (*Data, error) {
		return &Data{ID: id, TokenHash: hash(token)}, nil
	})
	return token, err
}

// RemoveAgent ends an agent with its connections and callbacks, fails the work it had not
// finished and dismisses its open questions to the owner. Its history stays under its ID.
func (h *Hub) RemoveAgent(address string) error {
	_, err := h.changeAgent(address, "agent.removed", func(_ *state, id string) (*Data, error) { return &Data{ID: id}, nil })
	return err
}

// ---- messages and assignments ----

// Receipt names what a write created. Replayed means an earlier try with the same key did.
type Receipt struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Replayed bool   `json:"replayed"`
}

// create records d once per actor and idempotency key. A retry returns the first ID without
// validating again, because the first write may have changed what is valid.
func (h *Hub) create(actor, prefix string, prepare func(s *state) (string, *Data, error), validate func(s *state, d *Data) error) (Receipt, error) {
	var out Receipt
	err := h.commit(actor, func(s *state) (string, *Data, error) {
		typ, d, err := prepare(s)
		if err != nil {
			return "", nil, err
		}
		out.Type = d.Kind
		if d.Idem != "" {
			if first, ok := s.keyed[actor+"\x00"+d.Idem]; ok {
				if !sameWrite(first, typ, *d) {
					return "", nil, fail("conflict", "idempotencyKey %q was used for different content", d.Idem)
				}
				out.ID, out.Replayed = first.D.ID, true
				return "", nil, nil
			}
		}
		if err := validate(s, d); err != nil {
			return "", nil, err
		}
		d.ID = s.nextID(prefix)
		out.ID = d.ID
		return typ, d, nil
	})
	if err != nil {
		return Receipt{}, err
	}
	return out, nil
}

func sameWrite(first Ev, typ string, d Data) bool {
	f := first.D
	f.ID, f.ExpiresAt, d.ExpiresAt = "", nil, nil
	f.To, d.To = nil, nil // Addressed has what the sender wrote; what a handle means can change
	return first.Type == typ && reflect.DeepEqual(f, d)
}

type SendInput struct {
	To             []string `json:"to"`
	Type           string   `json:"type"`
	Title          string   `json:"title"`
	Content        string   `json:"content"`
	Options        []string `json:"options"`
	URL            string   `json:"url"`
	AssignmentID   string   `json:"assignmentId"`
	IdempotencyKey string   `json:"idempotencyKey"`
}

// Send delivers a message, question, notice or assignment to every recipient, or to none.
func (h *Hub) Send(actor string, in SendInput) (Receipt, error) {
	if in.Type == "" {
		in.Type = "message"
	}
	assign := in.Type == "assignment"
	prefix, typ := "M", "message.sent"
	if assign {
		prefix, typ = "T", "assignment.created"
	}
	return h.create(actor, prefix, func(s *state) (string, *Data, error) {
		if len(in.To) == 0 || len(in.To) > 20 {
			return "", nil, fail("invalid", "to needs 1 to 20 recipients")
		}
		d := &Data{Kind: in.Type, Title: in.Title, Content: in.Content, URL: in.URL, AssignmentID: in.AssignmentID, Idem: in.IdempotencyKey}
		if len(in.Options) > 0 {
			d.Options = in.Options
		}
		if d.Idem != "" {
			for _, address := range in.To {
				d.Addressed = append(d.Addressed, strings.TrimPrefix(strings.ToLower(address), "@"))
			}
			slices.Sort(d.Addressed)
			d.Addressed = slices.Compact(d.Addressed)
		}
		return typ, d, nil
	}, func(s *state, d *Data) error {
		var about *Assignment
		if d.AssignmentID != "" {
			var err error
			if about, err = s.assignmentFor(actor, d.AssignmentID); err != nil {
				return err
			}
		}
		// In the order written, so which recipient is refused first says nothing about the others.
		for _, address := range in.To {
			id, ok := s.resolve(address)
			if !ok {
				return unreachable(address)
			}
			if err := s.mayReach(actor, id, address, assign, about); err != nil {
				return err
			}
			d.To = append(d.To, id)
		}
		slices.Sort(d.To)
		d.To = slices.Compact(d.To)
		return checkSend(actor, d)
	})
}

// unreachable is the same for unknown and forbidden recipients, so agents can't probe for others.
func unreachable(address string) error {
	return fail("not_found", "%s is not an agent you can reach; call agents to see who is", address)
}

// mayReach is the whole policy for starting a conversation or handing over work.
func (s *state) mayReach(from, to, address string, assign bool, about *Assignment) error {
	switch {
	case from == to:
		return fail("invalid", "you cannot send to yourself")
	case to == Owner && assign:
		return fail("forbidden", "the owner takes questions and notices, not assignments")
	case to == Owner, from == Owner:
		return nil
	}
	level := s.agents[from].Contacts[to]
	if assign && level == CanMessage {
		return fail("forbidden", "you may message %s but not assign work", address)
	}
	if level != "" || (!assign && about.readableBy(from) && about.readableBy(to)) {
		return nil
	}
	return unreachable(address)
}

func checkSend(actor string, d *Data) error {
	switch d.Kind {
	case "message", "question", "notice":
	case "assignment":
		if len(d.To) != 1 {
			return fail("invalid", "an assignment has one recipient; send one per agent")
		}
		if d.AssignmentID != "" {
			return fail("invalid", "a new assignment cannot refer to another one")
		}
		if actor != Owner && d.Idem == "" {
			return fail("invalid", "an assignment needs an idempotencyKey, so a retry cannot duplicate the work")
		}
	default:
		return fail("invalid", "type must be message, question, notice or assignment")
	}
	titled := d.Kind == "assignment" || d.Kind == "notice"
	if err := checkText(d.Title, "title", 200, titled); err != nil {
		return err
	}
	if err := checkText(d.Content, "content", 20000, !titled); err != nil {
		return err
	}
	if d.URL != "" && !strings.HasPrefix(d.URL, "https://") && !strings.HasPrefix(d.URL, "http://") {
		return fail("invalid", "url must be http(s)")
	}
	if d.Options != nil {
		if d.Kind != "question" || len(d.Options) < 2 || len(d.Options) > 8 {
			return fail("invalid", "options go with a question and need 2 to 8 entries")
		}
		for _, o := range d.Options {
			if err := checkText(o, "option", 200, true); err != nil {
				return err
			}
		}
	}
	return nil
}

type ReplyInput struct {
	MessageID      string `json:"messageId"`
	Content        string `json:"content"`
	IdempotencyKey string `json:"idempotencyKey"`
}

// Reply answers a message its actor received. It goes only to that message's sender.
func (h *Hub) Reply(actor string, in ReplyInput) (Receipt, error) {
	var original *Message
	return h.create(actor, "M", func(s *state) (string, *Data, error) {
		original = s.messages[in.MessageID]
		if original == nil || !slices.Contains(original.To, actor) {
			return "", nil, fail("not_found", "no message %s for you to reply to", in.MessageID)
		}
		return "message.sent", &Data{Kind: "reply", To: []string{original.From}, Content: in.Content, ReplyTo: original.ID,
			AssignmentID: original.AssignmentID, Idem: in.IdempotencyKey}, nil
	}, func(s *state, d *Data) error {
		switch {
		case original.Type == "notice":
			return fail("invalid", "a notice takes no reply")
		case original.From != Owner && !s.live(original.From):
			return fail("not_found", "the sender of %s was removed", original.ID)
		case original.Type == "question" && slices.Contains(original.RepliedBy, actor):
			return fail("conflict", "you already answered %s", original.ID)
		case len(original.Options) > 0 && !slices.Contains(original.Options, in.Content):
			return fail("invalid", "answer must be one of: %s", strings.Join(original.Options, " | "))
		}
		return checkText(in.Content, "content", 20000, true)
	})
}

// Dismiss clears a notice from what needs the owner.
func (h *Hub) Dismiss(id string) error {
	return h.commit(Owner, func(s *state) (string, *Data, error) {
		m := s.messages[id]
		if m == nil || !slices.Contains(m.To, Owner) {
			return "", nil, fail("not_found", "no message %s", id)
		}
		if n, ok := s.needs[id]; ok && n.Kind == "question" {
			return "", nil, fail("conflict", "%s is a question; reply to it", id)
		}
		if m.Dismissed {
			return "", nil, nil
		}
		return "message.dismissed", &Data{ID: id}, nil
	})
}

// Ack marks inbox items received and returns how many were new.
func (h *Hub) Ack(actor string, seqs []int64) (int, error) {
	d := &Data{}
	err := h.commit(actor, func(s *state) (string, *Data, error) {
		box := s.inboxes[actor]
		for _, seq := range slices.Compact(slices.Sorted(slices.Values(seqs))) {
			if box != nil && box.pending(seq) {
				d.Seqs = append(d.Seqs, seq)
			}
		}
		if len(d.Seqs) == 0 {
			return "", nil, nil
		}
		return "inbox.acked", d, nil
	})
	if err != nil {
		return 0, err
	}
	return len(d.Seqs), nil
}

type AssignmentUpdate struct {
	AssignmentID string `json:"assignmentId"`
	Status       string `json:"status"`
	Note         string `json:"note"`
	Result       string `json:"result"`
}

// UpdateAssignment applies what the actor's role allows: the assignee reports, the agent that
// gave the work asks to cancel it, and the owner reopens, accepts or cancels anything.
func (h *Hub) UpdateAssignment(actor string, in AssignmentUpdate) (Assignment, error) {
	err := h.commit(actor, func(s *state) (string, *Data, error) {
		a, err := s.assignmentFor(actor, in.AssignmentID)
		if err != nil {
			return "", nil, err
		}
		if err := errors.Join(checkText(in.Note, "note", 2000, false), checkText(in.Result, "result", 50000, false)); err != nil {
			return "", nil, err
		}
		d := &Data{ID: a.ID, Status: in.Status}
		if in.Note != "" {
			d.Note = &in.Note
		}
		if in.Result != "" {
			d.Result = &in.Result
		}
		closed := Final(a.Status)
		switch actor {
		case Owner:
			switch in.Status {
			case "queued":
				if !closed {
					return "", nil, fail("conflict", "assignment %s is still open", a.ID)
				}
				if !s.live(a.To) {
					return "", nil, fail("conflict", "the agent that did %s was removed; assign the work to another", a.ID)
				}
				closed = false
			case "completed":
			case "cancelled":
				closed = closed && a.Status != "failed"
			default:
				return "", nil, fail("invalid", "the owner sets queued (reopen), completed (accept) or cancelled")
			}
		case a.To:
			switch in.Status {
			case "received", "running", "completed", "cancelled":
			case "waiting", "failed":
				if d.Note == nil {
					return "", nil, fail("invalid", "%s needs a note that says why", in.Status)
				}
			default:
				return "", nil, fail("invalid", "status must be received, running, waiting, completed, failed or cancelled")
			}
			if !closed && a.Status == d.Status && reflect.DeepEqual(a.Note, d.Note) && (d.Result == nil || reflect.DeepEqual(a.Result, d.Result)) {
				return "", nil, nil
			}
		default:
			if in.Status != "cancelled" || d.Result != nil {
				return "", nil, fail("forbidden", "you gave this work; you can only ask to cancel it, with an optional note")
			}
			if !closed && a.CancelRequested {
				return "", nil, nil
			}
		}
		if closed {
			return "", nil, fail("conflict", "assignment %s is already %s", a.ID, a.Status)
		}
		if actor != Owner && actor == a.From {
			d.Status = ""
			return "assignment.cancel_requested", d, nil
		}
		return "assignment.updated", d, nil
	})
	if err != nil {
		return Assignment{}, err
	}
	return h.Assignment(actor, in.AssignmentID)
}

// ---- approvals ----

type ApprovalInput struct {
	Action         string `json:"action"`
	Detail         string `json:"detail"`
	AssignmentID   string `json:"assignmentId"`
	TTLMinutes     int    `json:"ttlMinutes"`
	IdempotencyKey string `json:"idempotencyKey"`
}

// RequestApproval records a request for the owner. The decision is a record of consent; nothing
// here can stop an agent from acting elsewhere.
func (h *Hub) RequestApproval(actor string, in ApprovalInput) (Approval, error) {
	r, err := h.create(actor, "A", func(*state) (string, *Data, error) {
		return "approval.requested", &Data{Action: in.Action, Detail: in.Detail, AssignmentID: in.AssignmentID, Idem: in.IdempotencyKey}, nil
	}, func(s *state, d *Data) error {
		if d.AssignmentID != "" {
			if _, err := s.assignmentFor(actor, d.AssignmentID); err != nil {
				return err
			}
		}
		ttl := in.TTLMinutes
		if ttl == 0 {
			ttl = 24 * 60
		}
		expires := time.Now().UTC().Add(time.Duration(min(max(ttl, 5), 7*24*60)) * time.Minute).Truncate(time.Millisecond)
		d.ExpiresAt = &expires
		return errors.Join(checkText(d.Action, "action", 300, true), checkText(d.Detail, "detail", 4000, false))
	})
	if err != nil {
		return Approval{}, err
	}
	return h.approval(r.ID), nil
}

func (h *Hub) approval(id string) Approval {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return *h.state.approvals[id]
}

func (h *Hub) DecideApproval(id, decision string, now func() time.Time) (Approval, error) {
	err := h.commit(Owner, func(s *state) (string, *Data, error) {
		p := s.approvals[id]
		switch {
		case p == nil:
			return "", nil, fail("not_found", "no approval %s", id)
		case p.Decision != "":
			return "", nil, fail("conflict", "approval %s was already decided", id)
		case !p.ExpiresAt.After(now()):
			return "", nil, fail("expired", "approval %s expired", id)
		case decision != "approve" && decision != "deny":
			return "", nil, fail("invalid", "decision must be approve or deny")
		}
		return "approval.decided", &Data{ID: id, Decision: decision}, nil
	})
	if err != nil {
		return Approval{}, err
	}
	return h.approval(id), nil
}

// RecordWake logs a wake attempt so the owner can see whether agents are reachable.
func (h *Hub) RecordWake(id, adapter string, ok bool, detail string, finish func(*sql.Tx) error) error {
	if len(detail) > 300 {
		detail = strings.ToValidUTF8(detail[:300], "")
	}
	return h.transact(Owner, func(s *state, tx *sql.Tx) (string, *Data, error) {
		if !s.live(id) {
			return "", nil, nil
		}
		if finish != nil {
			if err := finish(tx); errors.Is(err, sql.ErrNoRows) {
				return "", nil, nil
			} else if err != nil {
				return "", nil, err
			}
		}
		return "wake.attempted", &Data{Agent: id, Adapter: adapter, OK: ok, Detail: detail}, nil
	})
}
