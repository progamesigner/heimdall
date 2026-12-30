package wake

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/progamesigner/heimdall/internal/hub"
	"github.com/progamesigner/heimdall/internal/store"
	"github.com/progamesigner/heimdall/internal/testpg"
)

func TestRestartRestoresPendingWake(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wakeType string
		previous bool
		failed   bool
		acked    bool
		removed  bool
		empty    bool
	}{
		{name: "debounced", wakeType: "command"},
		{name: "successful previous wake", wakeType: "command", previous: true},
		{name: "failed previous wake", wakeType: "command", previous: true, failed: true},
		{name: "acked", wakeType: "command", acked: true},
		{name: "removed", wakeType: "command", removed: true},
		{name: "empty", wakeType: "command", empty: true},
		{name: "none", wakeType: "none"},
		{name: "events", wakeType: "mcp_events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dsn := testpg.URL(t)
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			st, err := store.Open(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			h, err := hub.New(ctx, st)
			if err != nil {
				t.Fatal(err)
			}
			w := New(h, log, Options{Debounce: time.Hour})
			t.Cleanup(w.Stop)
			agent, _, err := h.AddAgent(hub.AgentInput{Name: ptr("Agent"), Wake: &hub.Wake{Type: tc.wakeType, Argv: []string{"notify"}}})
			if err != nil {
				t.Fatal(err)
			}
			if !tc.empty {
				if _, err := h.Send(hub.Owner, hub.SendInput{To: []string{agent.ID}, Type: "assignment", Title: "pending"}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.acked {
				if _, err := h.Ack(agent.ID, []int64{h.Seq()}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.removed {
				if err := h.RemoveAgent(agent.ID); err != nil {
					t.Fatal(err)
				}
			}
			if tc.previous {
				h.RecordWake(agent.ID, tc.wakeType, !tc.failed, "previous attempt", nil)
			}
			w.Stop()
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			st, err = store.Open(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			h, err = hub.New(ctx, st)
			if err != nil {
				t.Fatal(err)
			}
			const gap = 250 * time.Millisecond
			var earliest time.Time
			if tc.previous {
				r, err := h.Agent(agent.ID)
				if err != nil || r.LastWake == nil {
					t.Fatalf("last wake not restored: %+v, %v", r, err)
				}
				earliest = r.LastWake.At.Add(gap)
			}
			calls := make(chan time.Time, 2)
			w = New(h, log, Options{
				Debounce: 5 * time.Millisecond, MinInterval: map[string]time.Duration{"command": gap},
				Run: func(context.Context, []string, string) (int, string) {
					calls <- time.Now()
					return 0, ""
				},
			})
			t.Cleanup(w.Stop)
			w.Idle()
			want := 1
			if tc.acked || tc.removed || tc.empty || tc.wakeType != "command" {
				want = 0
			}
			if len(calls) != want {
				t.Fatalf("got %d wakes after restart, want %d", len(calls), want)
			}
			if want == 1 && (<-calls).Before(earliest) {
				t.Fatal("wake did not respect persisted provider spacing")
			}
		})
	}
}

func newWaker(t *testing.T, opts ...Options) *Waker {
	t.Helper()
	st, err := store.Open(context.Background(), testpg.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h, err := hub.New(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	var config Options
	if len(opts) > 0 {
		config = opts[0]
	}
	w := New(h, log, config)
	t.Cleanup(w.Stop)
	return w
}

func TestValidateWebhookURL(t *testing.T) {
	for _, raw := range []string{"http://[", "https://", "http:///path", "https://example.com/%zz", "https://example.com:bad"} {
		if _, err := hub.ValidateWake(&hub.Wake{Type: "webhook", URL: raw}); err == nil {
			t.Errorf("accepted malformed URL %q", raw)
		}
	}
}

func TestMalformedWebhookDelivery(t *testing.T) {
	w := newWaker(t)
	ok, detail, retry := w.deliver(hub.Agent{Wake: hub.Wake{Type: "webhook", URL: "http://["}}, "wake", 0)
	if ok || retry || !strings.Contains(detail, "config") {
		t.Fatalf("got %v, %q, %v", ok, detail, retry)
	}
}

func TestWebhookRefusesPrivateAddress(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("private server received wake")
	}))
	defer srv.Close()
	w := newWaker(t)
	for _, raw := range []string{srv.URL, strings.Replace(srv.URL, "http:", "https:", 1)} {
		ok, detail, retry := w.deliver(hub.Agent{Wake: hub.Wake{Type: "webhook", URL: raw}}, "wake", 0)
		if ok || retry || !strings.Contains(detail, "config") {
			t.Errorf("%s: got %v, %q, %v", raw, ok, detail, retry)
		}
	}
}

func TestValidateWebhookSecret(t *testing.T) {
	for _, secret := range []string{"secret", "whsec_AAAA", "whsec_!!!"} {
		if _, err := hub.ValidateWake(&hub.Wake{Type: "webhook", URL: "https://example.com", Secret: secret}); err == nil {
			t.Errorf("accepted malformed secret %q", secret)
		}
	}
}

func TestWebhookSigningFailureDoesNotSend(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("sent unsigned wake after signing failure")
	}))
	defer srv.Close()
	w := newWaker(t, Options{AllowInsecure: true})
	ok, detail, retry := w.deliver(hub.Agent{Wake: hub.Wake{Type: "webhook", URL: srv.URL, Secret: "whsec_!!!"}}, "wake", 0)
	if ok || retry || !strings.Contains(detail, "config") {
		t.Fatalf("got %v, %q, %v", ok, detail, retry)
	}
}

func TestWebhookAllowsPrivateAddressOnlyWhenInsecure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	w := newWaker(t, Options{AllowInsecure: true})
	ok, detail, retry := w.deliver(hub.Agent{Wake: hub.Wake{Type: "webhook", URL: srv.URL}}, "wake", 0)
	if !ok || retry || detail != "HTTP 204" {
		t.Fatalf("got %v, %q, %v", ok, detail, retry)
	}
}

func TestTextRejectsReplacedAgent(t *testing.T) {
	w := newWaker(t, Options{Debounce: time.Hour})
	r, _, err := w.hub.AddAgent(hub.AgentInput{Name: ptr("old")})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.hub.RemoveAgent(r.ID); err != nil {
		t.Fatal(err)
	}
	replacement, _, err := w.hub.AddAgent(hub.AgentInput{Name: ptr("old")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.hub.Send(hub.Owner, hub.SendInput{To: []string{replacement.ID}, Content: "REPLACEMENT_PRIVATE_MESSAGE"}); err != nil {
		t.Fatal(err)
	}
	if text, count, err := Text(w.hub, r); !hub.IsCode(err, "not_found") || text != "" || count != 0 {
		t.Fatalf("stale agent read replacement inbox: %q, %d, %v", text, count, err)
	}
}

func TestWakeReplacementDuringDelivery(t *testing.T) {
	w := newWaker(t, Options{Debounce: time.Hour, Retries: 1, Backoff: func(int) time.Duration { return 0 }})
	r, _, err := w.hub.AddAgent(hub.AgentInput{Name: ptr("old"), Wake: &hub.Wake{Type: "command", Argv: []string{"old-destination"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.hub.Send(hub.Owner, hub.SendInput{To: []string{r.ID}, Content: "original message"}); err != nil {
		t.Fatal(err)
	}
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	calls := 0
	w.opts.Run = func(_ context.Context, argv []string, text string) (int, string) {
		calls++
		if calls > 1 {
			return 0, "unexpected retry"
		}
		if argv[0] != "old-destination" || !strings.Contains(text, "original message") {
			t.Errorf("wrong delivery: %v %s", argv, text)
		}
		close(entered)
		<-release
		return 1, "failed"
	}
	go func() {
		defer close(done)
		var seq int64
		var lease time.Time
		if err := w.hub.DB().QueryRow("UPDATE wakes SET lease=now()+interval '1 minute' WHERE agent=$1 RETURNING seq,lease", r.ID).Scan(&seq, &lease); err != nil {
			t.Error(err)
			close(entered)
			return
		}
		if err := w.fire(r.ID, seq, lease, 0); err != nil {
			t.Error(err)
		}
	}()
	<-entered
	func() {
		defer close(release)
		if err := w.hub.RemoveAgent(r.ID); err != nil {
			t.Fatal(err)
		}
		replacement, _, err := w.hub.AddAgent(hub.AgentInput{Name: ptr("old")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.hub.Send(hub.Owner, hub.SendInput{To: []string{replacement.ID}, Content: "REPLACEMENT_PRIVATE_MESSAGE"}); err != nil {
			t.Fatal(err)
		}
	}()
	<-done
	replacement := w.hub.Agents()[0]
	if replacement.LastWake != nil || calls != 1 {
		t.Fatalf("stale wake affected replacement: LastWake=%+v calls=%d", replacement.LastWake, calls)
	}
}

type snapshotTransport struct {
	Text    string
	Unacked int
}

func (p *snapshotTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	if err := json.NewDecoder(req.Body).Decode(p); err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
}

func TestWebhookUsesSnapshotCount(t *testing.T) {
	var payload snapshotTransport
	w := Waker{opts: Options{AllowInsecure: true}, webhook: &http.Client{Transport: &payload}}
	r := hub.Agent{ID: "app", Wake: hub.Wake{Type: "webhook", URL: "https://example.test/fire"}}
	ok, detail, retry := w.deliver(r, "snapshot text", 3)
	if !ok || retry {
		t.Fatalf("got %v, %q, %v", ok, detail, retry)
	}
	if payload.Text != "snapshot text" || payload.Unacked != 3 {
		t.Fatalf("wrong snapshot: %+v", payload)
	}
}

func TestSameNameAgentDoesNotInheritTimerOrSpacing(t *testing.T) {
	calls := make(chan []string, 2)
	w := newWaker(t, Options{Debounce: 5 * time.Millisecond, Run: func(_ context.Context, argv []string, _ string) (int, string) {
		calls <- argv
		return 0, ""
	}})
	old, _, err := w.hub.AddAgent(hub.AgentInput{Name: ptr("Same"), Wake: &hub.Wake{Type: "command", Argv: []string{"old"}}})
	if err != nil {
		t.Fatal(err)
	}
	w.hub.RecordWake(old.ID, "command", true, "previous wake", nil)
	if _, err := w.hub.Send(hub.Owner, hub.SendInput{To: []string{old.ID}, Content: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := w.hub.RemoveAgent(old.ID); err != nil {
		t.Fatal(err)
	}
	next, _, err := w.hub.AddAgent(hub.AgentInput{Name: ptr("Same"), Wake: &hub.Wake{Type: "command", Argv: []string{"new"}}})
	if err != nil || next.ID == old.ID {
		t.Fatalf("replacement: %+v %v", next, err)
	}
	if _, err := w.hub.Send(hub.Owner, hub.SendInput{To: []string{next.ID}, Content: "new"}); err != nil {
		t.Fatal(err)
	}
	select {
	case argv := <-calls:
		if len(argv) != 1 || argv[0] != "new" {
			t.Fatalf("old timer delivered: %v", argv)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("new agent blocked by old spacing or timer")
	}
	if err := w.fire(old.ID, 0, time.Time{}, 0); err != nil {
		t.Fatal(err)
	}
	select {
	case argv := <-calls:
		t.Fatalf("old callback delivered to new agent: %v", argv)
	default:
	}
}

func ptr(s string) *string { return &s }
