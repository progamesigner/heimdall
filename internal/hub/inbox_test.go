package hub

import (
	"math"
	"strconv"
	"testing"
)

func TestInboxCursorAndAcknowledgments(t *testing.T) {
	s := newState()
	for i, to := range []string{"a", "b", "a", "a"} {
		s.apply(Ev{Seq: int64(i + 1), Type: "task.created", Actor: Owner, D: Data{ID: s.nextID("T"), To: to}})
	}
	s.apply(Ev{Seq: 5, Type: "inbox.acked", Actor: "a", D: Data{Seqs: []int64{1, 1, 2, 4, 99}}})
	if s.unacked("a") != 1 || s.unacked("b") != 1 {
		t.Fatal("duplicate or foreign acknowledgments changed unread counts")
	}
	for _, tc := range []struct {
		after int64
		limit int
		want  []int64
	}{
		{-1, 1, []int64{1}},
		{1, 10, []int64{3, 4}},
		{2, 1, []int64{3}},
		{3, 0, nil},
		{3, -1, nil},
		{math.MaxInt64, 10, nil},
	} {
		got := s.inbox("a", tc.after, tc.limit)
		if len(got) != len(tc.want) || (got == nil) != (tc.want == nil) {
			t.Fatalf("%+v: got %+v", tc, got)
		}
		for i, seq := range tc.want {
			if got[i].Seq != seq || got[i].Acked != (seq != 3) {
				t.Fatalf("%+v: got %+v", tc, got)
			}
		}
	}
}

func BenchmarkInboxFor(b *testing.B) {
	h := &Hub{state: newState()}
	h.state.apply(Ev{Seq: 1, Type: "resident.added", Actor: Owner, D: Data{ID: "a", Wake: &Wake{Type: "none"}}})
	r := *h.state.Residents["a"]
	var ack []int64
	for i := int64(2); i <= 10001; i++ {
		h.state.apply(Ev{Seq: i, Type: "message.sent", Actor: Owner, D: Data{ID: "M-" + strconv.FormatInt(i, 10), To: r.ID, Text: "Project status"}})
		if i <= 9991 {
			ack = append(ack, i)
		}
	}
	h.state.apply(Ev{Seq: 10002, Type: "inbox.acked", Actor: r.ID, D: Data{Seqs: ack}})
	for _, after := range []int64{0, 9991, 10001} {
		b.Run("after_"+strconv.FormatInt(after, 10), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				items, n, err := h.InboxFor(r, after, 50)
				if err != nil || n != 10 || len(items) != min(50, int(10001-after)) {
					b.Fatalf("items=%d unread=%d err=%v", len(items), n, err)
				}
			}
		})
	}
}

func TestInboxReadsCurrentTaskAndAckState(t *testing.T) {
	s := newState()
	s.apply(Ev{Seq: 1, Type: "resident.added", Actor: Owner, D: Data{ID: "a", Wake: &Wake{Type: "none"}}})
	s.apply(Ev{Seq: 2, Type: "task.created", Actor: Owner, D: Data{ID: "T-1", To: "a"}})
	s.apply(Ev{Seq: 3, Type: "message.sent", Actor: Owner, D: Data{ID: "M-1", To: "a", TaskID: "T-1"}})
	before := s.inbox("a", 2, 1)[0]
	s.apply(Ev{Seq: 4, Type: "task.status", Actor: "a", D: Data{ID: "T-1", Status: "completed"}})
	s.apply(Ev{Seq: 5, Type: "inbox.acked", Actor: "a", D: Data{Seqs: []int64{3}}})
	after := s.inbox("a", 2, 1)[0]
	if before.Acked || before.Task == nil || before.Task.Status != "queued" || !after.Acked || after.Task == nil || after.Task.Status != "completed" {
		t.Fatalf("before=%+v after=%+v", before, after)
	}
}
