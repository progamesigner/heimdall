package hub

import (
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/progamesigner/heimdall/internal/store"
	"github.com/progamesigner/heimdall/internal/testpg"
)

// Live and replayed state must agree for every event type.
func TestReplayRebuildsTheLiveState(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(testpg.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	h, err := New(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	add := func(name string, wake *Wake) string {
		a, _, err := h.AddAgent(AgentInput{Name: &name, Wake: wake, Capabilities: &[]string{"review"}})
		must(err)
		return a.ID
	}
	a := add("a", &Wake{Type: "webhook", URL: "https://a.example", Bearer: "s"})
	b := add("b", nil)
	gone := add("gone", &Wake{Type: "webhook", URL: "https://g.example", Bearer: "s"})
	rename := "renamed"
	_, err = h.UpdateAgent(a, AgentInput{Handle: &rename, Description: &rename, Contacts: map[string]string{b: CanAssign, gone: CanAssign}})
	must(err)
	_, err = h.RotateToken(b)
	must(err)
	work, err := h.Send(a, SendInput{To: []string{"@b"}, Type: "assignment", Title: "x", IdempotencyKey: "k"})
	must(err)
	_, err = h.UpdateAssignment(b, AssignmentUpdate{AssignmentID: work.ID, Status: "waiting", Note: "n"})
	must(err)
	_, err = h.UpdateAssignment(a, AssignmentUpdate{AssignmentID: work.ID, Status: "cancelled"})
	must(err)
	q, err := h.Send(b, SendInput{To: []string{"@owner"}, Type: "question", Content: "q", Options: []string{"y", "n"}, AssignmentID: work.ID})
	must(err)
	_, err = h.Reply(Owner, ReplyInput{MessageID: q.ID, Content: "y"})
	must(err)
	n, err := h.Send(b, SendInput{To: []string{"@owner"}, Type: "notice", Title: "n", URL: "https://x.example"})
	must(err)
	must(h.Dismiss(n.ID))
	p, err := h.RequestApproval(b, ApprovalInput{Action: "x", IdempotencyKey: "k"})
	must(err)
	_, err = h.DecideApproval(p.ID, "approve", time.Now())
	must(err)
	page, err := h.Inbox(b, nil, 10)
	must(err)
	_, err = h.Ack(b, []int64{page.Items[0].Seq})
	must(err)
	h.RecordWake(a, "webhook", true, "HTTP 204", nil)
	_, err = h.Send(a, SendInput{To: []string{gone}, Type: "assignment", Title: "y", IdempotencyKey: "gone"})
	must(err)
	_, err = h.Send(gone, SendInput{To: []string{"@owner"}, Type: "question", Content: "still there?"})
	must(err)
	must(h.RemoveAgent(gone))

	types := map[string]bool{}
	must(store.Replay(ctx, st.DB(), 0, func(e store.Event) error { types[e.Type] = true; return nil }))
	if len(types) != 12 {
		t.Fatalf("the script covers %d event types: %v", len(types), types)
	}
	again, err := New(ctx, st)
	must(err)
	if !reflect.DeepEqual(h.state, again.state) {
		t.Fatalf("live and replayed state differ:\n%+v\n%+v", h.state, again.state)
	}
}

// Protects the owner's view: it stays bounded without dropping an old question that still waits.
func TestSnapshotWindow(t *testing.T) {
	s := newState()
	for i := 1; i <= 250; i++ {
		// The clock runs backwards here; order must follow the log.
		at := time.Unix(int64(1000-i), 0)
		s.apply(Ev{Seq: int64(2 * i), At: at, Type: "message.sent", Actor: "a", D: Data{ID: "M-" + strconv.Itoa(i), Kind: "question", To: []string{Owner}, Content: "?"}})
		s.apply(Ev{Seq: int64(1000 + i), At: at, Type: "message.sent", Actor: "a", D: Data{ID: "M-" + strconv.Itoa(1000+i), Kind: "message", To: []string{"b"}, Content: "between agents"}})
		s.apply(Ev{Seq: int64(2*i + 1), At: at, Type: "assignment.created", Actor: Owner, D: Data{ID: "T-" + strconv.Itoa(i), To: []string{"a"}}})
	}
	h := &Hub{state: s}
	view := h.Snapshot(time.Time{})
	if m := view.Messages; len(m) != 150 || m[0].ID != "M-1250" || m[1].ID != "M-250" || m[99].ID != "M-201" || m[100].ID != "M-200" || m[149].ID != "M-151" {
		t.Fatalf("%d messages", len(view.Messages))
	}
	if len(view.NeedsYou) != 250 || view.NeedsYou[0].ID != "M-1" {
		t.Fatal("an old question was dropped")
	}
	for i, id := range []string{"T-1", "T-250", "T-100", "T-1"} {
		s.apply(Ev{Seq: int64(600 + i), Type: "assignment.updated", Actor: "a", D: Data{ID: id, Status: "running"}})
	}
	view = h.Snapshot(time.Time{})
	got := map[string]bool{}
	for _, a := range view.Assignments {
		got[a.ID] = true
	}
	if len(view.Assignments) != 200 || len(got) != 200 || view.Assignments[0].ID != "T-1" || view.Assignments[1].ID != "T-100" || got["T-51"] {
		t.Fatalf("window: %d assignments, %d distinct, newest %s", len(view.Assignments), len(got), view.Assignments[0].ID)
	}
}

// The benchmarks repeat the event sequences of their predecessors, so results stay comparable.

func BenchmarkInboxFor(b *testing.B) {
	h := &Hub{state: newState()}
	h.state.apply(Ev{Seq: 1, Type: "agent.added", Actor: Owner, D: Data{ID: "a", Name: "a", Wake: &Wake{Type: "none"}}})
	var ack []int64
	for i := int64(2); i <= 10001; i++ {
		h.state.apply(Ev{Seq: i, Type: "message.sent", Actor: Owner, D: Data{ID: "M-" + strconv.FormatInt(i, 10), To: []string{"a"}, Kind: "message", Content: "Project status"}})
		if i <= 9991 {
			ack = append(ack, i)
		}
	}
	h.state.apply(Ev{Seq: 10002, Type: "inbox.acked", Actor: "a", D: Data{Seqs: ack}})
	for _, after := range []int64{0, 9991, 10001, -1} {
		name, cursor, want := "after_"+strconv.FormatInt(after, 10), &after, min(50, int(10001-after))
		if after < 0 {
			name, cursor, want = "fresh_session", nil, 10
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				page, err := h.Inbox("a", cursor, 50)
				if err != nil || page.Unacked != 10 || len(page.Items) != want {
					b.Fatal(len(page.Items), page.Unacked, err)
				}
			}
		})
	}
}

func BenchmarkSnapshot(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			h := &Hub{state: newState()}
			for i := 1; i <= n; i++ {
				id, at := strconv.Itoa(i), time.Unix(int64(i), 0)
				h.state.apply(Ev{Seq: int64(2*i - 1), Type: "message.sent", Actor: "a", At: at, D: Data{ID: "M-" + id, Kind: "message", To: []string{Owner}, Content: "Project status"}})
				h.state.apply(Ev{Seq: int64(2 * i), Type: "assignment.created", Actor: Owner, At: at, D: Data{ID: "T-" + id, To: []string{"a"}, Title: "Review"}})
			}
			b.ReportAllocs()
			for b.Loop() {
				if v := h.Snapshot(time.Time{}); len(v.Assignments) != min(n, 200) || len(v.Messages) != 100 {
					b.Fatal("incomplete snapshot")
				}
			}
		})
	}
}

func workLog(n int) []Ev {
	events := []Ev{{Type: "agent.added", Actor: Owner, D: Data{ID: "a", Name: "a", Wake: &Wake{Type: "none"}}}}
	for i := 1; i <= 10000; i++ {
		id := "T-" + strconv.Itoa(i)
		events = append(events, Ev{Type: "assignment.created", Actor: Owner, D: Data{ID: id, To: []string{"a"}, Title: "Review"}})
		if i <= n {
			events = append(events, Ev{Type: "assignment.updated", Actor: "a", D: Data{ID: id, Status: "completed"}})
		}
	}
	for i := range events {
		events[i].Seq, events[i].At = int64(i+1), time.Unix(int64(i), 0)
	}
	return events
}

func BenchmarkReplay(b *testing.B) {
	events := workLog(10000)
	b.ReportAllocs()
	for b.Loop() {
		s := newState()
		for _, e := range events {
			s.apply(e)
		}
		if len(s.assignments) != 10000 || s.unacked("a") != 10000 {
			b.Fatal("incomplete replay")
		}
	}
}

func BenchmarkStatusFor(b *testing.B) {
	h := &Hub{state: newState()}
	for _, e := range workLog(9990) {
		h.state.apply(e)
	}
	for b.Loop() {
		mine, _, n, err := h.Open("a")
		if err != nil || n != 10000 || len(mine) != 10 || mine[0].ID != "T-9991" {
			b.Fatal(len(mine), n, err)
		}
	}
}
