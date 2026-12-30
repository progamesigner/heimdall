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

	"github.com/progamesigner/heimdall/internal/hub"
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
	p, err := s.Pending()
	if err != nil {
		t.Fatal(err)
	}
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
	csrf := req.csrf
	form := url.Values{"request": {req.ID}, "csrf": {csrf}, "owner_token": {"owner"}, "agent": {""}, "name": {"app"}, "action": {"approve"}}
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
	csrf := req.csrf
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
	form := url.Values{"request": {req.ID}, "csrf": {req.csrf}, "action": {"approve"},
		"agent": {""}, "name": {"Work & notes"}, "owner_token": {"wrong-token"}}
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

// Protects who your agents are: anyone can open the consent page, so it names none of them.
func TestConsentPageNamesNoAgents(t *testing.T) {
	f := newConsentFlow(t)
	f.s.cfg.OwnerToken = "owner"
	secret, _, err := f.s.hub.AddAgent(hub.AgentInput{Name: ptr("Hidden Name"), Handle: ptr("hidden-handle")})
	if err != nil {
		t.Fatal(err)
	}
	loc := f.authorize(t).Header().Get("Location")
	req := onlyPending(t, f.s)
	post := func(token, agent string) *httptest.ResponseRecorder {
		form := url.Values{"request": {req.ID}, "csrf": {req.csrf}, "action": {"approve"}, "agent": {agent}, "name": {"app"}, "owner_token": {token}}
		r := httptest.NewRequest("POST", "https://hub.example/oauth/authorize", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		f.mux.ServeHTTP(w, r)
		return w
	}
	taken, free := post("wrong", "@hidden-handle"), post("wrong", "@absent-handle")
	if taken.Code != 401 || strings.ReplaceAll(taken.Body.String(), "hidden-handle", "absent-handle") != free.Body.String() {
		t.Error("a wrong token reveals whether a handle is in use")
	}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"waiting page": f.get(loc), "form": f.get("/oauth/authorize/approve?request=" + req.ID), "wrong token": post("wrong", ""),
	} {
		for _, private := range []string{secret.ID, secret.Name, secret.Handle} {
			if strings.Contains(w.Body.String(), private) {
				t.Errorf("%s shows %q", name, private)
			}
		}
	}
	if w := post("owner", "@typo"); w.Code != 400 || !strings.Contains(w.Body.String(), "@typo") || len(f.s.hub.Agents()) != 1 {
		t.Fatalf("a mistyped handle: %d %s", w.Code, w.Body.String())
	}
	if w := post("owner", " @hidden-handle "); w.Code != http.StatusFound || !strings.HasPrefix(w.Header().Get("Location"), "https://app.example/cb?") {
		t.Fatalf("approve: %d %s", w.Code, w.Body.String())
	}
	if grants, err := f.s.Grants(); err != nil || len(grants) != 1 || grants[0].Agent != secret.ID {
		t.Fatalf("grants %+v %v", grants, err)
	}
}

func TestRedirectDoesNotRenewExpiredCode(t *testing.T) {
	f := newConsentFlow(t)
	now := time.Now()
	f.s.nowFor = func() time.Time { return now }
	loc := f.authorize(t).Header().Get("Location")
	req := onlyPending(t, f.s)
	if err := f.s.Approve(req.ID, "", "app"); err != nil {
		t.Fatal(err)
	}
	target := f.get(loc).Header().Get("Location")
	now = now.Add(codeTTL + time.Second)
	if f.get(loc).Header().Get("Location") != target {
		t.Fatal("redirect changed")
	}
	u, err := url.Parse(target)
	if err != nil || u.Query().Get("code") == "" {
		t.Fatal("missing code")
	}
	tok := tokenRequest(f.s, url.Values{"grant_type": {"authorization_code"}, "client_id": {f.clientID}, "code": {u.Query().Get("code")}, "code_verifier": {f.verifier}})
	if tok.Code != http.StatusBadRequest {
		t.Fatal("redirect renewed expired code")
	}
}
