package hub

import (
	"cmp"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/progamesigner/heimdall/internal/store"
)

// Owner is the reserved ID and handle of the person every agent may reach.
const Owner = "owner"

// Contact levels: what one agent may start with another. Assign includes message.
const (
	CanMessage = "message"
	CanAssign  = "assign"
)

func Final(status string) bool {
	return status == "completed" || status == "failed" || status == "cancelled"
}

// Wake says how to nudge an agent that cannot listen on its own.
type Wake struct {
	Type      string   `json:"type"`
	URL       string   `json:"url,omitempty"`
	Bearer    string   `json:"bearer,omitempty"`
	Secret    string   `json:"secret,omitempty"`
	RoutineID string   `json:"routineId,omitempty"`
	Token     string   `json:"token,omitempty"`
	Terminal  string   `json:"terminal,omitempty"`
	Argv      []string `json:"argv,omitempty"`
}

// split returns the wake config without credentials and the credentials on their own.
func (w Wake) split() (*Wake, *store.WakeSecret) {
	ws := &store.WakeSecret{Bearer: w.Bearer, Secret: w.Secret, Token: w.Token}
	w.fill(store.WakeSecret{})
	return &w, ws
}

func (w *Wake) fill(ws store.WakeSecret) {
	w.Bearer, w.Secret, w.Token = ws.Bearer, ws.Secret, ws.Token
}

type WakeResult struct {
	At     time.Time `json:"at"`
	OK     bool      `json:"ok"`
	Detail string    `json:"detail"`
}

// Agent is a participant. Its ID never changes or returns; its handle is unique while it is active.
type Agent struct {
	ID           string            `json:"id"`
	Handle       string            `json:"handle"`
	Name         string            `json:"name"`
	Kind         string            `json:"kind"`
	Description  string            `json:"description,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	Contacts     map[string]string `json:"contacts,omitempty"` // agent ID -> CanMessage or CanAssign
	Wake         Wake              `json:"wake"`
	TokenHash    string            `json:"-"`
	Active       bool              `json:"active"`
	JoinedAt     time.Time         `json:"joinedAt"`
	LastSeenAt   *time.Time        `json:"lastSeenAt,omitempty"`
	LastWake     *WakeResult       `json:"lastWake,omitempty"`
	at           string            // "@" + Handle, built once because every inbox item shows it
}

// Message is one communication: a message, question, notice or reply.
type Message struct {
	ID           string    `json:"id"`
	From         string    `json:"from"`
	To           []string  `json:"to"`
	Type         string    `json:"type"`
	Title        string    `json:"title,omitempty"`
	Content      string    `json:"content"`
	Options      []string  `json:"options,omitempty"`
	URL          string    `json:"url,omitempty"`
	ReplyTo      string    `json:"replyTo,omitempty"`
	AssignmentID string    `json:"assignmentId,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
	RepliedBy    []string  `json:"repliedBy,omitempty"`
	Dismissed    bool      `json:"dismissed,omitempty"`
}

// Assignment is work one participant gave another. CancelRequested asks the assignee to stop;
// only the status says whether it did.
type Assignment struct {
	ID              string    `json:"id"`
	From            string    `json:"from"`
	To              string    `json:"to"`
	Title           string    `json:"title"`
	Description     string    `json:"description"`
	Status          string    `json:"status"`
	CancelRequested bool      `json:"cancelRequested,omitempty"`
	Note            *string   `json:"note,omitempty"`
	Result          *string   `json:"result,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

func (a *Assignment) readableBy(actor string) bool {
	return a != nil && (actor == Owner || actor == a.To || actor == a.From)
}

type Approval struct {
	ID           string     `json:"id"`
	From         string     `json:"from"`
	AssignmentID string     `json:"assignmentId,omitempty"`
	Action       string     `json:"action"`
	Detail       string     `json:"detail"`
	RequestedAt  time.Time  `json:"requestedAt"`
	ExpiresAt    time.Time  `json:"expiresAt"`
	Decision     string     `json:"decision,omitempty"`
	DecidedAt    *time.Time `json:"decidedAt,omitempty"`
}

// Data is the payload of every event type; each type sets the fields it needs.
type Data struct {
	ID           string            `json:"id,omitempty"`
	Handle       string            `json:"handle,omitempty"`
	Name         string            `json:"name,omitempty"`
	Kind         string            `json:"kind,omitempty"`
	Description  *string           `json:"description,omitempty"`
	Capabilities *[]string         `json:"capabilities,omitempty"`
	Contacts     map[string]string `json:"contacts,omitempty"`
	Wake         *Wake             `json:"wake,omitempty"`
	TokenHash    string            `json:"tokenHash,omitempty"`
	To           []string          `json:"to,omitempty"`
	Addressed    []string          `json:"addressed,omitempty"` // To as the sender wrote it, with a key
	Title        string            `json:"title,omitempty"`
	Content      string            `json:"content,omitempty"`
	Options      []string          `json:"options,omitempty"`
	URL          string            `json:"url,omitempty"`
	ReplyTo      string            `json:"replyTo,omitempty"`
	AssignmentID string            `json:"assignmentId,omitempty"`
	Status       string            `json:"status,omitempty"`
	Note         *string           `json:"note,omitempty"`
	Result       *string           `json:"result,omitempty"`
	Action       string            `json:"action,omitempty"`
	Detail       string            `json:"detail,omitempty"`
	ExpiresAt    *time.Time        `json:"expiresAt,omitempty"`
	Decision     string            `json:"decision,omitempty"`
	Seqs         []int64           `json:"seqs,omitempty"`
	Agent        string            `json:"agent,omitempty"`
	Adapter      string            `json:"adapter,omitempty"`
	OK           bool              `json:"ok,omitempty"`
	Idem         string            `json:"idem,omitempty"`
	// wakeSecret rides with an agent event to the side table; json never sees it.
	wakeSecret *store.WakeSecret
}

// Ev is a decoded event.
type Ev struct {
	Seq   int64
	At    time.Time
	Type  string
	Actor string
	D     Data
}

func decode(e store.Event) (Ev, error) {
	var d Data
	err := json.Unmarshal(e.Data, &d)
	return Ev{Seq: e.Seq, At: e.At, Type: e.Type, Actor: e.Actor, D: d}, err
}

// state is the projection of the log. Hub guards it with its locks.
type state struct {
	seq         int64
	agents      map[string]*Agent
	handles     map[string]string // handle -> active agent ID
	tokens      map[string]string // token hash -> agent ID
	messages    map[string]*Message
	assignments map[string]*Assignment
	approvals   map[string]*Approval
	open        map[string]map[string]*Assignment // agent ID -> unfinished work it gave or was given
	inboxes     map[string]*inbox
	needs       map[string]Need
	keyed       map[string]Ev // actor + "\x00" + idempotency key -> the write that used it
	counters    map[string]int

	recentMessages    recent[Message]
	ownerMessages     recent[Message] // from or to the owner, so agents' talk cannot push them out
	recentAssignments recent[Assignment]
	recentApprovals   recent[Approval]
}

func newState() *state {
	return &state{
		agents: map[string]*Agent{}, handles: map[string]string{}, tokens: map[string]string{},
		messages: map[string]*Message{}, assignments: map[string]*Assignment{}, approvals: map[string]*Approval{},
		open: map[string]map[string]*Assignment{}, inboxes: map[string]*inbox{}, needs: map[string]Need{},
		keyed: map[string]Ev{}, counters: map[string]int{},
	}
}

func (s *state) nextID(prefix string) string {
	return prefix + "-" + strconv.Itoa(s.counters[prefix]+1)
}

func (s *state) bump(id string) {
	if prefix, n, ok := strings.Cut(id, "-"); ok {
		if v, err := strconv.Atoi(n); err == nil && v > s.counters[prefix] {
			s.counters[prefix] = v
		}
	}
}

func (s *state) live(id string) bool {
	a := s.agents[id]
	return a != nil && a.Active
}

var notHandle = regexp.MustCompile(`[^a-z0-9]+`)

// freeHandle derives an unused handle from a display name.
func (s *state) freeHandle(name string) string {
	base := strings.Trim(notHandle.ReplaceAllString(strings.ToLower(name), "-"), "-")
	base = strings.TrimRight(base[:min(len(base), 28)], "-")
	if base == "" {
		base = "agent"
	}
	for n, handle := 2, base; ; n++ {
		if handle != Owner && handle != "all" && s.handles[handle] == "" {
			return handle
		}
		handle = base + "-" + strconv.Itoa(n)
	}
}

// resolve maps "@handle", a bare handle or an ID to the ID of the owner or an active agent.
func (s *state) resolve(address string) (string, bool) {
	handle, at := strings.CutPrefix(strings.ToLower(address), "@")
	if handle == Owner {
		return Owner, true
	}
	if !at && s.live(address) {
		return address, true
	}
	id, ok := s.handles[handle]
	return id, ok
}

func (s *state) handleOf(id string) string {
	if a := s.agents[id]; a != nil {
		return a.at
	}
	return "@" + id
}

func (s *state) recipients(e Ev) []string {
	d := e.D
	switch e.Type {
	case "message.sent", "assignment.created":
		return d.To
	case "assignment.updated":
		// Starting without a word is visible in assignment_get and does not wake anyone.
		if a := s.assignments[d.ID]; a != nil && (d.Note != nil || d.Status == "waiting" || Final(d.Status) || e.Actor == Owner) {
			return slices.DeleteFunc([]string{a.From, a.To}, func(id string) bool { return id == e.Actor })
		}
	case "assignment.cancel_requested":
		if a := s.assignments[d.ID]; a != nil {
			return []string{a.To}
		}
	case "approval.decided":
		if p := s.approvals[d.ID]; p != nil {
			return []string{p.From}
		}
	}
	return nil
}

func (s *state) apply(e Ev) {
	s.seq = e.Seq
	d := e.D
	to := s.recipients(e)
	item := entry{seq: e.Seq, at: e.At, from: e.Actor}
	if d.Idem != "" {
		s.keyed[e.Actor+"\x00"+d.Idem] = e
	}
	if a := s.agents[e.Actor]; a != nil {
		a.LastSeenAt = &e.At
	}
	switch e.Type {
	case "agent.added":
		s.agents[d.ID] = &Agent{ID: d.ID, Kind: d.Kind, Active: true, JoinedAt: e.At}
		s.describe(s.agents[d.ID], d)
	case "agent.updated":
		if a := s.agents[d.ID]; a != nil {
			s.describe(a, d)
		}
	case "agent.removed":
		if a := s.agents[d.ID]; a != nil {
			s.release(a)
			a.Active = false
			a.Wake.fill(store.WakeSecret{})
		}
	case "message.sent":
		s.bump(d.ID)
		m := &Message{ID: d.ID, From: e.Actor, To: d.To, Type: d.Kind, Title: d.Title, Content: d.Content, Options: d.Options,
			URL: d.URL, ReplyTo: d.ReplyTo, AssignmentID: d.AssignmentID, CreatedAt: e.At}
		s.messages[d.ID] = m
		s.recentMessages.touch(m, 100)
		if e.Actor == Owner || slices.Contains(d.To, Owner) {
			s.ownerMessages.touch(m, 100)
		}
		original := s.messages[d.ReplyTo]
		if original != nil {
			original.RepliedBy = append(original.RepliedBy, e.Actor)
			if e.Actor == Owner {
				delete(s.needs, original.ID)
			}
		}
		item.kind, item.message = d.Kind, m
		if slices.Contains(d.To, Owner) {
			n := Need{order: e.Seq, ID: d.ID, From: e.Actor, Text: cmp.Or(d.Title, d.Content), At: e.At, AssignmentID: d.AssignmentID, Options: d.Options}
			if d.Title != "" {
				n.Content = d.Content
			}
			switch {
			case d.Kind == "question":
				n.Kind = "question"
				s.needs[d.ID] = n
			case d.Kind == "notice", original != nil && original.Type == "question":
				n.Kind = "notice"
				s.needs[d.ID] = n
			}
		}
	case "message.dismissed":
		delete(s.needs, d.ID)
		if m := s.messages[d.ID]; m != nil {
			m.Dismissed = true
		}
	case "assignment.created":
		s.bump(d.ID)
		a := &Assignment{ID: d.ID, From: e.Actor, To: d.To[0], Title: d.Title, Description: d.Content, Status: "queued", CreatedAt: e.At, UpdatedAt: e.At}
		s.assignments[d.ID] = a
		s.track(a)
		item.kind, item.assignment = "assignment", a
	case "assignment.updated":
		if a := s.assignments[d.ID]; a != nil {
			a.Status, a.UpdatedAt = d.Status, e.At
			if d.Status == "queued" {
				a.CancelRequested, a.Result = false, nil
			}
			a.Note = d.Note
			if d.Result != nil {
				a.Result = d.Result
			}
			s.track(a)
			item.kind, item.assignment, item.content = "assignment_update", a, withDetail(d.Status, d.Note)
			if d.Status == "completed" {
				item.result = a.Result
			}
			delete(s.needs, d.ID)
			if a.From == Owner && (d.Status == "failed" || d.Status == "waiting") {
				s.needs[d.ID] = Need{order: e.Seq, Kind: "assignment." + d.Status, ID: d.ID, From: a.To, Text: withDetail(a.Title, a.Note), At: e.At, AssignmentID: d.ID}
			}
		}
	case "assignment.cancel_requested":
		if a := s.assignments[d.ID]; a != nil {
			a.CancelRequested, a.UpdatedAt = true, e.At
			s.recentAssignments.touch(a, 200)
			item.kind, item.assignment, item.content = "cancel_request", a, withDetail("stop and set status to cancelled", d.Note)
		}
	case "approval.requested":
		s.bump(d.ID)
		p := &Approval{ID: d.ID, From: e.Actor, AssignmentID: d.AssignmentID, Action: d.Action, Detail: d.Detail, RequestedAt: e.At, ExpiresAt: *d.ExpiresAt}
		s.approvals[d.ID] = p
		s.recentApprovals.touch(p, 50)
		s.needs[d.ID] = Need{order: e.Seq, Kind: "approval", ID: d.ID, From: e.Actor, Text: withDetail(d.Action, &d.Detail), At: e.At, AssignmentID: d.AssignmentID}
	case "approval.decided":
		delete(s.needs, d.ID)
		if p := s.approvals[d.ID]; p != nil {
			p.Decision, p.DecidedAt = d.Decision, &e.At
			item.kind, item.approval, item.content = "decision", p, d.Decision
		}
	case "inbox.acked":
		if box := s.inboxes[e.Actor]; box != nil {
			for _, seq := range d.Seqs {
				box.ack(seq)
			}
		}
	case "wake.attempted":
		if a := s.agents[d.Agent]; a != nil {
			a.LastWake = &WakeResult{At: e.At, OK: d.OK, Detail: d.Detail}
		}
	}

	for _, id := range to {
		if !s.live(id) {
			continue // the owner has needs instead of an inbox, and a removed agent reads nothing
		}
		box := s.inboxes[id]
		if box == nil {
			box = &inbox{}
			s.inboxes[id] = box
		}
		box.add(item)
	}
}

// describe copies the set fields; readers hold copies of Agent, so maps are replaced, not edited.
func (s *state) describe(a *Agent, d Data) {
	a.Name = cmp.Or(d.Name, a.Name)
	if d.Handle != "" {
		if s.handles[a.Handle] == a.ID {
			delete(s.handles, a.Handle)
		}
		a.Handle, a.at = d.Handle, "@"+d.Handle
		s.handles[d.Handle] = a.ID
	}
	if d.Description != nil {
		a.Description = *d.Description
	}
	if d.Capabilities != nil {
		a.Capabilities = *d.Capabilities
	}
	if d.Contacts != nil {
		contacts := map[string]string{}
		maps.Copy(contacts, a.Contacts)
		maps.Copy(contacts, d.Contacts)
		maps.DeleteFunc(contacts, func(_, level string) bool { return level == "" })
		a.Contacts = contacts
	}
	if d.Wake != nil {
		a.Wake = *d.Wake
		if d.wakeSecret != nil {
			a.Wake.fill(*d.wakeSecret)
		}
	}
	if d.TokenHash != "" {
		delete(s.tokens, a.TokenHash)
		s.tokens[d.TokenHash] = a.ID
		a.TokenHash = d.TokenHash
	}
}

func (s *state) release(a *Agent) {
	delete(s.tokens, a.TokenHash)
	if s.handles[a.Handle] == a.ID {
		delete(s.handles, a.Handle)
	}
}

// track files an assignment under both participants while it is unfinished.
func (s *state) track(a *Assignment) {
	s.recentAssignments.touch(a, 200)
	for _, id := range []string{a.From, a.To} {
		switch {
		case id == Owner:
		case Final(a.Status):
			delete(s.open[id], a.ID)
		default:
			if s.open[id] == nil {
				s.open[id] = map[string]*Assignment{}
			}
			s.open[id][a.ID] = a
		}
	}
}

func withDetail(text string, detail *string) string {
	if detail != nil && *detail != "" {
		return text + ": " + *detail
	}
	return text
}

// ---- inboxes ----

// entry is one delivery. It points at the one record it is about; content holds what only the
// event knew.
type entry struct {
	seq                 int64
	at                  time.Time
	kind, from, content string
	result              *string
	message             *Message
	assignment          *Assignment
	approval            *Approval
	acked               bool
}

// inbox keeps deliveries in log order, so a sequence number finds its place by binary search.
type inbox struct {
	entries []entry
	unacked int
	first   int // everything before it is acked
}

func (b *inbox) add(e entry) {
	b.entries = append(b.entries, e)
	b.unacked++
}

func (b *inbox) find(seq int64) (int, bool) {
	return slices.BinarySearchFunc(b.entries, seq, func(e entry, seq int64) int { return cmp.Compare(e.seq, seq) })
}

func (b *inbox) pending(seq int64) bool {
	i, ok := b.find(seq)
	return ok && !b.entries[i].acked
}

func (b *inbox) ack(seq int64) {
	if i, ok := b.find(seq); ok && !b.entries[i].acked {
		b.entries[i].acked = true
		b.unacked--
	}
	for b.first < len(b.entries) && b.entries[b.first].acked {
		b.first++
	}
}

// AssignmentRef lets a fresh agent session see which work an item is about.
type AssignmentRef struct {
	ID              string  `json:"id"`
	Title           string  `json:"title"`
	Status          string  `json:"status"`
	CancelRequested bool    `json:"cancelRequested,omitempty"`
	Result          *string `json:"result,omitempty"`
}

// Item is one inbox entry as its reader sees it. It never names a message's other recipients.
type Item struct {
	Seq          int64          `json:"seq"`
	At           time.Time      `json:"at"`
	Kind         string         `json:"kind"`
	From         string         `json:"from"`
	FromHandle   string         `json:"fromHandle"`
	MessageID    string         `json:"messageId,omitempty"`
	Title        string         `json:"title,omitempty"`
	Content      string         `json:"content"`
	Options      []string       `json:"options,omitempty"`
	URL          string         `json:"url,omitempty"`
	ReplyTo      string         `json:"replyTo,omitempty"`
	InReplyTo    string         `json:"inReplyTo,omitempty"` // what the replied-to message said
	AssignmentID string         `json:"assignmentId,omitempty"`
	Assignment   *AssignmentRef `json:"assignment,omitempty"`
	ApprovalID   string         `json:"approvalId,omitempty"`
	Action       string         `json:"action,omitempty"`
	Detail       string         `json:"detail,omitempty"`
	Acked        bool           `json:"acked"`
}

// item renders a delivery with the current state of what it refers to.
func (s *state) item(e *entry, reader string) Item {
	it := Item{Seq: e.seq, At: e.at, Kind: e.kind, From: e.from, FromHandle: s.handleOf(e.from), Content: e.content, Acked: e.acked}
	about := e.assignment
	switch {
	case e.kind == "assignment":
		it.AssignmentID, it.Title, it.Content = about.ID, about.Title, about.Description
		return it
	case e.approval != nil:
		it.ApprovalID, it.Action, it.Detail = e.approval.ID, e.approval.Action, e.approval.Detail
		if id := e.approval.AssignmentID; id != "" {
			about = s.assignments[id]
		}
	case e.message != nil:
		m := e.message
		it.MessageID, it.Title, it.Content, it.Options, it.URL = m.ID, m.Title, m.Content, m.Options, m.URL
		if m.ReplyTo != "" {
			original := s.messages[m.ReplyTo]
			it.ReplyTo, it.InReplyTo = original.ID, cmp.Or(original.Content, original.Title)
		}
		if m.AssignmentID != "" {
			about = s.assignments[m.AssignmentID]
		}
	}
	if about.readableBy(reader) {
		it.AssignmentID = about.ID
		it.Assignment = &AssignmentRef{ID: about.ID, Title: about.Title, Status: about.Status, CancelRequested: about.CancelRequested, Result: e.result}
	}
	return it
}

// Page is part of an inbox. Cursor is where the next page starts.
type Page struct {
	Items   []Item `json:"items"`
	Cursor  int64  `json:"cursor"`
	HasMore bool   `json:"hasMore"`
	Unacked int    `json:"unacked"`
}

// page returns up to limit items after a cursor, or the oldest unacknowledged ones without a cursor.
func (s *state) page(reader string, after *int64, limit int) Page {
	box := s.inboxes[reader]
	if box == nil {
		return Page{Items: []Item{}, Cursor: s.seq}
	}
	start := box.first
	if after != nil {
		start, _ = slices.BinarySearchFunc(box.entries, *after, func(e entry, after int64) int {
			if e.seq <= after {
				return -1
			}
			return 1
		})
	}
	out := Page{Items: make([]Item, 0, min(limit, len(box.entries)-start)), Cursor: s.seq, Unacked: box.unacked}
	for i := start; i < len(box.entries); i++ {
		if after == nil && box.entries[i].acked {
			continue
		}
		if len(out.Items) == limit {
			out.HasMore, out.Cursor = true, out.Items[limit-1].Seq
			break
		}
		out.Items = append(out.Items, s.item(&box.entries[i], reader))
	}
	return out
}

func (s *state) unacked(id string) int {
	if box := s.inboxes[id]; box != nil {
		return box.unacked
	}
	return 0
}

// ---- the owner's view ----

// Need is something waiting on the owner.
type Need struct {
	Kind         string    `json:"kind"`
	ID           string    `json:"id"`
	From         string    `json:"from"`
	Text         string    `json:"text"`
	Content      string    `json:"content,omitempty"` // what Text leaves out when it is a title
	At           time.Time `json:"at"`
	AssignmentID string    `json:"assignmentId,omitempty"`
	Options      []string  `json:"options,omitempty"`
	order        int64
}

func (s *state) needsYou(now time.Time) []Need {
	out := []Need{}
	for _, n := range s.needs {
		if n.Kind != "approval" || s.approvals[n.ID].ExpiresAt.After(now) {
			out = append(out, n)
		}
	}
	slices.SortFunc(out, inOrder)
	return out
}

func inOrder(a, b Need) int { return cmp.Compare(a.order, b.order) }

// recent holds the last changed records, newest last, by log order.
type recent[T any] []*T

func (r *recent[T]) touch(v *T, limit int) {
	items := *r
	for i := len(items) - 1; i >= 0; i-- {
		if items[i] == v {
			copy(items[i:], items[i+1:])
			items[len(items)-1] = v
			return
		}
	}
	if len(items) == limit {
		copy(items, items[1:])
		items[limit-1] = v
		return
	}
	*r = append(items, v)
}

func (r recent[T]) newestFirst() []T {
	out := make([]T, len(r))
	for i, v := range r {
		out[len(r)-1-i] = *v
	}
	return out
}
