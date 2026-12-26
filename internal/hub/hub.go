// Package hub validates commands from the owner and from residents, appends them to the
// event log and keeps the projection current. Everything else reads state through it.
package hub

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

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

// Note is what listeners get for each event: the event, and whose inbox it lands in.
type Note struct {
	Event     Ev
	Recipient string
	Item      *Item // the inbox item, when Recipient is set
}

type Hub struct {
	store     *store.Store
	log       *slog.Logger
	mu        sync.RWMutex
	state     *State
	listeners []func(Note)
	changed   chan struct{} // closed and replaced on every change
}

// New replays the log into memory.
func New(ctx context.Context, st *store.Store, log *slog.Logger) (*Hub, error) {
	h := &Hub{store: st, log: log, state: newState(), changed: make(chan struct{})}
	err := st.Replay(ctx, 0, func(raw store.Event) error {
		e, err := decode(raw)
		if err != nil {
			return fmt.Errorf("event %d: %w", raw.Seq, err)
		}
		h.state.apply(e)
		return nil
	})
	if err != nil {
		return nil, err
	}
	secrets, err := st.WakeSecrets(ctx)
	if err != nil {
		return nil, err
	}
	for id, ws := range secrets {
		if r := h.state.Residents[id]; r != nil {
			r.Wake.fill(ws)
		}
	}
	return h, nil
}

// On registers a listener. Listeners run in order after the change is visible; keep them quick.
func (h *Hub) On(fn func(Note)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.listeners = append(h.listeners, fn)
}

// Changed returns a channel closed at the next change. Poke closes it without an event.
func (h *Hub) Changed() <-chan struct{} {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.changed
}

func (h *Hub) Poke() {
	h.mu.Lock()
	close(h.changed)
	h.changed = make(chan struct{})
	h.mu.Unlock()
}

// do publishes committed events in order after releasing the lock.
func (h *Hub) do(fn func(emit func(string, string, Data) error) error) error {
	h.mu.Lock()
	var notes []Note
	defer func() {
		listeners := h.listeners
		h.mu.Unlock()
		for _, n := range notes {
			for _, listen := range listeners {
				listen(n)
			}
		}
	}()
	return fn(func(typ, actor string, d Data) error {
		raw, err := h.store.AppendWake(context.Background(), typ, actor, d, d.ID, d.wakeSecret)
		if err != nil {
			return err
		}
		e := Ev{Seq: raw.Seq, At: raw.At, Type: typ, Actor: actor, D: d}
		to := h.state.apply(e)
		close(h.changed)
		h.changed = make(chan struct{})
		if len(h.listeners) > 0 {
			n := Note{Event: e, Recipient: to}
			if to != "" {
				items := h.state.inboxes[to]
				it := items[len(items)-1]
				h.state.attachTask(&it, to)
				n.Item = &it
			}
			notes = append(notes, n)
		}
		return nil
	})
}

func hash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newToken(prefix string) string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

func checkText(v, field string, max int, required bool) error {
	if required && v == "" {
		return fail("invalid", "%s is required", field)
	}
	if utf8.RuneCountInString(v) > max {
		return fail("invalid", "%s is longer than %d characters", field, max)
	}
	return nil
}

func optText(v *string, field string, max int) (*string, error) {
	if v == nil || *v == "" {
		return nil, nil
	}
	value := *v
	return &value, checkText(value, field, max, false)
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
	return h.state.Seq
}

// Authenticate maps a resident token to its active resident.
func (h *Hub) Authenticate(token string) (Resident, bool) {
	if token == "" {
		return Resident{}, false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	r := h.state.Residents[h.state.byToken[hash(token)]]
	if r == nil || !r.Active {
		return Resident{}, false
	}
	return *r, true
}

func (h *Hub) residentLocked(id string) (*Resident, error) {
	r := h.state.Residents[id]
	if r == nil || !r.Active {
		return nil, fail("not_found", "no resident %s", id)
	}
	return r, nil
}

func (h *Hub) taskLocked(id string) (*Task, error) {
	t := h.state.Tasks[id]
	if t == nil {
		return nil, fail("not_found", "no task %s", id)
	}
	return t, nil
}

func (h *Hub) Resident(id string) (Resident, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	r, err := h.residentLocked(id)
	if err != nil {
		return Resident{}, err
	}
	return *r, nil
}

// WithLiveResident guards external writes against removal or ID reuse; fn must not call the hub.
func (h *Hub) WithLiveResident(resident Resident, fn func() error) error {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if err := h.liveResidentLocked(resident); err != nil {
		return err
	}
	return fn()
}

func (h *Hub) liveResidentLocked(resident Resident) error {
	r, err := h.residentLocked(resident.ID)
	if err != nil {
		return err
	}
	if r.generation != resident.generation {
		return fail("not_found", "resident %s was replaced", resident.ID)
	}
	return nil
}

// Trusted callers omit authenticated; MCP supplies the resident captured at authentication.
func (h *Hub) checkAuthenticatedLocked(actor string, authenticated []Resident) error {
	for _, resident := range authenticated {
		if resident.ID != actor {
			return fail("forbidden", "resident does not match actor")
		}
		if err := h.liveResidentLocked(resident); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hub) Residents() []Resident {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]Resident, 0, len(h.state.Residents))
	for _, r := range h.state.Residents {
		if r.Active {
			out = append(out, *r)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.SortFunc(out, func(a, b Resident) int { return a.JoinedAt.Compare(b.JoinedAt) })
	return out
}

func (h *Hub) Task(id string) (Task, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	t, err := h.taskLocked(id)
	if err != nil {
		return Task{}, err
	}
	return *t, nil
}

// TaskFor returns a task the resident gave or was given.
func (h *Hub) TaskFor(resident, id string, authenticated ...Resident) (Task, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if err := h.checkAuthenticatedLocked(resident, authenticated); err != nil {
		return Task{}, err
	}
	t, err := h.taskLocked(id)
	if err != nil || !t.readableBy(resident) {
		return Task{}, fail("not_found", "no task %s for you", id)
	}
	return *t, nil
}

func (h *Hub) OpenTasks(resident string) []Task {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.openTasksLocked(resident)
}

func (h *Hub) openTasksLocked(resident string) []Task {
	tasks := h.state.open[resident]
	if len(tasks) == 0 {
		return nil
	}
	out := make([]Task, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, *t)
	}
	slices.SortFunc(out, func(a, b Task) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

func (h *Hub) Inbox(resident string, after int64, limit int) []Item {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.state.inbox(resident, after, limit)
}

// InboxFor reads a resident's inbox and unread count from the same authenticated snapshot.
func (h *Hub) InboxFor(resident Resident, after int64, limit int) ([]Item, int, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if err := h.liveResidentLocked(resident); err != nil {
		return nil, 0, err
	}
	return h.state.inbox(resident.ID, after, limit), h.state.unacked(resident.ID), nil
}

func (h *Hub) StatusFor(resident Resident) ([]Task, int, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if err := h.liveResidentLocked(resident); err != nil {
		return nil, 0, err
	}
	return h.openTasksLocked(resident.ID), h.state.unacked(resident.ID), nil
}

func (h *Hub) Unacked(resident string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.state.unacked(resident)
}

func (h *Hub) NeedsYou(now time.Time) []Need {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.state.needsYou(now)
}

// PendingNeed checks one interaction without sorting the entire owner queue.
func (h *Hub) PendingNeed(id string, now time.Time) (Need, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.state.pendingNeed(id, now)
}

func (h *Hub) Question(id string) (Question, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	q := h.state.Questions[id]
	if q == nil {
		return Question{}, false
	}
	return *q, true
}

// Snapshot is everything the owner's view shows.
type Snapshot struct {
	Seq           int64             `json:"seq"`
	ResidentNames map[string]string `json:"residentNames"`
	Residents     []Resident        `json:"residents"`
	NeedsYou      []Need            `json:"needsYou"`
	Tasks         []Task            `json:"tasks"`
	Questions     []Question        `json:"questions"`
	Approvals     []Approval        `json:"approvals"`
	Notices       []Notice          `json:"notices"`
	Messages      []Message         `json:"messages"`
}

func (h *Hub) Snapshot(now time.Time) Snapshot {
	h.mu.RLock()
	defer h.mu.RUnlock()
	s := h.state
	names := make(map[string]string, len(s.Residents))
	for id, r := range s.Residents {
		names[id] = r.Name
	}
	return Snapshot{
		ResidentNames: names,
		Seq:           s.Seq,
		NeedsYou:      s.needsYou(now),
		Tasks:         s.recentTasks.values(),
		Questions:     s.recentQuestions.values(),
		Approvals:     s.recentApprovals.values(),
		Notices:       s.recentNotices.values(),
		Messages:      s.recentMessages.values(),
	}
}

// Read the updated record before another command can modify it.
func change[T any](h *Hub, records map[string]*T, op, actor string, d *Data, prepare func() error) (T, error) {
	var out T
	err := h.do(func(emit func(string, string, Data) error) error {
		if err := prepare(); err != nil {
			return err
		}
		if err := emit(op, actor, *d); err != nil {
			return err
		}
		out = *records[d.ID]
		return nil
	})
	return out, err
}

// ---- owner commands ----

type ResidentInput struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
	Wake *Wake  `json:"wake"`
}

// AddResident returns the resident and its token, which is shown only this once.
func (h *Hub) AddResident(in ResidentInput) (Resident, string, error) {
	token := newToken("hr_")
	d := Data{Name: in.Name, Kind: in.Kind, TokenHash: hash(token)}
	out, err := change(h, h.state.Residents, "resident.added", Owner, &d, func() error {
		if err := checkText(in.Name, "name", 60, true); err != nil {
			return err
		}
		if in.ID != "" {
			return fail("invalid", "resident ids are generated")
		}
		d.ID = uuid.NewString()
		for h.state.Residents[d.ID] != nil {
			d.ID = uuid.NewString()
		}
		wake, err := ValidateWake(in.Wake)
		if err != nil {
			return err
		}
		if err := checkText(in.Kind, "kind", 40, false); err != nil {
			return err
		}
		if d.Kind == "" {
			d.Kind = "generic"
		}
		public, ws := wake.split()
		d.Wake, d.wakeSecret = &public, ws
		return nil
	})
	return out, token, err
}

type ResidentPatch struct {
	Name *string `json:"name"`
	Wake *Wake   `json:"wake"`
}

func (h *Hub) UpdateResident(id string, p ResidentPatch) (Resident, error) {
	d := Data{ID: id}
	return change(h, h.state.Residents, "resident.updated", Owner, &d, func() error {
		if _, err := h.residentLocked(id); err != nil {
			return err
		}

		if p.Name != nil {
			if err := checkText(*p.Name, "name", 60, true); err != nil {
				return err
			}
			d.Name = *p.Name
		}
		if p.Wake != nil {
			w, err := ValidateWake(p.Wake)
			if err != nil {
				return err
			}
			public, ws := w.split()
			d.Wake, d.wakeSecret = &public, ws
		}
		return nil
	})
}

func (h *Hub) RotateToken(id string) (string, error) {
	token := newToken("hr_")
	err := h.do(func(emit func(string, string, Data) error) error {
		if _, err := h.residentLocked(id); err != nil {
			return err
		}
		return emit("resident.updated", Owner, Data{ID: id, TokenHash: hash(token)})
	})
	return token, err
}

func (h *Hub) RemoveResident(id string) error {
	return h.removeResident(id, nil)
}

// RemoveLiveResident removes only the generation captured in resident.
func (h *Hub) RemoveLiveResident(resident Resident) error {
	return h.removeResident(resident.ID, &resident)
}

func (h *Hub) removeResident(id string, resident *Resident) error {
	return h.do(func(emit func(string, string, Data) error) error {
		r, err := h.residentLocked(id)
		if err != nil {
			return err
		}
		if resident != nil && r.generation != resident.generation {
			return fail("not_found", "resident %s was replaced", id)
		}
		if err := h.store.RevokeResident(context.Background(), id); err != nil {
			return err
		}
		return emit("resident.removed", Owner, Data{ID: id})
	})
}

type DispatchInput struct {
	To       string `json:"to"`
	Title    string `json:"title"`
	Body     string `json:"body"`
	ParentID string `json:"parentId"`
}

func (h *Hub) Dispatch(in DispatchInput) (Task, error) {
	return h.dispatch(in, "")
}

func (h *Hub) DispatchWithReceipt(in DispatchInput) (Task, string, error) {
	receipt := newToken("hd_")
	task, err := h.dispatch(in, hash(receipt))
	return task, receipt, err
}

func (h *Hub) DispatchStatus(receipt string) (Task, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	id, ok := h.onceLocked(Owner, "task.created", hash(receipt))
	if !ok {
		return Task{}, false
	}
	return *h.state.Tasks[id], true
}

func (h *Hub) dispatch(in DispatchInput, receiptHash string) (Task, error) {
	d := Data{To: in.To, Title: in.Title, Body: in.Body, ParentID: in.ParentID, Idem: receiptHash}
	return change(h, h.state.Tasks, "task.created", Owner, &d, func() error {
		if _, err := h.residentLocked(in.To); err != nil {
			return err
		}
		if err := h.checkTaskLocked(in.ParentID); err != nil {
			return err
		}
		if err := checkText(in.Title, "title", 200, true); err != nil {
			return err
		}
		d.ID = h.state.nextID("T")
		return checkText(in.Body, "body", 20000, false)
	})
}

func (h *Hub) MessageResident(to, body, taskID string) (Message, error) {
	d := Data{To: to, Text: body, TaskID: taskID}
	return change(h, h.state.Messages, "message.sent", Owner, &d, func() error {
		if _, err := h.residentLocked(to); err != nil {
			return err
		}
		if err := h.checkTaskLocked(taskID); err != nil {
			return err
		}
		d.ID = h.state.nextID("M")
		return checkText(body, "text", 20000, true)
	})
}

func (h *Hub) AnswerQuestion(id, answer string) (Question, error) {
	d := Data{ID: id, Answer: answer}
	return change(h, h.state.Questions, "question.answered", Owner, &d, func() error {
		q := h.state.Questions[id]
		if q == nil {
			return fail("not_found", "no question %s", id)
		}
		if q.Answer != nil {
			return fail("conflict", "question %s was already answered", id)
		}
		if err := checkText(answer, "answer", 20000, true); err != nil {
			return err
		}
		if len(q.Options) > 0 && !slices.Contains(q.Options, answer) {
			return fail("invalid", "answer must be one of: %s", strings.Join(q.Options, " | "))
		}
		return nil
	})
}

func (h *Hub) DecideApproval(id, decision string, now time.Time) (Approval, error) {
	d := Data{ID: id, Decision: decision}
	return change(h, h.state.Approvals, "approval.decided", Owner, &d, func() error {
		a := h.state.Approvals[id]
		if a == nil {
			return fail("not_found", "no approval %s", id)
		}
		if a.Decision != "" {
			return fail("conflict", "approval %s was already decided", id)
		}
		if !a.ExpiresAt.After(now) {
			return fail("expired", "approval %s expired", id)
		}
		if decision != "approve" && decision != "deny" {
			return fail("invalid", "decision must be approve or deny")
		}
		return nil
	})
}

// OwnerSetTask reopens a finished task (queued), accepts (completed) an open one, or cancels an
// open or failed one.
func (h *Hub) OwnerSetTask(id, status, note string) (Task, error) {
	d := Data{ID: id, Status: status}
	return change(h, h.state.Tasks, "task.status", Owner, &d, func() error {
		t, err := h.taskLocked(id)
		if err != nil {
			return err
		}
		switch status {
		case "queued":
			if !Final(t.Status) {
				return fail("conflict", "task %s is still open", id)
			}
		case "completed", "cancelled":
			if Final(t.Status) && !(status == "cancelled" && t.Status == "failed") {
				return fail("conflict", "task %s is already %s", id, t.Status)
			}
		default:
			return fail("invalid", "owner can set queued (reopen), completed (accept) or cancelled")
		}
		if err := checkText(note, "note", 2000, false); err != nil {
			return err
		}

		if note != "" {
			d.Note = &note
		}
		return nil
	})
}

func (h *Hub) DismissNotice(id string) error {
	return h.do(func(emit func(string, string, Data) error) error {
		n := h.state.Notices[id]
		if n == nil {
			return fail("not_found", "no notice %s", id)
		}
		if n.Dismissed {
			return nil
		}
		return emit("notice.dismissed", Owner, Data{ID: id})
	})
}

// ---- resident commands; actor is the authenticated resident ----

// Ack marks inbox items received and returns how many were new.
func (h *Hub) Ack(actor string, seqs []int64, authenticated ...Resident) (int, error) {
	var n int
	err := h.do(func(emit func(string, string, Data) error) error {
		if err := h.checkAuthenticatedLocked(actor, authenticated); err != nil {
			return err
		}
		seen := map[int64]bool{}
		var valid []int64
		for _, s := range seqs {
			if _, ok := h.state.pending[actor][s]; ok && !seen[s] {
				seen[s] = true
				valid = append(valid, s)
			}
		}
		n = len(valid)
		if n == 0 {
			return nil
		}
		return emit("inbox.acked", actor, Data{Seqs: valid})
	})
	return n, err
}

type TaskUpdate struct {
	TaskID string  `json:"taskId"`
	Status string  `json:"status"`
	Note   *string `json:"note"`
	Result *string `json:"result"`
}

func (h *Hub) UpdateTask(actor string, in TaskUpdate, authenticated ...Resident) (Task, error) {
	d := Data{ID: in.TaskID, Status: in.Status}
	return change(h, h.state.Tasks, "task.status", actor, &d, func() error {
		if err := h.checkAuthenticatedLocked(actor, authenticated); err != nil {
			return err
		}
		t, err := h.taskLocked(in.TaskID)
		if err != nil {
			return err
		}
		if t.To != actor {
			return fail("forbidden", "task %s is not yours", t.ID)
		}
		if in.Status == "queued" || !slices.Contains(TaskStatuses, in.Status) {
			return fail("invalid", "status must be received, running, waiting, completed, failed or cancelled")
		}
		if Final(t.Status) {
			return fail("conflict", "task %s is already %s", t.ID, t.Status)
		}
		d.Note, err = optText(in.Note, "note", 2000)
		if err != nil {
			return err
		}
		d.Result, err = optText(in.Result, "result", 50000)
		return err
	})
}

// once replays a retried write: the same idempotency key returns the first result.
func (h *Hub) onceLocked(actor, operation, key string) (string, bool) {
	if key == "" {
		return "", false
	}
	id, ok := h.state.idem[actor+"\x00"+operation+"\x00"+key]
	return id, ok
}

func (h *Hub) checkTaskLocked(id string) error {
	if id == "" {
		return nil
	}
	_, err := h.taskLocked(id)
	return err
}

func (h *Hub) checkTaskAccessLocked(actor, id string) error {
	if id == "" {
		return nil
	}
	t, err := h.taskLocked(id)
	if err != nil || !t.readableBy(actor) {
		return fail("not_found", "no task %s for you", id)
	}
	return nil
}

// Authenticate before replay, then validate only new writes under the same lock.
func createOnce[T any](h *Hub, actor string, authenticated []Resident, op, prefix string, records map[string]*T, d Data, validate func() error) (T, bool, error) {
	var out T
	var replayed bool
	err := h.do(func(emit func(string, string, Data) error) error {
		if err := h.checkAuthenticatedLocked(actor, authenticated); err != nil {
			return err
		}
		id, ok := h.onceLocked(actor, op, d.Idem)
		if !ok {
			if err := validate(); err != nil {
				return err
			}
			id = h.state.nextID(prefix)
			d.ID = id
			if err := emit(op, actor, d); err != nil {
				return err
			}
		}
		out, replayed = *records[id], ok
		return nil
	})
	return out, replayed, err
}

type AskInput struct {
	Text           string   `json:"text"`
	Options        []string `json:"options"`
	TaskID         string   `json:"taskId"`
	IdempotencyKey string   `json:"idempotencyKey"`
}

func (h *Hub) AskOwner(actor string, in AskInput, authenticated ...Resident) (Question, bool, error) {
	d := Data{Text: in.Text, Options: in.Options, TaskID: in.TaskID, Idem: in.IdempotencyKey}
	return createOnce(h, actor, authenticated, "question.asked", "Q", h.state.Questions, d, func() error {
		if err := h.checkTaskAccessLocked(actor, in.TaskID); err != nil {
			return err
		}
		if in.Options != nil && (len(in.Options) < 2 || len(in.Options) > 8) {
			return fail("invalid", "options needs 2 to 8 entries")
		}
		for i, o := range in.Options {
			if err := checkText(o, fmt.Sprintf("options[%d]", i), 200, true); err != nil {
				return err
			}
		}
		return checkText(in.Text, "text", 4000, true)
	})
}

type ApprovalInput struct {
	Binding        string `json:"-"`
	Action         string `json:"action"`
	Detail         string `json:"detail"`
	TaskID         string `json:"taskId"`
	TTLMinutes     int    `json:"ttlMinutes"`
	IdempotencyKey string `json:"idempotencyKey"`
}

func (h *Hub) RequestApproval(actor string, in ApprovalInput, authenticated ...Resident) (Approval, bool, error) {
	var exp time.Time
	d := Data{Binding: in.Binding, Action: in.Action, Detail: in.Detail, TaskID: in.TaskID, ExpiresAt: &exp, Idem: in.IdempotencyKey}
	return createOnce(h, actor, authenticated, "approval.requested", "A", h.state.Approvals, d, func() error {
		if err := h.checkTaskAccessLocked(actor, in.TaskID); err != nil {
			return err
		}
		ttl := in.TTLMinutes
		if ttl == 0 {
			ttl = 24 * 60
		}
		ttl = min(max(ttl, 5), 7*24*60)
		if err := checkText(in.Action, "action", 300, true); err != nil {
			return err
		}
		if err := checkText(in.Detail, "detail", 4000, false); err != nil {
			return err
		}
		exp = time.Now().UTC().Add(time.Duration(ttl) * time.Minute).Truncate(time.Millisecond)
		return nil
	})
}

// ConsumeApproval records use before delivery to prevent repeats after a lost response.
func (h *Hub) ConsumeApproval(me Resident, id, binding string) error {
	return h.do(func(emit func(string, string, Data) error) error {
		if err := h.liveResidentLocked(me); err != nil {
			return err
		}
		a := h.state.Approvals[id]
		if binding == "" || a == nil || a.From != me.ID || a.binding != binding || a.Decision != "approve" || !a.ExpiresAt.After(time.Now()) {
			return fail("forbidden", "no unused approval for this operation")
		}
		return emit("approval.consumed", me.ID, Data{ID: id})
	})
}

type NoticeInput struct {
	Title          string `json:"title"`
	Body           string `json:"body"`
	URL            string `json:"url"`
	IdempotencyKey string `json:"idempotencyKey"`
}

func (h *Hub) PostNotice(actor string, in NoticeInput, authenticated ...Resident) (Notice, bool, error) {
	d := Data{Title: in.Title, Body: in.Body, URL: in.URL, Idem: in.IdempotencyKey}
	return createOnce(h, actor, authenticated, "notice.posted", "N", h.state.Notices, d, func() error {
		if in.URL != "" && !strings.HasPrefix(in.URL, "https://") && !strings.HasPrefix(in.URL, "http://") {
			return fail("invalid", "url must be http(s)")
		}
		if err := checkText(in.Title, "title", 200, true); err != nil {
			return err
		}
		return checkText(in.Body, "body", 20000, false)
	})
}

type MessageInput struct {
	Text           string `json:"text"`
	TaskID         string `json:"taskId"`
	IdempotencyKey string `json:"idempotencyKey"`
}

func (h *Hub) MessageOwner(actor string, in MessageInput, authenticated ...Resident) (Message, bool, error) {
	d := Data{To: Owner, Text: in.Text, TaskID: in.TaskID, Idem: in.IdempotencyKey}
	return createOnce(h, actor, authenticated, "message.sent", "M", h.state.Messages, d, func() error {
		if err := h.checkTaskLocked(in.TaskID); err != nil {
			return err
		}
		return checkText(in.Text, "text", 20000, true)
	})
}

// RecordWake logs a wake attempt so the owner can see whether residents are reachable.
func (h *Hub) RecordWake(resident, adapter string, ok bool, detail string, authenticated ...Resident) {
	if len(detail) > 300 {
		detail = detail[:300]
	}
	err := h.do(func(emit func(string, string, Data) error) error {
		if err := h.checkAuthenticatedLocked(resident, authenticated); err != nil {
			return err
		}
		return emit("wake.attempted", "system", Data{Resident: resident, Adapter: adapter, OK: ok, Detail: detail})
	})
	if err != nil {
		h.log.Error("record wake", "err", err)
	}
}

// IsCode reports whether err is a hub.Error with that code.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}
