package oauth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type consentFlow struct {
	s        *Server
	mux      *http.ServeMux
	clientID string
	verifier string
}

func newConsentFlow(t *testing.T) *consentFlow {
	t.Helper()
	s, _ := testServer(t)
	w := registration(s)
	if w.Code != 201 {
		t.Fatal(w.Code, w.Body.String())
	}
	var reg client
	if err := json.Unmarshal(w.Body.Bytes(), &reg); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.Routes(mux)
	return &consentFlow{s: s, mux: mux, clientID: reg.ID, verifier: strings.Repeat("v", 43)}
}

func (f *consentFlow) get(path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, httptest.NewRequest("GET", "https://hub.example"+path, nil))
	return w
}

func (f *consentFlow) authorize(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	sum := sha256.Sum256([]byte(f.verifier))
	q := url.Values{"response_type": {"code"}, "client_id": {f.clientID}, "redirect_uri": {"https://app.example/cb"},
		"state": {"st"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}}
	return f.get("/oauth/authorize?" + q.Encode())
}

func onlyPending(t *testing.T, s *Server) Request {
	t.Helper()
	p := s.Pending()
	if len(p) != 1 {
		t.Fatalf("want one pending request, got %d", len(p))
	}
	return p[0]
}

func TestAuthorizeReloadKeepsOneRequestAndWaitsForApprovalElsewhere(t *testing.T) {
	f := newConsentFlow(t)
	w := f.authorize(t)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("authorize: %d %s", w.Code, w.Body.String())
	}
	req := onlyPending(t, f.s)
	loc := w.Header().Get("Location")
	if loc != "/oauth/authorize/continue?request="+req.ID {
		t.Fatalf("location %q", loc)
	}
	for range 3 {
		page := f.get(loc)
		if page.Code != 200 || !strings.Contains(page.Body.String(), `http-equiv="refresh"`) || !strings.Contains(page.Body.String(), req.Code) {
			t.Fatalf("waiting page: %d %s", page.Code, page.Body.String())
		}
	}
	onlyPending(t, f.s)
	if err := f.s.Approve(req.ID, "", "app"); err != nil {
		t.Fatal(err)
	}
	done := f.get(loc)
	if done.Code != http.StatusFound || !strings.HasPrefix(done.Header().Get("Location"), "https://app.example/cb?") {
		t.Fatalf("after approval: %d %q", done.Code, done.Header().Get("Location"))
	}
}

func TestOwnerTokenFormStaysAvailable(t *testing.T) {
	f := newConsentFlow(t)
	f.s.cfg.OwnerToken = "owner"
	loc := f.authorize(t).Header().Get("Location")
	req := onlyPending(t, f.s)
	if wait := f.get(loc).Body.String(); !strings.Contains(wait, "/oauth/authorize/approve?request="+req.ID) {
		t.Fatalf("waiting page has no link to the owner token form: %s", wait)
	}
	page := f.get("/oauth/authorize/approve?request=" + req.ID)
	body := page.Body.String()
	if page.Code != 200 || strings.Contains(body, `http-equiv="refresh"`) || !strings.Contains(body, `name="owner_token"`) {
		t.Fatalf("form: %d %s", page.Code, body)
	}
	csrf := f.s.reqs[req.ID].csrf
	form := url.Values{"request": {req.ID}, "csrf": {csrf}, "owner_token": {"owner"}, "resident": {"_new"}, "name": {"app"}, "action": {"approve"}}
	r := httptest.NewRequest("POST", "https://hub.example/oauth/authorize", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	if w.Code != http.StatusFound || !strings.HasPrefix(w.Header().Get("Location"), "https://app.example/cb?") {
		t.Fatalf("approve: %d %q", w.Code, w.Header().Get("Location"))
	}
}

func TestLateContinueAfterApprovalStillCompletes(t *testing.T) {
	f := newConsentFlow(t)
	now := time.Now()
	f.s.nowFor = func() time.Time { return now }
	loc := f.authorize(t).Header().Get("Location")
	req := onlyPending(t, f.s)
	now = now.Add(requestTTL - time.Minute)
	if err := f.s.Approve(req.ID, "", "app"); err != nil {
		t.Fatal(err)
	}
	// Past the request's original expiry and the code lifetime counted from approval.
	now = now.Add(codeTTL + 2*time.Minute)
	w := f.get(loc)
	if w.Code != http.StatusFound {
		t.Fatalf("continue: %d %s", w.Code, w.Body.String())
	}
	u, err := url.Parse(w.Header().Get("Location"))
	if err != nil || u.Query().Get("code") == "" || u.Query().Get("state") != "st" {
		t.Fatalf("redirect %q", w.Header().Get("Location"))
	}
	tok := tokenRequest(f.s, url.Values{"grant_type": {"authorization_code"}, "client_id": {f.clientID}, "code": {u.Query().Get("code")},
		"code_verifier": {f.verifier}, "redirect_uri": {"https://app.example/cb"}})
	if tok.Code != 200 {
		t.Fatalf("token: %d %s", tok.Code, tok.Body.String())
	}
}

func TestApprovedRequestStillExpiresEventually(t *testing.T) {
	f := newConsentFlow(t)
	now := time.Now()
	f.s.nowFor = func() time.Time { return now }
	loc := f.authorize(t).Header().Get("Location")
	req := onlyPending(t, f.s)
	if err := f.s.Approve(req.ID, "", "app"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(requestTTL + time.Second)
	if w := f.get(loc); w.Code != http.StatusBadRequest {
		t.Fatalf("continue after expiry: %d %q", w.Code, w.Header().Get("Location"))
	}
}

func TestWaitShowsExactCommandAndAllowsDecliningWithoutToken(t *testing.T) {
	f := newConsentFlow(t)
	wait := f.get(f.authorize(t).Header().Get("Location"))
	req := onlyPending(t, f.s)
	csrf := f.s.reqs[req.ID].csrf
	for _, want := range []string{"heimdall connect approve " + req.ID, req.Code, "app.example",
		`name="csrf" value="` + csrf + `"`, `name="action" value="deny"`} {
		if !strings.Contains(wait.Body.String(), want) {
			t.Errorf("missing %q", want)
		}
	}
	form := url.Values{"request": {req.ID}, "csrf": {csrf}, "action": {"deny"}}
	r := httptest.NewRequest("POST", "/oauth/authorize", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	if w.Code != http.StatusFound || !strings.Contains(w.Header().Get("Location"), "error=access_denied") {
		t.Fatalf("deny: %d %q", w.Code, w.Header().Get("Location"))
	}
}

func TestRetryKeepsIdentityButClearsToken(t *testing.T) {
	f := newConsentFlow(t)
	f.authorize(t)
	req := onlyPending(t, f.s)
	form := url.Values{"request": {req.ID}, "csrf": {f.s.reqs[req.ID].csrf}, "action": {"approve"},
		"resident": {"_new"}, "name": {"Work & notes"}, "owner_token": {"wrong-token"}}
	r := httptest.NewRequest("POST", "/oauth/authorize", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	body := w.Body.String()
	if w.Code != http.StatusUnauthorized || !strings.Contains(body, `value="Work &amp; notes"`) ||
		strings.Contains(body, "wrong-token") || !strings.Contains(body, `role="alert"`) {
		t.Fatal("retry should show an accessible error and restore only non-secret fields")
	}
}

func TestOptionalToolsBoundToGrant(t *testing.T) {
	f := newConsentFlow(t)
	f.s.cfg.OwnerToken = "owner"
	_, cli := issueTokens(t, f.s)
	id := f.s.hub.Residents()[0].ID
	f.s.cfg.ToolNames = func(resident string) []string {
		if resident == id {
			return []string{"read_project", "handoff"}
		}
		return nil
	}
	if got, err := f.s.AllowedTools(t.Context(), cli["access_token"]); err != nil || got != nil {
		t.Fatalf("CLI should retain legacy permissions: %#v, %v", got, err)
	}
	if _, err := f.s.AllowedTools(t.Context(), cli["refresh_token"]); err == nil {
		t.Fatal("accepted refresh token as access token")
	}
	approve := func(selected []string) string {
		t.Helper()
		f.authorize(t)
		req := onlyPending(t, f.s)
		page := f.get("/oauth/authorize/approve?request=" + req.ID).Body.String()
		if !strings.Contains(page, `select:has(option.r0:checked)~.grant0`) || !strings.Contains(page, `name="tools.`+id+`" value="read_project"`) || strings.Contains(page, `value="read_project" checked`) {
			t.Fatal("project access should be offered but unchecked")
		}
		form := url.Values{"request": {req.ID}, "csrf": {f.s.reqs[req.ID].csrf}, "owner_token": {"owner"},
			"resident": {id}, "action": {"approve"}, "tools." + id: selected, "tools.other": {"handoff"}}
		r := httptest.NewRequest("POST", "/oauth/authorize", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		f.mux.ServeHTTP(w, r)
		u, err := w.Result().Location()
		if err != nil {
			t.Fatal(w.Code, w.Body.String())
		}
		tok := tokenRequest(f.s, url.Values{"grant_type": {"authorization_code"}, "client_id": {f.clientID},
			"code": {u.Query().Get("code")}, "code_verifier": {f.verifier}, "redirect_uri": {"https://app.example/cb"}})
		var res struct {
			Access string `json:"access_token"`
		}
		if err := json.Unmarshal(tok.Body.Bytes(), &res); err != nil || res.Access == "" {
			t.Fatal(tok.Code, err)
		}
		return res.Access
	}
	token := approve([]string{"read_project", "read_project", "unknown"})
	none := approve(nil)
	if got, err := f.s.AllowedTools(t.Context(), none); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("unchecked: %#v, %v", got, err)
	}
	if got, err := f.s.AllowedTools(t.Context(), token); err != nil || len(got) != 1 || got[0] != "read_project" {
		t.Fatalf("selection: %#v, %v", got, err)
	}
	grants, err := f.s.Grants()
	if err != nil || len(grants) != 3 {
		t.Fatal("grant audit", err)
	}
	var legacy, empty, selected bool
	for _, g := range grants {
		switch {
		case g.Tools == nil:
			legacy = true
		case len(g.Tools) == 0:
			empty = true
		case len(g.Tools) == 1 && g.Tools[0] == "read_project":
			selected = true
		}
	}
	if !legacy || !empty || !selected {
		t.Fatal("missing grant details")
	}
	mustExec(t, f.s, "UPDATE oauth_grants SET revoked_ms=1")
	if _, err := f.s.AllowedTools(t.Context(), token); err == nil {
		t.Fatal("accepted revoked token")
	}
}
