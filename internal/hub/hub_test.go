package hub_test

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/progamesigner/heimdall/internal/hub"
	"github.com/progamesigner/heimdall/internal/store"
	"github.com/progamesigner/heimdall/internal/testpg"
)

type fixture struct {
	*hub.Hub
	t     *testing.T
	store *store.Store
	dsn   string
}

func open(t *testing.T, dsn string) *fixture {
	t.Helper()
	st, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h, err := hub.New(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{Hub: h, t: t, store: st, dsn: dsn}
}

func newHub(t *testing.T) *fixture { return open(t, testpg.URL(t)) }

func (f *fixture) restart() *fixture {
	f.t.Helper()
	_ = f.store.Close()
	return open(f.t, f.dsn)
}

// add creates an agent whose handle is its name.
func (f *fixture) add(name string) string {
	f.t.Helper()
	a, _, err := f.AddAgent(hub.AgentInput{Name: &name})
	if err != nil {
		f.t.Fatal(err)
	}
	return a.ID
}

func (f *fixture) allow(from, to, level string) {
	f.t.Helper()
	if _, err := f.UpdateAgent(from, hub.AgentInput{Contacts: map[string]string{to: level}}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) send(from string, in hub.SendInput) hub.Receipt {
	f.t.Helper()
	r, err := f.Send(from, in)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fixture) assign(from, to string) string {
	f.t.Helper()
	return f.send(from, hub.SendInput{To: []string{to}, Type: "assignment", Title: "Review", IdempotencyKey: from + to}).ID
}

func (f *fixture) items(id string) []hub.Item {
	f.t.Helper()
	page, err := f.Inbox(id, new(int64), 100)
	if err != nil {
		f.t.Fatal(err)
	}
	return page.Items
}

func (f *fixture) last(id string) hub.Item {
	f.t.Helper()
	items := f.items(id)
	if len(items) == 0 {
		f.t.Fatal("empty inbox")
	}
	return items[len(items)-1]
}

func (f *fixture) needs() (kinds []string) {
	for _, n := range f.Snapshot(time.Now()).NeedsYou {
		kinds = append(kinds, n.Kind)
	}
	return kinds
}

// expect fails unless err is a refusal with that code ("" for success).
func expect(t *testing.T, what string, err error, code string) {
	t.Helper()
	if (code == "" && err != nil) || (code != "" && !hub.IsCode(err, code)) {
		t.Errorf("%s: got %v, want %q", what, err, code)
	}
}

func text(to, content string) hub.SendInput { return hub.SendInput{To: []string{to}, Content: content} }

// ---- who can reach whom ----

// Protects isolation: contacts are directed, granted by the owner, and nobody else is discoverable.
func TestAgentsReachOnlyTheirContacts(t *testing.T) {
	h := newHub(t)
	a, b, c := h.add("a"), h.add("b"), h.add("c")
	h.allow(a, b, hub.CanMessage)

	_, forbidden := h.Send(a, text("@c", "hi"))
	_, unknown := h.Send(a, text("@x", "hi"))
	expect(t, "not a contact", forbidden, "not_found")
	if strings.ReplaceAll(forbidden.Error(), "@c", "@x") != unknown.Error() {
		t.Errorf("refusals reveal which agents exist: %q, %q", forbidden, unknown)
	}
	_, err := h.Send(a, text(c, "hi"))
	expect(t, "guessed ID", err, "not_found")
	_, err = h.Send(b, text("@a", "hi"))
	expect(t, "contacts are one-way", err, "not_found")
	_, err = h.Send(a, hub.SendInput{To: []string{"@b"}, Type: "assignment", Title: "x", IdempotencyKey: "k"})
	expect(t, "message contact cannot assign", err, "forbidden")
	_, err = h.Send(a, hub.SendInput{To: []string{"@owner"}, Type: "assignment", Title: "x", IdempotencyKey: "k"})
	expect(t, "owner takes no assignments", err, "forbidden")
	_, err = h.Send(a, text("@a", "hi"))
	expect(t, "self", err, "invalid")
	for _, to := range []string{"@b", "b", b, "@owner"} {
		_, err = h.Send(a, text(to, "hi"))
		expect(t, to, err, "")
	}

	peers, err := h.Peers(a)
	if err != nil || len(peers) != 2 || peers[0].Handle != "@owner" || peers[1].ID != b || peers[1].CanAssign {
		t.Fatalf("peers %+v %v", peers, err)
	}
	h.allow(a, "@b", hub.CanAssign)
	if peers, _ = h.Peers(a); !peers[1].CanAssign {
		t.Fatal("assign level not visible")
	}
	h.allow(a, b, "")
	if peers, _ = h.Peers(a); len(peers) != 1 {
		t.Fatalf("withdrawn contact still listed: %+v", peers)
	}
	_, err = h.Send(a, text("@b", "hi"))
	expect(t, "withdrawn contact", err, "not_found")
}

// Protects against partial delivery, and against recipients learning about each other.
func TestSendReachesAllRecipientsOrNone(t *testing.T) {
	h := newHub(t)
	a, b, c := h.add("a"), h.add("b"), h.add("c")
	h.allow(a, b, hub.CanMessage)
	seq := h.Seq()
	_, err := h.Send(a, hub.SendInput{To: []string{"@b", "@c"}, Content: "hi"})
	expect(t, "one recipient refused", err, "not_found")
	if h.Seq() != seq || len(h.items(b)) != 0 {
		t.Fatal("a refused send was partly delivered")
	}
	h.allow(a, c, hub.CanMessage)
	h.send(a, hub.SendInput{To: []string{"@b", "@c", b}, Type: "question", Content: "ready?"})
	if n := len(h.items(b)); n != 1 {
		t.Fatalf("a repeated recipient got %d copies", n)
	}
	item := h.last(b)
	if strings.Contains(fmt.Sprintf("%+v", item), c) {
		t.Fatalf("item names another recipient: %+v", item)
	}
	if _, err := h.Ack(b, []int64{item.Seq}); err != nil {
		t.Fatal(err)
	}
	if page, _ := h.Inbox(c, nil, 10); page.Unacked != 1 {
		t.Fatal("one recipient's ack counted for another")
	}
	if _, err := h.Reply(b, hub.ReplyInput{MessageID: item.MessageID, Content: "yes"}); err != nil {
		t.Fatal(err)
	}
	if len(h.items(c)) != 1 || h.last(a).Content != "yes" || h.last(a).FromHandle != "@b" {
		t.Fatal("reply did not go to the sender alone")
	}
	if _, err := h.Reply(c, hub.ReplyInput{MessageID: item.MessageID, Content: "no"}); err != nil {
		t.Fatalf("each recipient answers once: %v", err)
	}
}

// Protects the assignment relationship: it opens a channel about that work and nothing else.
func TestSharedAssignmentLetsItsAssigneeWriteBack(t *testing.T) {
	h := newHub(t)
	a, b, c := h.add("a"), h.add("b"), h.add("c")
	h.allow(a, b, hub.CanAssign)
	id := h.assign(a, b)
	_, err := h.Send(b, hub.SendInput{To: []string{"@a"}, Type: "question", Content: "which one?", AssignmentID: id})
	expect(t, "about the assignment", err, "")
	if got := h.last(a); got.Assignment == nil || got.Assignment.ID != id {
		t.Fatalf("question lost its assignment: %+v", got)
	}
	_, err = h.Send(b, text("@a", "unrelated"))
	expect(t, "without the assignment", err, "not_found")
	_, err = h.Send(b, hub.SendInput{To: []string{"@a"}, Type: "assignment", Title: "x", AssignmentID: id, IdempotencyKey: "k"})
	expect(t, "assigning back", err, "not_found")
	_, err = h.Send(c, hub.SendInput{To: []string{"@owner"}, Content: "x", AssignmentID: id})
	expect(t, "someone else's assignment", err, "not_found")
	// The owner may mention an assignment to an agent that cannot read it.
	h.send(hub.Owner, hub.SendInput{To: []string{c}, Content: "x", AssignmentID: id})
	if got := h.last(c); got.Assignment != nil || got.AssignmentID != "" {
		t.Fatalf("leaked an assignment: %+v", got)
	}
}

// ---- replies ----

// Protects reply targeting: only a recipient may reply, and never in place of an approval.
func TestReplyRules(t *testing.T) {
	h := newHub(t)
	a, b, c := h.add("a"), h.add("b"), h.add("c")
	h.allow(a, b, hub.CanMessage)
	reply := func(actor, id, content string) error {
		_, err := h.Reply(actor, hub.ReplyInput{MessageID: id, Content: content})
		return err
	}
	msg := h.send(a, text("@b", "hello")).ID
	expect(t, "bystander", reply(c, msg, "x"), "not_found")
	expect(t, "sender to itself", reply(a, msg, "x"), "not_found")
	expect(t, "empty", reply(b, msg, " "), "invalid")
	expect(t, "recipient", reply(b, msg, "hi"), "")
	if got := h.last(a); got.Kind != "reply" || got.ReplyTo != msg || got.InReplyTo != "hello" {
		t.Fatalf("reply lacks its context: %+v", got)
	}
	expect(t, "reply to a reply", reply(a, h.last(a).MessageID, "again"), "")

	notice := h.send(a, hub.SendInput{To: []string{"@b"}, Type: "notice", Title: "fyi"}).ID
	expect(t, "notices end the exchange", reply(b, notice, "thanks"), "invalid")

	q := h.send(a, hub.SendInput{To: []string{"@b"}, Type: "question", Content: "send?", Options: []string{"yes", "no"}}).ID
	expect(t, "not an option", reply(b, q, "maybe"), "invalid")
	expect(t, "an option", reply(b, q, "yes"), "")
	expect(t, "answering twice", reply(b, q, "no"), "conflict")

	ap, err := h.RequestApproval(a, hub.ApprovalInput{Action: "send"})
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "replying to an approval", reply(hub.Owner, ap.ID, "approve"), "not_found")
	if got := h.Snapshot(time.Now()).Approvals[0]; got.Decision != "" {
		t.Fatalf("a reply decided an approval: %+v", got)
	}

	if err := h.RemoveAgent(a); err != nil {
		t.Fatal(err)
	}
	expect(t, "sender removed", reply(b, msg, "late"), "not_found")
}

// Protects the owner's list: questions leave it when answered, notices and answers when dismissed.
func TestWhatNeedsTheOwner(t *testing.T) {
	h := newHub(t)
	a := h.add("a")
	q := h.send(a, hub.SendInput{To: []string{"@owner"}, Type: "question", Content: "ok?"}).ID
	if _, err := h.RequestApproval(a, hub.ApprovalInput{Action: "pay"}); err != nil {
		t.Fatal(err)
	}
	n := h.send(a, hub.SendInput{To: []string{"@owner"}, Type: "notice", Title: "done"}).ID
	h.send(a, text("@owner", "just chatting"))
	if got := h.needs(); !slices.Equal(got, []string{"question", "approval", "notice"}) {
		t.Fatalf("needs %v, want log order without plain messages", got)
	}
	expect(t, "dismissing a question", h.Dismiss(q), "conflict")
	expect(t, "dismissing a notice", h.Dismiss(n), "")
	expect(t, "dismissing again", h.Dismiss(n), "")
	expect(t, "unknown message", h.Dismiss("M-99"), "not_found")
	if _, err := h.Reply(hub.Owner, hub.ReplyInput{MessageID: q, Content: "yes"}); err != nil {
		t.Fatal(err)
	}
	if got := h.needs(); !slices.Equal(got, []string{"approval"}) {
		t.Fatalf("needs %v", got)
	}
	mine := h.send(hub.Owner, hub.SendInput{To: []string{a}, Type: "question", Content: "eta?"}).ID
	r, err := h.Reply(a, hub.ReplyInput{MessageID: mine, Content: "noon"})
	if err != nil {
		t.Fatal(err)
	}
	if got := h.needs(); !slices.Equal(got, []string{"approval", "notice"}) {
		t.Fatalf("an answer for the owner is not visible: %v", got)
	}
	expect(t, "dismissing the answer", h.Dismiss(r.ID), "")
}

// Protects isolation: no refusal tells an agent whether a handle it may not reach is in use.
func TestRefusalsDoNotRevealHandles(t *testing.T) {
	h := newHub(t)
	a := h.add("a")
	h.add("taken")
	h.send(a, hub.SendInput{To: []string{"@owner"}, Content: "x", IdempotencyKey: "used"})
	for name, in := range map[string]hub.SendInput{
		"plain":              {Content: "x"},
		"unknown assignment": {Content: "x", AssignmentID: "T-999"},
		"used key":           {Content: "x", IdempotencyKey: "used"},
		"unknown type":       {Type: "x"},
		"two recipients":     {To: []string{"@nobody"}, Content: "x"},
		"original recipient": {To: []string{"@owner"}, Content: "x", IdempotencyKey: "used"},
	} {
		refusal := func(handle string) string {
			probe := in
			probe.To = append([]string{handle}, in.To...)
			_, err := h.Send(a, probe)
			if err == nil {
				t.Fatalf("%s: reached %s", name, handle)
			}
			return strings.ReplaceAll(err.Error(), handle, "@x")
		}
		if taken, free := refusal("@taken"), refusal("@free"); taken != free {
			t.Errorf("%s: %q for a handle in use, %q for a free one", name, taken, free)
		}
	}
}

// ---- retries ----

// Protects retries: what happened to the recipient since does not hide that the first try worked.
func TestRetryAfterTheRecipientChanged(t *testing.T) {
	h := newHub(t)
	a, b, c := h.add("a"), h.add("b"), h.add("c")
	h.allow(a, b, hub.CanAssign)
	h.allow(a, c, hub.CanAssign)
	work := func(to ...string) hub.SendInput {
		return hub.SendInput{To: to, Type: "assignment", Title: "x", IdempotencyKey: "for " + to[0]}
	}
	toB, toC := h.send(a, work("@b")).ID, h.send(a, work("@c")).ID
	expect(t, "remove", h.RemoveAgent(b), "")
	renamed := "d"
	if _, err := h.UpdateAgent(c, hub.AgentInput{Handle: &renamed}); err != nil {
		t.Fatal(err)
	}
	h.add("c")
	h = h.restart()
	seq := h.Seq()
	for to, id := range map[string]string{"@b": toB, "@c": toC} {
		if r, err := h.Send(a, work(to)); err != nil || r.ID != id || !r.Replayed {
			t.Errorf("retry to %s: %+v %v", to, r, err)
		}
	}
	changed := work("@b")
	changed.To = []string{"@d"}
	_, err := h.Send(a, changed)
	expect(t, "same key, other recipient", err, "conflict")
	if h.Seq() != seq {
		t.Fatal("a retry recorded something")
	}
}

// Protects against duplicated work: a retry returns the first ID, even after a restart, and a
// key reused for something else is refused.
func TestIdempotencyKeys(t *testing.T) {
	h := newHub(t)
	a, b := h.add("a"), h.add("b")
	h.allow(a, b, hub.CanAssign)
	h.allow(b, a, hub.CanAssign)
	work := hub.SendInput{To: []string{"@b"}, Type: "assignment", Title: "x", IdempotencyKey: "k1"}
	ask := hub.SendInput{To: []string{"@b"}, Type: "question", Content: "ok?", Options: []string{"y", "n"}, IdempotencyKey: "k2"}
	first, asked := h.send(a, work), h.send(a, ask)
	answer := hub.ReplyInput{MessageID: asked.ID, Content: "y", IdempotencyKey: "k3"}
	answered, err := h.Reply(b, answer)
	if err != nil || first.Replayed {
		t.Fatal(first, err)
	}
	approve := hub.ApprovalInput{Action: "pay", IdempotencyKey: "k4"}
	approval, err := h.RequestApproval(a, approve)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		seq := h.Seq()
		if r := h.send(a, work); r.ID != first.ID || !r.Replayed {
			t.Fatalf("assignment retry %+v", r)
		}
		// The first answer closed the question; the retry must still succeed.
		if r, err := h.Reply(b, answer); err != nil || r.ID != answered.ID || !r.Replayed {
			t.Fatalf("reply retry %+v %v", r, err)
		}
		if r, err := h.RequestApproval(a, approve); err != nil || r.ID != approval.ID {
			t.Fatalf("approval retry %+v %v", r, err)
		}
		changed := work
		changed.Title = "y"
		_, err := h.Send(a, changed)
		expect(t, "same key, other content", err, "conflict")
		_, err = h.RequestApproval(a, hub.ApprovalInput{Action: "x", IdempotencyKey: "k1"})
		expect(t, "same key, other operation", err, "conflict")
		if h.Seq() != seq {
			t.Fatal("a retry recorded something")
		}
		h = h.restart()
	}
	work.To = []string{"@a"}
	if r := h.send(b, work); r.Replayed {
		t.Fatal("one sender's key matched another's")
	}
	work.IdempotencyKey = ""
	_, err = h.Send(b, work)
	expect(t, "agent assignment without a key", err, "invalid")
}

// ---- assignments ----

// Protects role boundaries: who may move an assignment, from where, to what.
func TestAssignmentTransitionsByRole(t *testing.T) {
	const open, closed, failed = "running", "completed", "failed"
	for _, tc := range []struct{ role, from, to, want string }{
		{"assignee", "queued", "received", ""},
		{"assignee", "queued", "completed", ""},
		{"assignee", open, "waiting", ""},
		{"assignee", open, "failed", ""},
		{"assignee", open, "cancelled", ""},
		{"assignee", open, "queued", "invalid"},
		{"assignee", closed, "running", "conflict"},
		{"assignee", closed, "completed", "conflict"},
		{"assignee", failed, "completed", "conflict"},
		{"delegator", open, "cancelled", ""},
		{"delegator", open, "completed", "forbidden"},
		{"delegator", closed, "cancelled", "conflict"},
		{"bystander", open, "cancelled", "not_found"},
		{"bystander", open, "completed", "not_found"},
		{"owner", open, "completed", ""},
		{"owner", open, "cancelled", ""},
		{"owner", open, "queued", "conflict"},
		{"owner", closed, "queued", ""},
		{"owner", closed, "cancelled", "conflict"},
		{"owner", failed, "cancelled", ""},
		{"owner", failed, "completed", "conflict"},
		{"owner", open, "running", "invalid"},
	} {
		t.Run(tc.role+" "+tc.from+" to "+tc.to, func(t *testing.T) {
			h := newHub(t)
			actors := map[string]string{"delegator": h.add("a"), "assignee": h.add("b"), "bystander": h.add("c"), "owner": hub.Owner}
			h.allow(actors["delegator"], actors["assignee"], hub.CanAssign)
			id := h.assign(actors["delegator"], actors["assignee"])
			if tc.from != "queued" {
				if _, err := h.UpdateAssignment(actors["assignee"], hub.AssignmentUpdate{AssignmentID: id, Status: tc.from, Note: "why"}); err != nil {
					t.Fatal(err)
				}
			}
			seq := h.Seq()
			got, err := h.UpdateAssignment(actors[tc.role], hub.AssignmentUpdate{AssignmentID: id, Status: tc.to, Note: "why"})
			expect(t, "update", err, tc.want)
			if tc.want != "" && h.Seq() != seq {
				t.Fatal("a refused update was recorded")
			}
			if tc.want == "" && tc.role != "delegator" && got.Status != tc.to {
				t.Fatalf("status %s", got.Status)
			}
			if seq = h.Seq(); tc.want == "" && tc.role == "assignee" {
				_, err := h.UpdateAssignment(actors[tc.role], hub.AssignmentUpdate{AssignmentID: id, Status: tc.to, Note: "why"})
				want := ""
				if hub.Final(tc.to) {
					want = "conflict"
				}
				if expect(t, "repeat", err, want); h.Seq() != seq {
					t.Fatal("a repeated update was recorded twice")
				}
			}
		})
	}
}

// Protects the difference between asking to stop and having stopped.
func TestCancelIsARequestUntilTheAssigneeStops(t *testing.T) {
	h := newHub(t)
	a, b := h.add("a"), h.add("b")
	h.allow(a, b, hub.CanAssign)
	id := h.assign(a, b)
	update := func(actor, status string) hub.Assignment {
		t.Helper()
		got, err := h.UpdateAssignment(actor, hub.AssignmentUpdate{AssignmentID: id, Status: status})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	update(b, "running")
	if len(h.items(a)) != 0 {
		t.Fatal("starting without a note is not news")
	}
	if got := update(a, "cancelled"); got.Status != "running" || !got.CancelRequested {
		t.Fatalf("a request must not claim the work stopped: %+v", got)
	}
	if got := h.last(b); got.Kind != "cancel_request" || !got.Assignment.CancelRequested {
		t.Fatalf("assignee was not told: %+v", got)
	}
	seq := h.Seq()
	if update(a, "cancelled"); h.Seq() != seq {
		t.Fatal("asking twice told the assignee twice")
	}
	if _, err := h.UpdateAssignment(b, hub.AssignmentUpdate{AssignmentID: id, Status: "cancelled", Note: "half done", Result: "draft"}); err != nil {
		t.Fatal(err)
	}
	if got := h.last(a); got.Kind != "assignment_update" || got.Assignment.Status != "cancelled" {
		t.Fatalf("delegator was not told: %+v", got)
	}
	if got := update(hub.Owner, "queued"); got.CancelRequested || got.Note != nil || got.Result != nil {
		t.Fatal("a reopened assignment kept its old request, note or result")
	}
	if h.last(a).Assignment.Status != "queued" || h.last(b).Assignment.Status != "queued" {
		t.Fatal("both sides must hear about the owner's change")
	}
}

// Protects reporting: blocked and failed work explains itself, and reaches the owner only if theirs.
func TestBlockedWorkNeedsANoteAndReachesWhoeverGaveIt(t *testing.T) {
	h := newHub(t)
	a, b := h.add("a"), h.add("b")
	h.allow(a, b, hub.CanAssign)
	delegated, owned := h.assign(a, b), h.assign(hub.Owner, b)
	for _, status := range []string{"waiting", "failed"} {
		_, err := h.UpdateAssignment(b, hub.AssignmentUpdate{AssignmentID: owned, Status: status})
		expect(t, status+" without a note", err, "invalid")
		for _, id := range []string{delegated, owned} {
			if _, err := h.UpdateAssignment(b, hub.AssignmentUpdate{AssignmentID: id, Status: status, Note: "no access"}); err != nil {
				t.Fatal(err)
			}
		}
		if got := h.needs(); !slices.Equal(got, []string{"assignment." + status}) {
			t.Fatalf("needs %v", got)
		}
		if got := h.last(a); got.Content != status+": no access" {
			t.Fatalf("delegator reads %q", got.Content)
		}
	}
	if _, err := h.UpdateAssignment(hub.Owner, hub.AssignmentUpdate{AssignmentID: owned, Status: "queued"}); err != nil {
		t.Fatal(err)
	}
	if got := h.needs(); len(got) != 0 {
		t.Fatalf("reopened work still needs the owner: %v", got)
	}
	mine, given, _, err := h.Open(b)
	if err != nil || len(mine) != 1 || mine[0].ID != owned || len(given) != 0 {
		t.Fatalf("open work %+v %+v %v", mine, given, err)
	}
}

// ---- approvals ----

// Protects consent: one decision, by the owner, before it expires.
func TestApprovalsExpireAndAreDecidedOnce(t *testing.T) {
	h := newHub(t)
	a := h.add("a")
	p, err := h.RequestApproval(a, hub.ApprovalInput{Action: "send email", Detail: "to Bob", TTLMinutes: 5})
	if err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(6 * time.Minute)
	if len(h.Snapshot(later).NeedsYou) != 0 {
		t.Fatal("an expired approval still needs the owner")
	}
	_, err = h.DecideApproval(p.ID, "approve", func() time.Time { return later })
	expect(t, "expired", err, "expired")
	_, err = h.DecideApproval(p.ID, "maybe", time.Now)
	expect(t, "neither yes nor no", err, "invalid")
	_, err = h.DecideApproval(p.ID, "deny", time.Now)
	expect(t, "deny", err, "")
	_, err = h.DecideApproval(p.ID, "approve", time.Now)
	expect(t, "deciding twice", err, "conflict")
	if got := h.last(a); got.Kind != "decision" || got.Content != "deny" || got.ApprovalID != p.ID || got.Action != "send email" || got.Detail != "to Bob" {
		t.Fatalf("decision %+v", got)
	}
}

// ---- inbox ----

// Protects delivery: paging loses nothing, acks are private and repeatable, and a session
// without a cursor finds what is still unacknowledged.
func TestInboxPagesAndAcks(t *testing.T) {
	h := newHub(t)
	a, b := h.add("a"), h.add("b")
	for i := range 5 {
		h.send(hub.Owner, text(a, fmt.Sprint("a", i)))
		h.send(hub.Owner, text(b, fmt.Sprint("b", i)))
	}
	var seen []int64
	cursor := new(int64)
	for {
		page, err := h.Inbox(a, cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range page.Items {
			seen = append(seen, it.Seq)
		}
		cursor = &page.Cursor
		if !page.HasMore {
			break
		}
	}
	if len(seen) != 5 || *cursor != h.Seq() {
		t.Fatalf("paged %v, cursor %d of %d", seen, *cursor, h.Seq())
	}
	foreign := h.items(b)[0].Seq
	if n, err := h.Ack(a, []int64{seen[0], seen[0], seen[3], foreign, 9999}); n != 2 || err != nil {
		t.Fatalf("acked %d %v", n, err)
	}
	before := h.Seq()
	if n, _ := h.Ack(a, []int64{seen[0], foreign}); n != 0 || h.Seq() != before {
		t.Fatal("repeating an ack recorded something")
	}
	if page, _ := h.Inbox(b, nil, 10); page.Unacked != 5 {
		t.Fatal("an ack reached another inbox")
	}
	page, _ := h.Inbox(a, nil, 2)
	if len(page.Items) != 2 || page.Items[0].Seq != seen[1] || page.Items[1].Seq != seen[2] || !page.HasMore || page.Unacked != 3 {
		t.Fatalf("fresh session reads %+v", page)
	}
	if n, unacked, _ := h.Newest(a); n.Seq != seen[4] || unacked != 3 {
		t.Fatalf("newest %+v %d", n, unacked)
	}
}

// ---- agents ----

// Protects addressing: handles are unique among active agents, and references follow the ID.
func TestHandles(t *testing.T) {
	h := newHub(t)
	a := h.add("Muse Bot!")
	if got, _ := h.Agent(a); got.Handle != "muse-bot" {
		t.Fatalf("derived handle %q", got.Handle)
	}
	if got, _ := h.Agent(h.add("muse bot")); got.Handle != "muse-bot-2" {
		t.Fatalf("second agent with that name got %q", got.Handle)
	}
	for name, want := range map[string]string{"妙思": "agent", "owner": "owner-2", "All": "all-2"} {
		if got, _ := h.Agent(h.add(name)); got.Handle != want {
			t.Errorf("%s got %q, want %q", name, got.Handle, want)
		}
	}
	set := func(id, handle string) error {
		_, err := h.UpdateAgent(id, hub.AgentInput{Handle: &handle})
		return err
	}
	for handle, want := range map[string]string{"owner": "invalid", "ALL": "invalid", "a b": "invalid", "": "invalid", "@Muse-Bot-2": "conflict"} {
		expect(t, "handle "+handle, set(a, handle), want)
	}
	h.send(hub.Owner, text("@MUSE-BOT", "before"))
	expect(t, "rename", set(a, "@Muse"), "")
	if h.last(a).Content != "before" {
		t.Fatal("rename lost history")
	}
	_, err := h.Send(hub.Owner, text("@muse-bot", "x"))
	expect(t, "old handle", err, "not_found")
	if err := h.RemoveAgent("@muse"); err != nil {
		t.Fatal(err)
	}
	h = h.restart()
	next := h.add("muse")
	if got, _ := h.Agent("@muse"); got.ID != next || next == a || len(h.items(next)) != 0 {
		t.Fatal("a reused handle inherited its former agent")
	}
}

// Protects against inheritance: a removed agent's tokens, work, contacts and keys end with it.
func TestRemovedAgentLeavesNothingToItsNamesake(t *testing.T) {
	h := newHub(t)
	name := "same"
	old, token, err := h.AddAgent(hub.AgentInput{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	friend := h.add("friend")
	h.allow(friend, old.ID, hub.CanAssign)
	id := h.assign(friend, old.ID)
	note := hub.SendInput{To: []string{"@owner"}, Type: "notice", Title: "x", IdempotencyKey: "k"}
	first := h.send(old.ID, note)
	oldSeq := h.items(old.ID)[0].Seq
	if err := h.RemoveAgent(old.ID); err != nil {
		t.Fatal(err)
	}
	next := h.add("same")
	_, err = h.Send(old.ID, text("@owner", "x"))
	expect(t, "removed agent writes", err, "not_found")
	_, err = h.Inbox(old.ID, nil, 1)
	expect(t, "removed agent reads", err, "not_found")
	expect(t, "side effects for a removed agent", h.WhileLive(old.ID, func(*sql.Tx) error { t.Error("ran"); return nil }), "not_found")
	if _, ok := h.Authenticate(token); ok {
		t.Fatal("old token works")
	}
	_, err = h.Assignment(next, id)
	expect(t, "old assignment", err, "not_found")
	_, err = h.Send(friend, text("@same", "x"))
	expect(t, "contact moved to the namesake", err, "not_found")
	if n, _ := h.Ack(next, []int64{oldSeq}); n != 0 {
		t.Fatal("acked the former agent's item")
	}
	if r := h.send(next, note); r.Replayed || r.ID == first.ID {
		t.Fatal("inherited an idempotency key")
	}
}

// Protects delegated work: removing its assignee fails it once and tells whoever gave it.
func TestRemovalFailsUnfinishedWork(t *testing.T) {
	h := newHub(t)
	a, b, c := h.add("a"), h.add("b"), h.add("c")
	h.allow(a, b, hub.CanAssign)
	h.allow(b, c, hub.CanAssign)
	give := func(from, key string) string {
		return h.send(from, hub.SendInput{To: []string{b}, Type: "assignment", Title: key, IdempotencyKey: key}).ID
	}
	update := func(actor, id, status string) error {
		_, err := h.UpdateAssignment(actor, hub.AssignmentUpdate{AssignmentID: id, Status: status, Note: "why"})
		return err
	}
	queued, waiting, done, owned, given := give(a, "queued"), give(a, "waiting"), give(a, "done"), give(hub.Owner, "owned"), h.assign(b, c)
	for id, status := range map[string]string{waiting: "waiting", done: "completed"} {
		expect(t, status, update(b, id, status), "")
	}
	expect(t, "ask to cancel", update(a, waiting, "cancelled"), "")
	before := len(h.items(a))
	for _, id := range []string{a, b, c} {
		if _, err := h.DB().Exec(`INSERT INTO event_sub(id,agent,name,url,secret,expires_at) VALUES ($1,$1,'inbox.message','url','secret',$2)`, id, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	expect(t, "remove", h.RemoveAgent(b), "")
	seq := h.Seq()
	expect(t, "remove again", h.RemoveAgent(b), "not_found")
	expect(t, "late report", update(b, queued, "completed"), "not_found")
	expect(t, "reopen work nobody can do", update(hub.Owner, queued, "queued"), "conflict")
	if h.Seq() != seq {
		t.Fatal("a refused command was recorded")
	}
	var total, delegator int
	if err := h.DB().QueryRow("SELECT count(*),count(*) FILTER (WHERE sub=$1) FROM delivery", a).Scan(&total, &delegator); err != nil || total != 2 || delegator != 2 {
		t.Fatalf("deliveries=%d for delegator=%d err=%v", total, delegator, err)
	}
	check := func() {
		t.Helper()
		for id, want := range map[string]string{queued: "failed", waiting: "failed", done: "completed", owned: "failed", given: "queued"} {
			if got, err := h.Assignment(hub.Owner, id); err != nil || got.Status != want {
				t.Errorf("%s is %q, want %q (%v)", id, got.Status, want, err)
			}
		}
		news := h.items(a)[before:]
		if len(news) != 2 || news[0].Assignment.ID != queued || news[1].Assignment.ID != waiting {
			t.Fatalf("delegator reads %+v", news)
		}
		for _, item := range news {
			if item.Kind != "assignment_update" || item.Content != "failed: the agent doing this work was removed" {
				t.Errorf("delegator reads %+v", item)
			}
		}
		if got := h.needs(); !slices.Equal(got, []string{"assignment.failed"}) {
			t.Errorf("needs %v", got)
		}
		if _, open, _, err := h.Open(a); err != nil || len(open) != 0 {
			t.Errorf("delegator still waits for %+v %v", open, err)
		}
	}
	check()
	h = h.restart()
	if check(); h.Seq() != seq {
		t.Fatal("a restart recorded something")
	}
}

// Protects the owner's list: removing an agent ends the questions nobody could answer any more, and
// everything else it left there can still be cleared.
func TestRemovalLeavesNothingStuckWithTheOwner(t *testing.T) {
	h := newHub(t)
	a, b := h.add("a"), h.add("b")
	ask := func(from, content string) string {
		return h.send(from, hub.SendInput{To: []string{"@owner"}, Type: "question", Content: content}).ID
	}
	answered, open, other := ask(b, "answered"), ask(b, "open"), ask(a, "other")
	if _, err := h.Reply(hub.Owner, hub.ReplyInput{MessageID: answered, Content: "yes"}); err != nil {
		t.Fatal(err)
	}
	notice := h.send(b, hub.SendInput{To: []string{"@owner"}, Type: "notice", Title: "done"}).ID
	approval, err := h.RequestApproval(b, hub.ApprovalInput{Action: "pay"})
	if err != nil {
		t.Fatal(err)
	}
	work := h.assign(hub.Owner, b)
	if _, err := h.UpdateAssignment(b, hub.AssignmentUpdate{AssignmentID: work, Status: "waiting", Note: "why"}); err != nil {
		t.Fatal(err)
	}
	expect(t, "remove", h.RemoveAgent(b), "")
	for range 2 {
		if got := h.needs(); !slices.Equal(got, []string{"question", "notice", "approval", "assignment.failed"}) || h.Snapshot(time.Now()).NeedsYou[0].ID != other {
			t.Fatalf("needs %v", got)
		}
		for _, m := range h.Snapshot(time.Now()).Messages {
			if m.Dismissed != (m.ID == open) {
				t.Errorf("%s dismissed: %v", m.ID, m.Dismissed)
			}
		}
		h = h.restart()
	}
	seq := h.Seq()
	expect(t, "dismissing the ended question", h.Dismiss(open), "")
	if h.Seq() != seq {
		t.Fatal("ended a question twice")
	}
	expect(t, "notice", h.Dismiss(notice), "")
	_, err = h.DecideApproval(approval.ID, "deny", time.Now)
	expect(t, "approval", err, "")
	_, err = h.UpdateAssignment(hub.Owner, hub.AssignmentUpdate{AssignmentID: work, Status: "cancelled"})
	expect(t, "failed work", err, "")
	if got := h.needs(); !slices.Equal(got, []string{"question"}) {
		t.Fatalf("needs %v", got)
	}
}

// Protects against a half-done removal: the agent and its work change together or not at all.
func TestRemovalIsAtomic(t *testing.T) {
	h := newHub(t)
	a, b := h.add("a"), h.add("b")
	h.allow(a, b, hub.CanAssign)
	id := h.assign(a, b)
	if _, err := h.store.DB().Exec(`ALTER TABLE event ADD CHECK (type <> 'assignment.updated')`); err != nil {
		t.Fatal(err)
	}
	if err := h.RemoveAgent(b); err == nil {
		t.Fatal("removed an agent without failing its work")
	}
	for range 2 {
		if _, err := h.Agent(b); err != nil {
			t.Fatal(err)
		}
		if got, err := h.Assignment(a, id); err != nil || got.Status != "queued" || len(h.items(a)) != 0 {
			t.Fatalf("%+v %v", got, err)
		}
		h = h.restart()
	}
}

// Protects the final status: when finishing and removals race, one outcome and one item remain.
func TestRemovalRacesWithCompletion(t *testing.T) {
	h := newHub(t)
	a := h.add("a")
	outcomes := map[string]string{}
	for i := range 8 {
		b := h.add(fmt.Sprintf("b%d", i))
		h.allow(a, b, hub.CanAssign)
		id, before := h.assign(a, b), len(h.items(a))
		var completed error
		removed := make([]error, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			<-start
			_, completed = h.UpdateAssignment(b, hub.AssignmentUpdate{AssignmentID: id, Status: "completed"})
		})
		for n := range removed {
			wg.Go(func() { <-start; removed[n] = h.RemoveAgent(b) })
		}
		close(start)
		wg.Wait()

		if (removed[0] == nil) == (removed[1] == nil) {
			t.Fatalf("removals: %v", removed)
		}
		got, err := h.Assignment(a, id)
		if err != nil || (got.Status != "completed" && got.Status != "failed") {
			t.Fatalf("%+v %v", got, err)
		}
		if completed == nil && got.Status != "completed" {
			t.Fatalf("a recorded completion became %s", got.Status)
		}
		if news := h.items(a)[before:]; len(news) != 1 || news[0].Content != "completed" && news[0].Assignment.Status != "failed" {
			t.Fatalf("delegator reads %+v", news)
		}
		outcomes[id] = got.Status
	}
	t.Log(outcomes)
	items := len(h.items(a))
	h = h.restart()
	for id, want := range outcomes {
		if got, err := h.Assignment(a, id); err != nil || got.Status != want {
			t.Fatalf("after a restart %s is %s, want %s (%v)", id, got.Status, want, err)
		}
	}
	if len(h.items(a)) != items {
		t.Fatal("a restart changed the inbox")
	}
}

// Protects credentials: rotation ends the old token at once, across restarts.
func TestTokensRotate(t *testing.T) {
	h := newHub(t)
	name := "a"
	a, token, err := h.AddAgent(hub.AgentInput{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	next, err := h.RotateToken("@a")
	if err != nil {
		t.Fatal(err)
	}
	h = h.restart()
	if _, ok := h.Authenticate(token); ok {
		t.Fatal("old token works")
	}
	if got, ok := h.Authenticate(next); !ok || got.ID != a.ID {
		t.Fatal("new token does not work")
	}
}

// Protects secrets: wake credentials never enter the log, and go when the config or agent goes.
func TestWakeSecretsStayOutOfTheLog(t *testing.T) {
	h := newHub(t)
	a := h.add("duet")
	count := func(query string) (n int) {
		t.Helper()
		if err := h.store.DB().QueryRow(query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	wake := func(w hub.Wake) {
		t.Helper()
		if _, err := h.UpdateAgent(a, hub.AgentInput{Wake: &w}); err != nil {
			t.Fatal(err)
		}
	}
	wake(hub.Wake{Type: "claude_routine", RoutineID: "trig_1", Token: "secret-a"})
	wake(hub.Wake{Type: "webhook", URL: "https://x.example/w", Bearer: "secret-b"})
	if n := count("SELECT COUNT(*) FROM event WHERE data::text LIKE '%secret-%'"); n != 0 {
		t.Fatalf("%d events hold secrets", n)
	}
	h = h.restart()
	if got, _ := h.Agent(a); got.Wake.Bearer != "secret-b" || got.Wake.Token != "" {
		t.Fatalf("restored wake %+v", got.Wake)
	}
	wake(hub.Wake{Type: "none"})
	if n := count("SELECT COUNT(*) FROM wake_secret"); n != 0 {
		t.Fatal("a wake without secrets kept some")
	}
	wake(hub.Wake{Type: "webhook", URL: "https://x.example/w", Bearer: "secret-c"})
	if err := h.RemoveAgent(a); err != nil {
		t.Fatal(err)
	}
	if n := count("SELECT COUNT(*) FROM wake_secret"); n != 0 {
		t.Fatal("a removed agent left secrets")
	}
}

// Protects the log from malformed input: nothing refused is recorded.
func TestInvalidInputIsRefused(t *testing.T) {
	h := newHub(t)
	a := h.add("a")
	long := strings.Repeat("字", 201)
	empty, bad := "", "x"
	send := func(in hub.SendInput) error {
		in.To = []string{a}
		_, err := h.Send(hub.Owner, in)
		return err
	}
	create := func(in hub.AgentInput) error { _, _, err := h.AddAgent(in); return err }
	seq := h.Seq()
	for what, err := range map[string]error{
		"no name":               create(hub.AgentInput{}),
		"empty name":            create(hub.AgentInput{Name: &empty}),
		"unknown wake":          create(hub.AgentInput{Name: &bad, Wake: &hub.Wake{Type: "pigeon"}}),
		"ftp webhook":           create(hub.AgentInput{Name: &bad, Wake: &hub.Wake{Type: "webhook", URL: "ftp://x"}}),
		"unknown type":          send(hub.SendInput{Type: "task", Content: "x"}),
		"reply through send":    send(hub.SendInput{Type: "reply", Content: "x"}),
		"empty message":         send(hub.SendInput{Content: " "}),
		"untitled notice":       send(hub.SendInput{Type: "notice", Content: "x"}),
		"untitled assignment":   send(hub.SendInput{Type: "assignment", Content: "x"}),
		"long title":            send(hub.SendInput{Type: "assignment", Title: long}),
		"one option":            send(hub.SendInput{Type: "question", Content: "x", Options: []string{"a"}}),
		"options on a message":  send(hub.SendInput{Content: "x", Options: []string{"a", "b"}}),
		"NUL":                   send(hub.SendInput{Content: "a\x00b"}),
		"script url":            send(hub.SendInput{Content: "x", URL: "javascript:x"}),
		"assignment about work": send(hub.SendInput{Type: "assignment", Title: "x", AssignmentID: h.assignOnce(a)}),
	} {
		expect(t, what, err, "invalid")
	}
	if h.Seq() != seq+1 { // assignOnce
		t.Fatal("refused input was recorded")
	}
	_, err := h.Send(hub.Owner, hub.SendInput{Content: "x"})
	expect(t, "no recipient", err, "invalid")
	_, err = h.UpdateAgent(a, hub.AgentInput{Contacts: map[string]string{"@a": hub.CanMessage}})
	expect(t, "itself as a contact", err, "not_found")
}

func (f *fixture) assignOnce(to string) string { return f.assign(hub.Owner, to) }

// ---- concurrency ----

// Protects latency: a slow disk delays writers, not readers.
func TestReadsDoNotWaitForACommit(t *testing.T) {
	h := newHub(t)
	a := h.add("a")
	tx, err := store.Begin(t.Context(), h.store.DB())
	if err != nil {
		t.Fatal(err)
	}
	sent := make(chan error, 1)
	go func() { _, err := h.Send(hub.Owner, text(a, "x")); sent <- err }()
	time.Sleep(20 * time.Millisecond)
	read := make(chan int, 1)
	go func() {
		page, _ := h.Inbox(a, nil, 10)
		h.Snapshot(time.Now())
		read <- page.Unacked
	}()
	select {
	case n := <-read:
		if n != 0 {
			t.Error("read an uncommitted message")
		}
	case <-time.After(5 * time.Second):
		t.Error("a read waited for a commit")
	}
	_ = tx.Rollback()
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
}

// Protects the write path: concurrent commands get distinct IDs, and one key creates one record.
func TestConcurrentWritesSerialize(t *testing.T) {
	h := newHub(t)
	a := h.add("a")
	var wg sync.WaitGroup
	ids := make(chan string, 40)
	for i := range 40 {
		wg.Go(func() {
			in := text("@owner", "x")
			if i%2 == 0 {
				in.IdempotencyKey = "same"
			}
			r, err := h.Send(a, in)
			if err != nil {
				t.Error(err)
			}
			ids <- r.ID
		})
	}
	wg.Wait()
	close(ids)
	distinct := map[string]bool{}
	for id := range ids {
		distinct[id] = true
	}
	if len(distinct) != 21 || len(h.Snapshot(time.Now()).Messages) != 21 {
		t.Fatalf("%d distinct IDs, want 21", len(distinct))
	}
}
