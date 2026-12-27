package hub

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/progamesigner/heimdall/internal/store"
)

// Protects upgrades: a log written by the first release keeps its IDs, cursors, acks, access and
// open questions in the new model, and the untouched file is kept for a rollback.
func TestMigrationsPreserveBaselineState(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "heimdall.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	baseline, err := os.ReadFile("../store/migrations/0001_baseline.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(baseline) + `;CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at_ms INTEGER NOT NULL);
		INSERT INTO schema_migrations VALUES (1, 1);
		INSERT INTO oauth_grants VALUES ('g', 'c', 'c', 'h', 'a', 'r', 1, NULL);
		INSERT INTO event_subs VALUES ('s', 'a', 'inbox.message', 'https://a.example', 'x', 1)`); err != nil {
		t.Fatal(err)
	}
	const alice, owner = "a", Owner
	for i, e := range [][3]string{
		{"resident.added", owner, `{"id":"a","name":"Alice","tokenHash":"` + hash("hr_fixture") + `","wake":{"type":"none"}}`},
		{"resident.added", owner, `{"id":"b","name":"Bob","wake":{"type":"webhook","url":"https://b.example/wake","bearer":"secret-bearer-old"}}`},
		{"resident.updated", owner, `{"id":"b","wake":{"type":"claude_routine","routineId":"trig_b","token":"secret-routine-token"}}`},
		{"resident.added", owner, `{"id":"c","name":"Alice","wake":{"type":"webhook","url":"https://c.example/wake","bearer":"secret-bearer-gone"}}`},
		{"resident.removed", owner, `{"id":"c"}`},
		{"task.created", owner, `{"id":"T-4","to":"a","title":"Inspect backup","body":"Keep history"}`},              // 6
		{"task.status", alice, `{"id":"T-4","status":"waiting","note":"blocked"}`},                                   // 7
		{"question.asked", alice, `{"id":"Q-2","text":"Restore?","options":["yes","no"],"taskId":"T-4","idem":"k"}`}, // 8
		{"question.answered", owner, `{"id":"Q-2","answer":"yes"}`},                                                  // 9
		{"question.asked", alice, `{"id":"Q-3","text":"Still open?"}`},                                               // 10
		{"approval.requested", alice, `{"id":"A-3","action":"Restore","detail":"now","taskId":"T-4","binding":"x","expiresAt":"2033-05-18T03:33:20Z","idem":"k"}`},
		{"approval.decided", owner, `{"id":"A-3","decision":"approve"}`},
		{"approval.consumed", alice, `{"id":"A-3"}`},
		{"notice.posted", alice, `{"id":"N-5","title":"Ready","body":"b","url":"https://n.example","idem":"k"}`},
		{"notice.dismissed", owner, `{"id":"N-5"}`},
		{"notice.posted", alice, `{"id":"N-6","title":"Unread"}`},
		{"message.sent", owner, `{"id":"M-6","to":"a","text":"Proceed","taskId":"T-4"}`}, // 17
		{"message.sent", alice, `{"id":"M-7","to":"owner","text":"Going"}`},
		{"inbox.acked", alice, `{"seqs":[6,9]}`},
		{"wake.attempted", "system", `{"resident":"b","adapter":"claude_routine","ok":true,"detail":"delivered"}`},
	} {
		if _, err := db.Exec("INSERT INTO events (seq, at_ms, type, actor, data) VALUES (?, ?, ?, ?, ?)", i+1, 1700000000000+i, e[0], e[1], e[2]); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	h, err := New(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := h.Authenticate("hr_fixture"); !ok || a.ID != alice || a.Handle != "alice" || len(a.Contacts) != 0 {
		t.Fatalf("agent %+v", a)
	}
	if bob, _ := h.Agent("@bob"); bob.Wake.Token != "secret-routine-token" || bob.Wake.Bearer != "" || !bob.LastWake.OK {
		t.Fatalf("wake %+v %+v", bob.Wake, bob.LastWake)
	}
	var zero int64
	page, err := h.Inbox(alice, &zero, 100)
	if err != nil || page.Unacked != 2 || len(page.Items) != 4 {
		t.Fatalf("inbox %+v %v", page, err)
	}
	work, answer, decision, message := page.Items[0], page.Items[1], page.Items[2], page.Items[3]
	if work.Seq != 6 || work.Kind != "assignment" || work.AssignmentID != "T-4" || work.Content != "Keep history" || !work.Acked {
		t.Errorf("assignment %+v", work)
	}
	if answer.Seq != 9 || answer.Kind != "reply" || answer.Content != "yes" || answer.InReplyTo != "Restore?" || answer.Assignment == nil || !answer.Acked {
		t.Errorf("answer %+v", answer)
	}
	if decision.Seq != 12 || decision.ApprovalID != "A-3" || decision.Content != "approve" || decision.AssignmentID != "T-4" {
		t.Errorf("decision %+v", decision)
	}
	if message.Seq != 17 || message.Content != "Proceed" || message.AssignmentID != "T-4" || message.Acked {
		t.Errorf("message %+v", message)
	}
	view := h.Snapshot(time.Now())
	var needs []string
	for _, n := range view.NeedsYou {
		needs = append(needs, n.Kind+" "+n.ID)
	}
	if len(needs) != 3 || needs[0] != "assignment.waiting T-4" || needs[1] != "question Q-3" || needs[2] != "notice N-6" {
		t.Errorf("needs %v", needs)
	}
	if view.AgentNames["c"] != "Alice" || len(view.Messages) != 7 {
		t.Errorf("history: names %v, %d messages", view.AgentNames, len(view.Messages))
	}
	if again, err := h.RequestApproval(alice, ApprovalInput{Action: "Restore", Detail: "now", AssignmentID: "T-4", IdempotencyKey: "k"}); err != nil || again.ID != "A-3" {
		t.Errorf("approval retry across the upgrade: %+v %v", again, err)
	}
	if _, err := h.Reply(Owner, ReplyInput{MessageID: "Q-3", Content: "no"}); err != nil {
		t.Errorf("open question: %v", err)
	}
	if next, err := h.Send(Owner, SendInput{To: []string{"@alice"}, Type: "assignment", Title: "Next"}); err != nil || next.ID != "T-5" {
		t.Errorf("counters: %+v %v", next, err)
	}

	count := func(query string) (n int) {
		if err := st.DB().QueryRow(query).Scan(&n); err != nil {
			t.Error(query, err)
		}
		return n
	}
	for query, want := range map[string]int{
		"SELECT COUNT(*) FROM events WHERE data LIKE '%secret-%'":                           0,
		"SELECT COUNT(*) FROM wake_secrets":                                                 1,
		"SELECT COUNT(*) FROM oauth_grants WHERE agent = 'a' AND revoked_ms IS NULL":        1,
		"SELECT COUNT(*) FROM event_subs WHERE agent = 'a'":                                 1,
		"SELECT COUNT(*) FROM events WHERE type LIKE 'resident%' OR type LIKE 'task%'":      0,
		"SELECT COUNT(*) FROM events WHERE seq <= 20 AND at_ms = 1700000000000 + seq - 1":   20,
		"SELECT COUNT(*) FROM sqlite_schema WHERE name IN ('huginn_interactions', 'asked')": 0,
	} {
		if got := count(query); got != want {
			t.Errorf("%s = %d, want %d", query, got, want)
		}
	}

	kept, err := filepath.Glob(path + ".v1-*.bak")
	if err != nil || len(kept) != 1 {
		t.Fatalf("rollback copies: %v %v", kept, err)
	}
	old, err := sql.Open("sqlite", kept[0])
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	var n int
	if err := old.QueryRow("SELECT COUNT(*) FROM events WHERE type LIKE 'resident%' OR type LIKE 'task%'").Scan(&n); err != nil || n != 7 {
		t.Fatalf("rollback copy has %d old events: %v", n, err)
	}
}
