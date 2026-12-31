package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/progamesigner/heimdall/internal/hub"
	"github.com/progamesigner/heimdall/internal/store"
	"github.com/progamesigner/heimdall/internal/testpg"
)

func testServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	return testServerAt(t, testpg.URL(t))
}
func testServerAt(t *testing.T, dsn string) (*Server, *store.Store) {
	st, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h, err := hub.New(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	return New(h, st.DB(), log, Config{Issuer: "https://hub.example", AllowInsecure: true}), st
}

func mustExec(t *testing.T, s *Server, q string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

func registration(s *Server) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.register(w, httptest.NewRequest("POST", "/oauth/register", strings.NewReader(`{"redirect_uris":["https://app.example/cb"]}`)))
	return w
}

func put(t *testing.T, s *Server, id string, r Request) {
	t.Helper()
	r.ID = id
	if err := s.createRequest(&r); err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, s *Server, id string) Request {
	t.Helper()
	r, err := s.request(id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func issueTokens(t *testing.T, s *Server) (url.Values, map[string]string) {
	t.Helper()
	w := registration(s)
	if w.Code != 201 {
		t.Fatal(w.Code, w.Body.String())
	}
	var reg client
	if err := json.Unmarshal(w.Body.Bytes(), &reg); err != nil {
		t.Fatal(err)
	}
	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	put(t, s, "request", Request{ClientID: reg.ID, ClientName: "app", Status: "pending", Expires: s.now().Add(requestTTL), redirectURI: "https://app.example/cb", resource: "https://hub.example/mcp", challenge: base64.RawURLEncoding.EncodeToString(sum[:])})
	if err := s.Approve("request", "", "app"); err != nil {
		t.Fatal(err)
	}
	target, err := s.target("request")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(target)
	f := url.Values{"grant_type": {"authorization_code"}, "client_id": {reg.ID}, "code": {u.Query().Get("code")}, "code_verifier": {verifier}}
	w = tokenRequest(s, f)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	tokens := map[string]string{"access_token": body["access_token"].(string), "refresh_token": body["refresh_token"].(string)}
	return f, tokens
}

func tokenRequest(s *Server, f url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/oauth/token", strings.NewReader(f.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	s.token(w, r)
	return w
}

func TestRemovedAgentDoesNotRecoverConnections(t *testing.T) {
	s, _ := testServer(t)
	f, tokens := issueTokens(t, s)
	original := s.hub.Agents()[0].ID
	mustExec(t, s, `INSERT INTO event_sub(id,agent,name,url,secret,expires_at) VALUES ('sub', $1, 'app', 'https://app.example/events', 'secret', $2)`, original, s.now().Add(time.Hour))
	mustExec(t, s, `INSERT INTO verified_callback(agent,url,verified_at) VALUES ($1, 'https://app.example/events', $2)`, original, s.now())
	if err := s.hub.RemoveAgent(original); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.hub.AddAgent(hub.AgentInput{Name: ptr("app")}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Authenticate(httptest.NewRequest("GET", "https://hub.example/mcp", nil), tokens["access_token"]); err != nil || ok {
		t.Error("old access token revived")
	}
	if w := tokenRequest(s, url.Values{"grant_type": {"refresh_token"}, "client_id": f["client_id"], "refresh_token": {tokens["refresh_token"]}}); w.Code != 400 {
		t.Error("old refresh token revived", w.Code)
	}
	for _, table := range []string{"event_sub", "verified_callback"} {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE agent = $1`, original).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Error(table, "retained removed agent's subscriptions")
		}
	}
}

func TestRegistrationReclaimsUnconsentedClients(t *testing.T) {
	s, _ := testServer(t)
	now := time.Now()
	s.nowFor = func() time.Time { return now }
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		if _, err := tx.Exec(`INSERT INTO oauth_client(id,secret_hash,name,redirect_uris,created_at) VALUES ($1, '', 'app', '["https://app.example/cb"]', $2)`, fmt.Sprint(i), now.Add(-25*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO oauth_grant(id,client_id,client_name,redirect_host,agent,resource,created_at,revoked_at) VALUES ('grant', '0', 'app', 'app.example', 'app', 'https://hub.example/mcp', $1, NULL)`, now); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.client(httptest.NewRequest("GET", "/", nil), "1"); err == nil {
		t.Fatal("expired unconsented client remains usable")
	}
	if w := registration(s); w.Code != 201 {
		t.Fatal("unconsented registrations must expire", w.Code, w.Body.String())
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM oauth_client`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatal("keep consented clients, reclaim the others", n)
	}
	if _, err := s.client(httptest.NewRequest("GET", "/", nil), "0"); err != nil {
		t.Fatal("consented registration expired", err)
	}
}

func TestRegistrationRateLimit(t *testing.T) {
	s, _ := testServer(t)
	now := time.Now()
	s.nowFor = func() time.Time { return now }
	for i := 0; i < 20; i++ {
		if w := registration(s); w.Code != 201 {
			t.Fatal(i, w.Code)
		}
	}
	restarted := New(s.hub, s.db, s.log, s.cfg)
	restarted.nowFor = s.nowFor
	if w := registration(restarted); w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatal("registration burst must stay limited across restart", w.Code)
	}
	now = now.Add(time.Minute)
	if w := registration(s); w.Code != 201 {
		t.Fatal("rate limit must recover", w.Code)
	}
}

func TestSpentCodeReplayAfterRestartRevokesGrant(t *testing.T) {
	dsn := testpg.URL(t)
	s, st := testServerAt(t, dsn)
	f, tokens := issueTokens(t, s)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	restarted := New(s.hub, reopened.DB(), s.log, s.cfg)
	if w := tokenRequest(restarted, f); w.Code != 400 {
		t.Fatal("replayed code accepted", w.Code)
	}
	if _, ok, err := restarted.Authenticate(httptest.NewRequest("GET", "https://hub.example/mcp", nil), tokens["access_token"]); err != nil || ok {
		t.Fatal("replay after restart did not revoke access token")
	}
	if w := tokenRequest(restarted, url.Values{"grant_type": {"refresh_token"}, "client_id": f["client_id"], "refresh_token": {tokens["refresh_token"]}}); w.Code != 400 {
		t.Fatal("refresh token survived replay", w.Code)
	}
}

func TestMetadataCacheAndOutage(t *testing.T) {
	s, _ := testServer(t)
	now := time.Now()
	s.nowFor = func() time.Time { return now }
	doc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/down":
			w.WriteHeader(http.StatusBadGateway)
			return
		case "/cut":
			w.Header().Set("Content-Length", "900")
			_, _ = w.Write([]byte("{"))
			return
		}
		_ = json.NewEncoder(w).Encode(client{ID: "http://" + r.Host + r.URL.Path, Name: strings.Repeat("測", 120), RedirectURIs: []string{"https://app.example/cb"}})
	}))
	defer doc.Close()
	for i := 0; i < 140; i++ {
		id := fmt.Sprintf("%s/%d", doc.URL, i)
		if _, err := s.metadataClient(httptest.NewRequest("GET", "/", nil), id); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.cimd) > 128 {
		t.Error("metadata cache is unbounded", len(s.cimd))
	}
	now = now.Add(cimdTTL)
	if c, err := s.metadataClient(httptest.NewRequest("GET", "/", nil), doc.URL+"/new"); err != nil || c.Name != strings.Repeat("測", 100) {
		t.Fatal(c.Name, err)
	}
	for _, path := range []string{"/down", "/cut"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/", strings.NewReader("grant_type=refresh_token&client_id="+url.QueryEscape(doc.URL+path)))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if s.token(w, r); w.Code != http.StatusServiceUnavailable {
			t.Error("a metadata outage must not look like a bad client", path, w.Code, w.Body)
		}
	}
	if len(s.cimd) != 1 {
		t.Fatal("expired metadata was retained", len(s.cimd))
	}
}

func TestSpentCodeRetentionExpires(t *testing.T) {
	s, _ := testServer(t)
	now := time.Now()
	s.nowFor = func() time.Time { return now }
	f, _ := issueTokens(t, s)
	var storedHash string
	if err := s.db.QueryRow(`SELECT hash FROM oauth_spent_code`).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	if storedHash != hash(f.Get("code")) {
		t.Fatal("spent code must be stored as its hash")
	}
	now = now.Add(refreshTTL)
	if w := tokenRequest(s, f); w.Code != 400 {
		t.Fatal("expired replay accepted", w.Code)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM oauth_spent_code`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("expired spent codes were not reclaimed", n)
	}
}

func TestApproveRejectsClosedRequestsWithoutCreatingAgents(t *testing.T) {
	for _, status := range []string{"denied", "approved", "expired"} {
		t.Run(status, func(t *testing.T) {
			s, _ := testServer(t)
			req := &Request{ClientName: "app", Status: "pending", Expires: s.now().Add(requestTTL), redirectURI: "https://app.example/cb"}

			switch status {
			case "denied":
				put(t, s, "request", *req)
				if err := s.Deny("request"); err != nil {
					t.Fatal(err)
				}
			case "approved":
				req.Status = "approved"
				put(t, s, "request", *req)
			case "expired":
				req.Expires = s.now().Add(-time.Second)
				put(t, s, "request", *req)
			}
			if err := s.Approve("request", "", ""); !hub.IsCode(err, "not_found") {
				t.Fatalf("approve: %v", err)
			}
			if agents := s.hub.Agents(); len(agents) != 0 {
				t.Fatalf("rejected approval created %d agents", len(agents))
			}
		})
	}
}

func TestApproveAndDenyClaimTheSameRequest(t *testing.T) {
	s, _ := testServer(t)
	w := registration(s)
	if w.Code != 201 {
		t.Fatal(w.Code, w.Body.String())
	}
	var reg client
	if err := json.Unmarshal(w.Body.Bytes(), &reg); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		name := fmt.Sprintf("app-%d", i)
		put(t, s, name, Request{ClientID: reg.ID, ClientName: name, Status: "pending", Expires: s.now().Add(requestTTL), redirectURI: "https://app.example/cb"})
		start := make(chan struct{})
		approved, denied := make(chan error, 1), make(chan error, 1)
		go func() { <-start; approved <- s.Approve(name, "", "") }()
		go func() { <-start; denied <- s.Deny(name) }()
		close(start)
		approveErr, denyErr := <-approved, <-denied
		var agentErr error = &hub.Error{Code: "not_found"}
		for _, r := range s.hub.Agents() {
			if r.Name == name {
				agentErr = nil
			}
		}
		if approveErr == nil {
			if !hub.IsCode(denyErr, "not_found") || agentErr != nil {
				t.Fatalf("approved: deny=%v agent=%v", denyErr, agentErr)
			}
		} else if !hub.IsCode(approveErr, "not_found") || denyErr != nil || !hub.IsCode(agentErr, "not_found") {
			t.Fatalf("denied: approve=%v deny=%v agent=%v", approveErr, denyErr, agentErr)
		}
	}
}

func gateClock(t *testing.T, s *Server, call int) (<-chan struct{}, func()) {
	t.Helper()
	entered, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	t.Cleanup(release)
	now := s.now()
	calls := 0
	s.nowFor = func() time.Time {
		calls++
		if calls == call {
			close(entered)
			<-resume
		}
		return now
	}
	return entered, release
}

func TestAuthenticateDoesNotRebindRemovedAgent(t *testing.T) {
	s, _ := testServer(t)
	_, tokens := issueTokens(t, s)
	original := s.hub.Agents()[0].ID
	entered, release := gateClock(t, s, 1)
	done := make(chan bool, 1)
	go func() {
		_, ok, err := s.Authenticate(httptest.NewRequest("GET", "https://hub.example/mcp", nil), tokens["access_token"])
		if err != nil {
			t.Error(err)
		}
		done <- ok
	}()
	<-entered
	if err := s.hub.RemoveAgent(original); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.hub.AddAgent(hub.AgentInput{Name: ptr("app")}); err != nil {
		t.Fatal(err)
	}
	release()
	if <-done {
		t.Fatal("old access token authenticated as the replacement agent")
	}
}

func TestApproveDoesNotGrantReplacementAgent(t *testing.T) {
	s, _ := testServer(t)
	_, _ = issueTokens(t, s)
	req := get(t, s, "request")
	req.Status = "pending"
	put(t, s, "second", req)
	agent := s.hub.Agents()[0].ID
	entered, release := gateClock(t, s, 2)
	done := make(chan error, 1)
	go func() { done <- s.Approve("second", "@"+s.hub.Agents()[0].Handle, "") }()
	<-entered
	old, _ := s.hub.Agent(agent)
	nameOfAgent := old.Name
	if err := s.hub.RemoveAgent(agent); err != nil {
		t.Fatal(err)
	}
	replacement, _, err := s.hub.AddAgent(hub.AgentInput{Name: ptr(nameOfAgent)})
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; !hub.IsCode(err, "not_found") {
		t.Errorf("approve removed agent: %v", err)
	}
	if replacement, err := s.hub.Agent(replacement.ID); err != nil || replacement.Name != nameOfAgent {
		t.Fatalf("replacement agent lost: %+v, %v", replacement, err)
	}
	if get(t, s, "second").Status != "pending" {
		t.Error("rejected approval issued a redirect")
	}
	grants, err := s.Grants()
	if err != nil || len(grants) != 1 {
		t.Fatalf("grants=%d err=%v", len(grants), err)
	}
}

func TestApproveGrantFailureCleansUpOnlyNewAgent(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
			s, _ := testServer(t)
			_, _ = issueTokens(t, s)
			req := get(t, s, "request")
			req.Status = "pending"
			put(t, s, "second", req)
			agent, name := "", "new-app"
			if existing {
				agent, name = s.hub.Agents()[0].ID, ""
			}
			mustExec(t, s, `ALTER TABLE oauth_grant ADD CONSTRAINT "simulated grant write failure" CHECK (false) NOT VALID`)
			if err := s.Approve("second", agent, name); err == nil || !strings.Contains(err.Error(), "simulated grant write failure") {
				t.Fatalf("approve grant failure: %v", err)
			}
			if len(s.hub.Agents()) != 1 {
				t.Fatal("failed approval left a new agent")
			}
			if _, err := s.hub.Agent(s.hub.Agents()[0].ID); err != nil {
				t.Fatalf("failed approval removed existing agent: %v", err)
			}
			grants, err := s.Grants()
			if err != nil {
				t.Fatal(err)
			}
			if get(t, s, "second").Status != "pending" || len(grants) != 1 {
				t.Fatal("failed approval changed request or grants")
			}
			mustExec(t, s, `ALTER TABLE oauth_grant DROP CONSTRAINT "simulated grant write failure"`)
			if err := s.Approve("second", agent, name); err != nil {
				t.Fatalf("retry approval: %v", err)
			}
			req = get(t, s, "second")
			if req.Status != "approved" {
				t.Fatalf("retry status: %s", req.Status)
			}
		})
	}
}

func TestApproveGeneratesNewIDForSameName(t *testing.T) {
	s, _ := testServer(t)
	_, _ = issueTokens(t, s)
	old := s.hub.Agents()[0]
	if err := s.hub.RemoveAgent(old.ID); err != nil {
		t.Fatal(err)
	}
	req := get(t, s, "request")
	req.Status = "pending"
	put(t, s, "second", req)
	if err := s.Approve("second", "", old.Name); err != nil {
		t.Fatal(err)
	}
	agents := s.hub.Agents()
	if len(agents) != 1 || agents[0].ID == old.ID || agents[0].Name != old.Name {
		t.Fatalf("OAuth replacement: %+v", agents)
	}
}

func ptr(s string) *string { return &s }

func TestCleanupPreservesRefreshReplayEvidence(t *testing.T) {
	s, _ := testServer(t)
	now := time.Now()
	s.nowFor = func() time.Time { return now }
	f, tokens := issueTokens(t, s)
	now = now.Add(time.Hour)
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": f["client_id"], "refresh_token": {tokens["refresh_token"]}}
	if w := tokenRequest(s, refresh); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	now = now.Add(refreshTTL - time.Hour)
	check := func(tokens, clients int) {
		t.Helper()
		if err := s.Cleanup(t.Context()); err != nil {
			t.Fatal(err)
		}
		var n, c int
		if err := s.db.QueryRow("SELECT (SELECT count(*) FROM oauth_token),(SELECT count(*) FROM oauth_client)").Scan(&n, &c); err != nil || n != tokens || c != clients {
			t.Fatal(n, c, err)
		}
	}
	check(2, 1)
	if w := tokenRequest(s, refresh); w.Code != 400 {
		t.Fatal(w.Body.String())
	}
	grants, err := s.Grants()
	if err != nil || len(grants) != 1 || grants[0].Revoked == nil {
		t.Fatal(grants, err)
	}
	now = now.Add(time.Hour)
	check(0, 0)
}
