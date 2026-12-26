package hub

import (
	"strconv"
	"testing"
	"time"
)

func BenchmarkSnapshot(b *testing.B) {
	for _, n := range []int{100, 10000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			h := &Hub{state: newState()}
			now := time.Unix(0, 0)
			for i := 1; i <= n; i++ {
				id := strconv.Itoa(i)
				at := now.Add(time.Duration(i) * time.Second)
				h.state.apply(Ev{Seq: int64(2*i - 1), Type: "message.sent", Actor: "a", At: at, D: Data{ID: "M-" + id, To: Owner, Text: "Project status"}})
				h.state.apply(Ev{Seq: int64(2 * i), Type: "task.created", Actor: Owner, At: at, D: Data{ID: "T-" + id, To: "a", Title: "Review"}})
			}
			b.ReportAllocs()
			for b.Loop() {
				s := h.Snapshot(now)
				if len(s.Tasks) != min(n, 200) || len(s.Messages) != 100 {
					b.Fatal("incomplete snapshot")
				}
			}
		})
	}
}

func TestSnapshotTaskWindow(t *testing.T) {
	h := &Hub{state: newState()}
	for i := 1; i <= 201; i++ {
		h.state.apply(Ev{Seq: int64(i), At: time.Unix(int64(i), 0), Type: "task.created", D: Data{ID: "T-" + strconv.Itoa(i), To: "a"}})
	}
	check := func(first, last string) {
		t.Helper()
		tasks := h.Snapshot(time.Time{}).Tasks
		if len(tasks) != 200 || tasks[0].ID != first || tasks[199].ID != last {
			t.Fatalf("got %d tasks, want 200 from %s to %s", len(tasks), first, last)
		}
		for i := 1; i < len(tasks); i++ {
			if !tasks[i-1].UpdatedAt.After(tasks[i].UpdatedAt) {
				t.Fatalf("duplicate or unordered tasks at %d", i)
			}
		}
	}
	check("T-201", "T-2")
	for i, sec := range []int64{202, 203, 0} {
		h.state.apply(Ev{Seq: int64(202 + i), At: time.Unix(sec, 0), Type: "task.status", D: Data{ID: "T-1", Status: "running"}})
		if sec > 0 {
			check("T-1", "T-3")
		} else {
			check("T-201", "T-2")
		}
	}
}

func BenchmarkReplay(b *testing.B) {
	events := make([]Ev, 0, 20000)
	for i := 1; i <= 10000; i++ {
		id := "T-" + strconv.Itoa(i)
		events = append(events, Ev{Type: "task.created", Actor: Owner, D: Data{ID: id, To: "a"}}, Ev{Type: "task.status", Actor: "a", D: Data{ID: id, Status: "completed"}})
	}
	for i := range events {
		events[i].Seq = int64(i + 1)
		events[i].At = time.Unix(int64(i), 0)
	}
	for b.Loop() {
		s := newState()
		for _, e := range events {
			s.apply(e)
		}
		if len(s.Tasks) != 10000 || s.unacked("a") != 10000 {
			b.Fatal("incomplete replay")
		}
	}
}

func TestSnapshotKeepsOlderPendingQuestions(t *testing.T) {
	h := &Hub{state: newState()}
	for i := 1; i <= 51; i++ {
		h.state.apply(Ev{Seq: int64(i), At: time.Unix(int64(i), 0), Type: "question.asked", Actor: "a", D: Data{ID: "Q-" + strconv.Itoa(i), Text: "Ready?"}})
	}
	h.state.apply(Ev{Seq: 52, At: time.Unix(52, 0), Type: "question.answered", Actor: Owner, D: Data{ID: "Q-51", Answer: "yes"}})
	s := h.Snapshot(time.Time{})
	if len(s.Questions) != 50 || s.Questions[49].ID != "Q-2" || s.Questions[0].Answer == nil || *s.Questions[0].Answer != "yes" {
		t.Fatal("recent questions should include the latest answer and exclude Q-1")
	}
	if len(s.NeedsYou) != 50 || s.NeedsYou[0].ID != "Q-1" || s.NeedsYou[49].ID != "Q-50" {
		t.Fatal("pending questions should include Q-1 and exclude the answered question")
	}
}

func BenchmarkStatusFor(b *testing.B) {
	h := &Hub{state: newState()}
	h.state.apply(Ev{Seq: 1, Type: "resident.added", D: Data{ID: "a", Wake: &Wake{Type: "none"}}})
	me := *h.state.Residents["a"]
	for i := 1; i <= 10000; i++ {
		id := "T-" + strconv.Itoa(i)
		h.state.apply(Ev{Seq: int64(i * 2), At: time.Unix(int64(i), 0), Type: "task.created", Actor: Owner, D: Data{ID: id, To: me.ID}})
		if i <= 9990 {
			h.state.apply(Ev{Seq: int64(i*2 + 1), At: time.Unix(int64(i), 1), Type: "task.status", Actor: me.ID, D: Data{ID: id, Status: "completed"}})
		}
	}
	for b.Loop() {
		tasks, n, err := h.StatusFor(me)
		if err != nil || n != 10000 || len(tasks) != 10 || tasks[0].ID != "T-9991" {
			b.Fatal(tasks, n, err)
		}
	}
}

func TestOpenTasksAfterReopen(t *testing.T) {
	h := &Hub{state: newState()}
	for i, to := range []string{"a", "b", "a"} {
		h.state.apply(Ev{Seq: int64(i + 1), Type: "task.created", Actor: Owner, At: time.Unix(int64(i), 0), D: Data{ID: "T-" + strconv.Itoa(i+1), To: to}})
	}
	for i, status := range []string{"failed", "queued", "running", "completed"} {
		h.state.apply(Ev{Seq: int64(i + 4), Type: "task.status", Actor: Owner, At: time.Unix(int64(i+4), 0), D: Data{ID: "T-1", Status: status}})
		tasks := h.OpenTasks("a")
		if Final(status) {
			if len(tasks) != 1 || tasks[0].ID != "T-3" {
				t.Fatalf("%s: %+v", status, tasks)
			}
		} else if len(tasks) != 2 || tasks[0].ID != "T-1" || tasks[0].Status != status || tasks[1].ID != "T-3" {
			t.Fatalf("%s: %+v", status, tasks)
		}
	}
}
