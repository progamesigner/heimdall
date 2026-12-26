package mcp_test

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/progamesigner/heimdall/internal/hub"
	"github.com/progamesigner/heimdall/internal/mcp"
	"github.com/progamesigner/heimdall/internal/store"
)

func TestPrivateDispatch(t *testing.T) {
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "private.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	replay := func() *hub.Hub {
		h, err := hub.New(t.Context(), st, slog.Default())
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	h := replay()
	r, residentToken, err := h.AddResident(hub.ResidentInput{Name: "Agent"})
	if err != nil {
		t.Fatal(err)
	}
	allowed := []string{r.ID}
	endpoint := mcp.Private(h, "private", allowed)
	post := func(token, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		endpoint.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	check := func(body, expected string) {
		t.Helper()
		if got := post("private", body, 200); !strings.Contains(got, expected) {
			t.Fatalf("want %q in %s", expected, got)
		}
	}
	check(`{"jsonrpc":"2.0","method":"initialize","id":1,"params":{"protocolVersion":"2025-06-18"}}`, "2025-06-18")
	check(`{"jsonrpc":"2.0","method":"tools/list","id":2}`, "dispatch_status")
	dispatch := `{"jsonrpc":"2.0","method":"tools/call","id":3,"params":{"name":"dispatch","arguments":{"to":"` + r.ID + `","title":"Read","body":"Approved summary"}}}`
	post(residentToken, dispatch, 401)
	post("", dispatch, 401)
	post("private", strings.Replace(dispatch, `"id":3,`, "", 1), 202)
	check(strings.Replace(dispatch, r.ID, "other", 1), "recipient not allowed")
	if h.Seq() != 1 {
		t.Fatal("unauthorized dispatch")
	}
	var response struct {
		Result struct{ StructuredContent struct{ Receipt string } }
	}
	if err := json.Unmarshal([]byte(post("private", dispatch, 200)), &response); err != nil {
		t.Fatal(err)
	}
	receipt := response.Result.StructuredContent.Receipt
	items := h.Inbox(r.ID, 0, 100)
	if receipt == "" || len(items) != 1 || items[0].Text != "Approved summary" {
		t.Fatal("missing receipt or delivery")
	}
	result := "Completed work"
	if _, err := h.UpdateTask(r.ID, hub.TaskUpdate{TaskID: items[0].TaskID, Status: "completed", Result: &result}, r); err != nil {
		t.Fatal(err)
	}
	status := `{"jsonrpc":"2.0","method":"tools/call","id":4,"params":{"name":"dispatch_status","arguments":{"receipt":"` + receipt + `"}}}`
	endpoint = mcp.Private(replay(), "private", allowed)
	check(status, result)
	check(strings.Replace(status, receipt, items[0].TaskID, 1), "unknown receipt")
	endpoint = mcp.Private(h, "private", []string{"other"})
	check(status, "unknown receipt")
	endpoint = mcp.Private(h, "private", nil)
	post("private", dispatch, 401)
}
