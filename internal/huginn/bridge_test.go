package huginn

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/progamesigner/heimdall/internal/hub"
)

func TestEventThreadByChannel(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/events", func(w http.ResponseWriter, r *http.Request) {
		var payload struct{ Target map[string]string }
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		target := payload.Target
		if target["channel"] == "http" && target["thread_key"] != "heimdall-a" {
			t.Error(target)
		}
		if target["channel"] == "telegram" && target["thread_key"] != "" {
			t.Error("invalid Telegram topic", target)
		}
		w.Write([]byte(`{"event":{"id":"e"}}`))
	})
	upstream := httptest.NewServer(mux)
	defer upstream.Close()
	for _, channel := range []string{"telegram", "http"} {
		b := Bridge{Config: Config{URL: upstream.URL, Channel: channel}}
		if _, err := b.Event(t.Context(), hub.Resident{ID: "a"}, Input{Text: "hi", IdempotencyKey: "k"}, false); err != nil {
			t.Fatal(err)
		}
	}
}
