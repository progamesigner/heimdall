package hub

import (
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/progamesigner/heimdall/internal/store"
)

const Owner = "owner"

var TaskStatuses = []string{"queued", "received", "running", "waiting", "completed", "failed", "cancelled"}

func Final(status string) bool {
	return status == "completed" || status == "failed" || status == "cancelled"
}

// Wake says how to nudge a resident that cannot listen on its own.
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
func (w Wake) split() (Wake, *store.WakeSecret) {
	ws := &store.WakeSecret{Bearer: w.Bearer, Secret: w.Secret, Token: w.Token}
	w.Bearer, w.Secret, w.Token = "", "", ""
	return w, ws
}

func (w *Wake) fill(ws store.WakeSecret) {
	w.Bearer, w.Secret, w.Token = ws.Bearer, ws.Secret, ws.Token
}

type WakeResult struct {
	At     time.Time `json:"at"`
	OK     bool      `json:"ok"`
	Detail string    `json:"detail"`
}

type Resident struct {
	generation int64
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Kind       string      `json:"kind"`
	Wake       Wake        `json:"wake"`
	TokenHash  string      `json:"-"`
	Active     bool        `json:"active"`
	JoinedAt   time.Time   `json:"joinedAt"`
	LastSeenAt *time.Time  `json:"lastSeenAt,omitempty"`
	LastWake   *WakeResult `json:"lastWake,omitempty"`
}

type Task struct {
	ID        string    `json:"id"`
	To        string    `json:"to"`
	From      string    `json:"from"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	Note      *string   `json:"note,omitempty"`
	Result    *string   `json:"result,omitempty"`
	ParentID  string    `json:"parentId,omitempty"`
}

func (t *Task) readableBy(resident string) bool {
	return t != nil && (t.To == resident || t.From == resident)
}

type Question struct {
	ID         string     `json:"id"`
	From       string     `json:"from"`
	TaskID     string     `json:"taskId,omitempty"`
	Text       string     `json:"text"`
	Options    []string   `json:"options,omitempty"`
	AskedAt    time.Time  `json:"askedAt"`
	Answer     *string    `json:"answer,omitempty"`
	AnsweredAt *time.Time `json:"answeredAt,omitempty"`
}

type Approval struct {
	binding     string
	ID          string     `json:"id"`
	From        string     `json:"from"`
	TaskID      string     `json:"taskId,omitempty"`
	Action      string     `json:"action"`
	Detail      string     `json:"detail"`
	RequestedAt time.Time  `json:"requestedAt"`
	ExpiresAt   time.Time  `json:"expiresAt"`
	Decision    string     `json:"decision,omitempty"`
	DecidedAt   *time.Time `json:"decidedAt,omitempty"`
}

type Notice struct {
	ID        string    `json:"id"`
	From      string    `json:"from"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	URL       string    `json:"url,omitempty"`
	PostedAt  time.Time `json:"postedAt"`
	Dismissed bool      `json:"dismissed"`
}

type Message struct {
	ID     string    `json:"id"`
	From   string    `json:"from"`
	To     string    `json:"to"`
	Text   string    `json:"text"`
	TaskID string    `json:"taskId,omitempty"`
	At     time.Time `json:"at"`
}

// Data is the payload of every event type; each type sets the fields it needs.
type Data struct {
	Binding   string     `json:"binding,omitempty"`
	ID        string     `json:"id,omitempty"`
	Name      string     `json:"name,omitempty"`
	Kind      string     `json:"kind,omitempty"`
	Wake      *Wake      `json:"wake,omitempty"`
	TokenHash string     `json:"tokenHash,omitempty"`
	To        string     `json:"to,omitempty"`
	Title     string     `json:"title,omitempty"`
	Body      string     `json:"body,omitempty"`
	ParentID  string     `json:"parentId,omitempty"`
	Status    string     `json:"status,omitempty"`
	Note      *string    `json:"note,omitempty"`
	Result    *string    `json:"result,omitempty"`
	Text      string     `json:"text,omitempty"`
	Options   []string   `json:"options,omitempty"`
	TaskID    string     `json:"taskId,omitempty"`
	Answer    string     `json:"answer,omitempty"`
	Action    string     `json:"action,omitempty"`
	Detail    string     `json:"detail,omitempty"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	Decision  string     `json:"decision,omitempty"`
	URL       string     `json:"url,omitempty"`
	Seqs      []int64    `json:"seqs,omitempty"`
	Resident  string     `json:"resident,omitempty"`
	Adapter   string     `json:"adapter,omitempty"`
	OK        bool       `json:"ok,omitempty"`
	Idem      string     `json:"idem,omitempty"`
	// wakeSecret rides with a resident event to the side table; json never sees it.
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

// State is the projection of the log. Hub guards it with its lock.
type State struct {
	byToken         map[string]string
	open            map[string]map[string]*Task
	recentMessages  recent[Message]
	recentNotices   recent[Notice]
	recentApprovals recent[Approval]
	recentQuestions recent[Question]
	recentTasks     recent[Task]
	Seq             int64
	Residents       map[string]*Resident
	Tasks           map[string]*Task
	Questions       map[string]*Question
	Approvals       map[string]*Approval
	Notices         map[string]*Notice
	Messages        map[string]*Message
	pending         map[string]map[int64]int // resident -> sequence -> inbox offset
	idem            map[string]string        // actor + "\x00" + operation + "\x00" + key -> entity id
	counters        map[string]int
	inboxes         map[string][]Item // resident -> deliveries, oldest first
	needs           map[string]Need
}

func newState() *State {
	return &State{
		byToken: map[string]string{}, open: map[string]map[string]*Task{},
		Residents: map[string]*Resident{}, Tasks: map[string]*Task{}, Questions: map[string]*Question{},
		Approvals: map[string]*Approval{}, Notices: map[string]*Notice{}, Messages: map[string]*Message{},
		pending: map[string]map[int64]int{}, idem: map[string]string{}, counters: map[string]int{}, inboxes: map[string][]Item{}, needs: map[string]Need{},
	}
}

func (s *State) nextID(prefix string) string {
	return prefix + "-" + strconv.Itoa(s.counters[prefix]+1)
}

func (s *State) bump(id string) {
	prefix, n, ok := strings.Cut(id, "-")
	if !ok {
		return
	}
	if v, err := strconv.Atoi(n); err == nil && v > s.counters[prefix] {
		s.counters[prefix] = v
	}
}

// apply folds one event in and returns the resident it is news for, if any.
func (s *State) apply(e Ev) string {
	s.Seq = e.Seq
	var to string
	it := Item{Seq: e.Seq, At: e.At, From: e.Actor}
	d := e.D
	if d.Idem != "" {
		s.idem[e.Actor+"\x00"+e.Type+"\x00"+d.Idem] = d.ID
	}

	if r := s.Residents[e.Actor]; r != nil {
		at := e.At
		r.LastSeenAt = &at
	}
	switch e.Type {
	case "resident.added":
		if old := s.Residents[d.ID]; old != nil {
			delete(s.byToken, old.TokenHash)
		}
		s.Residents[d.ID] = &Resident{generation: e.Seq, ID: d.ID, Kind: d.Kind, Active: true, JoinedAt: e.At}
		fallthrough
	case "resident.updated":
		if r := s.Residents[d.ID]; r != nil {
			if d.Name != "" {
				r.Name = d.Name
			}
			if d.Wake != nil {
				r.Wake = *d.Wake
				if d.wakeSecret != nil {
					r.Wake.fill(*d.wakeSecret)
				}
			}
			if d.TokenHash != "" {
				delete(s.byToken, r.TokenHash)
				s.byToken[d.TokenHash] = r.ID
				r.TokenHash = d.TokenHash
			}
		}
	case "resident.removed":
		if r := s.Residents[d.ID]; r != nil {
			delete(s.byToken, r.TokenHash)
			r.Active = false
			r.Wake.fill(store.WakeSecret{})
		}
	case "task.created":
		to = d.To
		it.Kind, it.TaskID, it.Title, it.Text = "task", d.ID, d.Title, d.Body
		s.bump(d.ID)
		s.Tasks[d.ID] = &Task{ID: d.ID, To: d.To, From: e.Actor, Title: d.Title, Body: d.Body, Status: "queued", CreatedAt: e.At, UpdatedAt: e.At, ParentID: d.ParentID}
		if s.open[d.To] == nil {
			s.open[d.To] = map[string]*Task{}
		}
		s.open[d.To][d.ID] = s.Tasks[d.ID]
		s.recentTasks.add(s.Tasks[d.ID], e.At, 200)
	case "task.status":
		delete(s.needs, d.ID)
		if t := s.Tasks[d.ID]; t != nil {
			old := t.UpdatedAt
			t.Status, t.UpdatedAt = d.Status, e.At
			if Final(t.Status) {
				delete(s.open[t.To], t.ID)
			} else {
				s.open[t.To][t.ID] = t
			}
			if e.At.Before(old) {
				// A clock rollback can bring an evicted task back into the window.
				s.recentTasks = s.recentTasks[:0]
				for _, task := range s.Tasks {
					s.recentTasks.add(task, task.UpdatedAt, 200)
				}
			} else {
				if i := slices.Index(s.recentTasks, entry[Task]{old, t}); i >= 0 {
					s.recentTasks = slices.Delete(s.recentTasks, i, i+1)
				}
				s.recentTasks.add(t, e.At, 200)
			}
			if e.Actor == Owner && t.To != Owner {
				to = t.To
				it.Kind, it.TaskID, it.Text = "task_update", d.ID, "owner set status to "+d.Status
				if d.Note != nil {
					it.Text = withDetail(it.Text, *d.Note)
				}
			}
			if d.Note != nil {
				t.Note = d.Note
			}
			if d.Result != nil {
				t.Result = d.Result
			}
			if t.To != Owner && (t.Status == "failed" || t.Status == "waiting") {
				text := t.Title
				if t.Note != nil {
					text = withDetail(text, *t.Note)
				}
				s.needs[d.ID] = Need{order: e.Seq, Kind: "task." + t.Status, ID: t.ID, From: t.To, Text: text, At: e.At}
			}
		}
	case "question.asked":
		s.bump(d.ID)
		s.Questions[d.ID] = &Question{ID: d.ID, From: e.Actor, TaskID: d.TaskID, Text: d.Text, Options: d.Options, AskedAt: e.At}
		s.recentQuestions.add(s.Questions[d.ID], e.At, 50)
		s.needs[d.ID] = Need{order: e.Seq, Kind: "question", ID: d.ID, From: e.Actor, Text: d.Text, At: e.At, TaskID: d.TaskID, Options: d.Options}
	case "question.answered":
		delete(s.needs, d.ID)
		if q := s.Questions[d.ID]; q != nil {
			to = q.From
			it.Kind, it.QuestionID, it.Text, it.TaskID, it.Question = "answer", d.ID, d.Answer, q.TaskID, q.Text
			a, at := d.Answer, e.At
			q.Answer, q.AnsweredAt = &a, &at
		}
	case "approval.requested":
		s.bump(d.ID)
		s.Approvals[d.ID] = &Approval{binding: d.Binding, ID: d.ID, From: e.Actor, TaskID: d.TaskID, Action: d.Action, Detail: d.Detail, RequestedAt: e.At, ExpiresAt: *d.ExpiresAt}
		s.recentApprovals.add(s.Approvals[d.ID], e.At, 50)
		s.needs[d.ID] = Need{order: e.Seq, Kind: "approval", ID: d.ID, From: e.Actor, Text: withDetail(d.Action, d.Detail), At: e.At, TaskID: d.TaskID}
	case "approval.consumed":
		if a := s.Approvals[d.ID]; a != nil {
			a.binding = ""
		}
	case "approval.decided":
		delete(s.needs, d.ID)
		if a := s.Approvals[d.ID]; a != nil {
			at := e.At
			to = a.From
			it.Kind, it.ApprovalID, it.Text, it.TaskID, it.Action = "decision", d.ID, d.Decision, a.TaskID, a.Action
			a.Decision, a.DecidedAt = d.Decision, &at
		}
	case "notice.posted":
		s.bump(d.ID)
		s.Notices[d.ID] = &Notice{ID: d.ID, From: e.Actor, Title: d.Title, Body: d.Body, URL: d.URL, PostedAt: e.At}
		s.recentNotices.add(s.Notices[d.ID], e.At, 50)
		s.needs[d.ID] = Need{order: e.Seq, Kind: "notice", ID: d.ID, From: e.Actor, Text: d.Title, At: e.At}
	case "notice.dismissed":
		delete(s.needs, d.ID)
		if n := s.Notices[d.ID]; n != nil {
			n.Dismissed = true
		}
	case "message.sent":
		if s.Residents[d.To] != nil {
			to = d.To
			it.Kind, it.TaskID, it.Text = "message", d.TaskID, d.Text
		}
		s.bump(d.ID)
		s.Messages[d.ID] = &Message{ID: d.ID, From: e.Actor, To: d.To, Text: d.Text, TaskID: d.TaskID, At: e.At}
		s.recentMessages.add(s.Messages[d.ID], e.At, 100)
	case "inbox.acked":
		for _, seq := range d.Seqs {
			if i, ok := s.pending[e.Actor][seq]; ok {
				s.inboxes[e.Actor][i].Acked = true
				delete(s.pending[e.Actor], seq)
			}
		}
	case "wake.attempted":
		if r := s.Residents[d.Resident]; r != nil {
			r.LastWake = &WakeResult{At: e.At, OK: d.OK, Detail: d.Detail}
		}
	}

	if to != "" {
		s.inboxes[to] = append(s.inboxes[to], it)
		if s.pending[to] == nil {
			s.pending[to] = map[int64]int{}
		}
		s.pending[to][e.Seq] = len(s.inboxes[to]) - 1
	}
	return to
}

// TaskRef lets a fresh agent session see which task a reply is about.
type TaskRef struct {
	ID     string  `json:"id"`
	Title  string  `json:"title"`
	Status string  `json:"status"`
	Result *string `json:"result,omitempty"`
}

// Item is one entry of a resident's inbox.
type Item struct {
	Seq        int64     `json:"seq"`
	At         time.Time `json:"at"`
	From       string    `json:"from"`
	Kind       string    `json:"kind"`
	TaskID     string    `json:"taskId,omitempty"`
	Title      string    `json:"title,omitempty"`
	Text       string    `json:"text"`
	QuestionID string    `json:"questionId,omitempty"`
	Question   string    `json:"question,omitempty"`
	ApprovalID string    `json:"approvalId,omitempty"`
	Action     string    `json:"action,omitempty"`
	Task       *TaskRef  `json:"task,omitempty"`
	Acked      bool      `json:"acked"`
}

// Task visibility and status are evaluated at read time.
func (s *State) attachTask(it *Item, resident string) {
	if it.TaskID != "" {
		t := s.Tasks[it.TaskID]
		if !t.readableBy(resident) {
			it.TaskID = ""
		} else if it.Kind != "task" {
			it.Task = &TaskRef{ID: t.ID, Title: t.Title, Status: t.Status, Result: t.Result}
		}
	}
}

func (s *State) inbox(resident string, after int64, limit int) []Item {
	items := s.inboxes[resident]
	start := sort.Search(len(items), func(i int) bool { return items[i].Seq > after })
	n := min(limit, len(items)-start)
	if n <= 0 {
		return nil
	}
	out := slices.Clone(items[start : start+n])
	for i := range out {
		s.attachTask(&out[i], resident)
	}
	return out
}

func (s *State) unacked(resident string) int {
	return len(s.pending[resident])
}

// Need is something waiting on the owner.
type Need struct {
	Kind    string    `json:"kind"`
	ID      string    `json:"id"`
	From    string    `json:"from"`
	Text    string    `json:"text"`
	At      time.Time `json:"at"`
	TaskID  string    `json:"taskId,omitempty"`
	Options []string  `json:"options,omitempty"`
	order   int64
}

func withDetail(text, detail string) string {
	if detail != "" {
		return text + ": " + detail
	}
	return text
}

func (s *State) pendingNeed(id string, now time.Time) (Need, bool) {
	n, ok := s.needs[id]
	return n, ok && (n.Kind != "approval" || s.Approvals[id].ExpiresAt.After(now))
}

func (s *State) needsYou(now time.Time) []Need {
	var out []Need
	for id := range s.needs {
		if n, ok := s.pendingNeed(id, now); ok {
			out = append(out, n)
		}
	}
	SortNeeds(out)
	return out
}

// SortNeeds orders by time, then by log order, so equal timestamps keep the order they happened in.
func SortNeeds(n []Need) {
	sort.SliceStable(n, func(i, j int) bool {
		if !n[i].At.Equal(n[j].At) {
			return n[i].At.Before(n[j].At)
		}
		return n[i].order < n[j].order
	})
}

// Keep pointers so later answers, decisions and dismissals remain visible.
type entry[T any] struct {
	at    time.Time
	value *T
}

type recent[T any] []entry[T]

func (r *recent[T]) add(v *T, at time.Time, limit int) {
	items := *r
	i := sort.Search(len(items), func(i int) bool { return !items[i].at.After(at) })
	if i < limit {
		items = slices.Insert(items, i, entry[T]{at, v})
		*r = items[:min(len(items), limit)]
	}
}

func (r recent[T]) values() []T {
	out := make([]T, len(r))
	for i, v := range r {
		out[i] = *v.value
	}
	return out
}
