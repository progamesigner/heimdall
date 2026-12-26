package jsonrpc

import (
	"encoding/json"
	"testing"
)

func TestRequestIDTypes(t *testing.T) {
	for id, valid := range map[string]bool{"": true, "null": true, " 123 ": true, "-1e999": true, `"job"`: true, "false": false, "[]": false, "{}": false, " ": false, "12x": false} {
		r := Request{JSONRPC: "2.0", ID: json.RawMessage(id)}
		if got := r.ValidEnvelope(); got != valid {
			t.Errorf("id %q: got %v, want %v", id, got, valid)
		}
	}
}

func BenchmarkValidEnvelope(b *testing.B) {
	r := Request{JSONRPC: "2.0", ID: json.RawMessage("123"), Method: "tools/list"}
	for b.Loop() {
		if !r.ValidEnvelope() {
			b.Fatal("valid request rejected")
		}
	}
}
