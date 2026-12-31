package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"
)

func TestOwnerAPINeedsTheOwnerToken(t *testing.T) {
	h := start(t)
	token := addAgent(t, h, "grok", nil)
	if s, _ := h.owner("GET", "/api/state", nil, "ho_wrong"); s != 401 {
		t.Fatal(s)
	}
	if s, _ := h.owner("GET", "/api/state", nil, token); s != 401 {
		t.Fatal("agent tokens must not work on the owner API", s)
	}
	if s, _ := h.owner("GET", "/api/state", nil); s != 200 {
		t.Fatal(s)
	}
}

func TestSnapshotHasNoSecrets(t *testing.T) {
	h := start(t)
	if status, _ := h.owner("POST", "/api/agents", map[string]any{"name": "http", "wake": map[string]any{"type": "webhook", "url": "http://example.com"}}); status != 400 {
		t.Fatal("accepted a webhook that is never delivered", status)
	}
	h.owner("POST", "/api/agents", map[string]any{"name": "grok", "wake": map[string]any{"type": "webhook", "url": "https://example.com/hook", "bearer": "SECRET_BEARER", "secret": secret(t)}})
	h.owner("POST", "/api/agents", map[string]any{"name": "claude", "wake": map[string]any{"type": "claude_routine", "routineId": "trig_1", "token": "SECRET_ROUTINE"}})
	_, state := h.owner("GET", "/api/state", nil)
	raw, _ := json.Marshal(state)
	for _, needle := range []string{"SECRET_BEARER", "SECRET_ROUTINE", "whsec_", "tokenHash", "TokenHash"} {
		if strings.Contains(string(raw), needle) {
			t.Error("snapshot leaks", needle)
		}
	}
	if !strings.Contains(string(raw), "example.com/hook") {
		t.Fatal("wake url missing")
	}
}

// Protects the owner's side of every exchange, over HTTP.
func TestOwnerLoop(t *testing.T) {
	h := start(t)
	status, add := h.owner("POST", "/api/agents", map[string]any{"id": "chosen", "name": "Grok", "kind": "grok_bot", "description": "finds flights"})
	token, _ := add["token"].(string)
	agent, _ := add["agent"].(map[string]any)
	if status != 201 || !strings.HasPrefix(token, "hr_") || agent["handle"] != "grok" || agent["id"] == "chosen" {
		t.Fatal(status, add)
	}
	expect := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		s, out := h.owner(method, path, body)
		if s != want {
			t.Fatalf("%s %s: %d %v", method, path, s, out)
		}
		return out
	}
	work := expect("POST", "/api/messages", map[string]any{"to": []string{"@grok"}, "type": "assignment", "title": "Find flights"}, 201)
	expect("POST", "/api/messages", map[string]any{"to": []string{"@ghost"}, "content": "x"}, 404)
	send := func(args map[string]any) string {
		args["to"] = []string{"@owner"}
		return structured(h.tool(token, "send", args))["id"].(string)
	}
	q := send(map[string]any{"type": "question", "content": "Budget?", "options": []string{"low", "high"}})
	expect("POST", "/api/messages/"+q+"/reply", map[string]any{"content": "mid"}, 400)
	expect("POST", "/api/messages/"+q+"/reply", map[string]any{"content": "low"}, 201)
	expect("POST", "/api/messages/"+q+"/reply", map[string]any{"content": "low"}, 409)
	n := send(map[string]any{"type": "notice", "title": "Price drop"})
	expect("POST", "/api/messages/"+n+"/dismiss", nil, 200)

	path := "/api/assignments/" + work["id"].(string)
	h.tool(token, "assignment_update", map[string]any{"assignmentId": work["id"], "status": "completed", "result": "BR123"})
	if got := expect("GET", path, nil, 200); got["result"] != "BR123" {
		t.Fatal(got)
	}
	expect("PATCH", path, map[string]any{"status": "queued", "note": "cheaper please"}, 200)
	expect("DELETE", "/api/agents/@grok", nil, 200)
	expect("DELETE", "/api/agents/@grok", nil, 404)
	expect("GET", "/api/nope", nil, 404)
}

// Protects Raven's Rest, which ships separately and still uses the older routes and names.
func TestRavensRestContract(t *testing.T) {
	h := start(t)
	token := addAgent(t, h, "grok", nil)
	h.assign("grok", "Find flights")
	id := func(tool string, args map[string]any) string {
		return structured(h.tool(token, tool, args))["id"].(string)
	}
	owner := []string{"@owner"}
	q := id("send", map[string]any{"to": owner, "type": "question", "content": "Budget?", "options": []string{"low", "high"}})
	p := id("request_approval", map[string]any{"action": "book"})
	n := id("send", map[string]any{"to": owner, "type": "notice", "title": "Price drop", "content": "Now 90 USD"})
	_, state := h.owner("GET", "/api/state", nil)
	var needs []string
	for _, x := range state["needsYou"].([]any) {
		need := x.(map[string]any)
		if need["from"] != h.agentID("grok") || need["at"] == nil {
			t.Fatal(need)
		}
		needs = append(needs, need["kind"].(string)+" "+need["id"].(string)+" "+need["text"].(string))
	}
	if got := strings.Join(needs, ", "); got != "question "+q+" Budget?, approval "+p+" book, notice "+n+" Price drop" {
		t.Fatal(got)
	}
	if last := state["needsYou"].([]any)[2].(map[string]any); last["content"] != "Now 90 USD" {
		t.Fatal(last)
	}
	r := state["residents"].([]any)[0].(map[string]any)
	if r["id"] != h.agentID("grok") || r["name"] != "grok" || r["kind"] != "generic" || r["active"] != true || r["unacked"] != float64(1) ||
		r["subscribed"] != false || r["wake"].(map[string]any)["type"] != "none" || r["lastSeenAt"] == nil {
		t.Fatal(r)
	}
	if state["residentNames"].(map[string]any)[h.agentID("grok")] != "grok" || state["seq"] == nil {
		t.Fatal(state)
	}
	for _, call := range []struct {
		path string
		body any
	}{
		{"/api/questions/" + q + "/answer", map[string]string{"answer": "low"}},
		{"/api/approvals/" + p + "/decide", map[string]string{"decision": "approve"}},
		{"/api/notices/" + n + "/dismiss", nil},
	} {
		if status, out := h.owner("POST", call.path, call.body); status != 200 {
			t.Fatal(call.path, status, out)
		}
	}
	if _, state = h.owner("GET", "/api/state", nil); len(state["needsYou"].([]any)) != 0 {
		t.Fatal(state["needsYou"])
	}
}

func TestWaitLongPolls(t *testing.T) {
	h := start(t)
	_, s := h.owner("GET", "/api/state", nil)
	seq := int64(s["seq"].(float64))
	started := time.Now()
	go func() { time.Sleep(150 * time.Millisecond); addAgent(t, h, "late", nil) }()
	_, r := h.owner("GET", "/api/wait?since="+itoa(seq)+"&timeout=10", nil)
	if int64(r["seq"].(float64)) <= seq || time.Since(started) > 3*time.Second {
		t.Fatal(r, time.Since(started))
	}
	t0 := time.Now()
	_, idle := h.owner("GET", "/api/wait?since="+itoa(int64(r["seq"].(float64)))+"&timeout=1", nil)
	if idle["seq"] != r["seq"] || time.Since(t0) < 900*time.Millisecond {
		t.Fatal("must time out when nothing happens")
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestOwnerBodySizeLimit(t *testing.T) {
	for _, extra := range []string{"", " ", "!"} {
		t.Run("extra="+extra, func(t *testing.T) {
			h := start(t)
			prefix := `{"name":"app"}`
			raw := prefix + strings.Repeat(" ", (1<<20)-len(prefix)) + extra
			req, err := http.NewRequest("POST", h.OwnerURL+"/api/agents", strings.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+h.OwnerToken)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			want := http.StatusCreated
			if extra != "" {
				want = http.StatusRequestEntityTooLarge
			}
			if res.StatusCode != want {
				t.Fatalf("status: %d, want %d", res.StatusCode, want)
			}
			if extra != "" && len(h.Hub.Agents()) != 0 {
				t.Fatal("oversized request created an agent")
			}
		})
	}
}

func TestCloseReleasesOwnerWait(t *testing.T) {
	h := start(t)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, h.OwnerURL+"/api/wait?since=0&timeout=55", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+h.OwnerToken)
	sent := make(chan struct{})
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { close(sent) }}))
	done := make(chan error, 1)
	go func() {
		res, err := http.DefaultClient.Do(req)
		if err == nil {
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Errorf("wait: %d", res.StatusCode)
			}
		}
		done <- err
	}()
	<-sent
	select {
	case err := <-done:
		t.Fatalf("wait returned before shutdown: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	closed := make(chan error, 1)
	go func() { closed <- h.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown blocked on /api/wait")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
