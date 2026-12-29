package mcp_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestServerInfoUsesBuildVersion(t *testing.T) {
	h, token := newHandler(t)
	for _, version := range []string{"", "v9.8.7-test"} {
		h.Version = version
		want := version
		if want == "" {
			want = "dev"
		}
		for _, method := range []string{"initialize", "server/discover"} {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"`+method+`"}`))
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			var response struct {
				Result struct{ ServerInfo struct{ Version string } }
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if got := response.Result.ServerInfo.Version; got != want {
				t.Errorf("%s version = %q, want %q", method, got, want)
			}
		}
	}
}
