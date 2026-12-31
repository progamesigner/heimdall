// Package oauth makes the hub its own OAuth 2.1 authorization server, as the MCP
// authorization spec (2026-07-28) describes, for clients that only connect with OAuth
// (ChatGPT, Gemini, Muse). The owner approves every connection and picks the agent
// it acts as. Clients register by Client ID Metadata Document or dynamic registration.
package oauth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"

	"github.com/progamesigner/heimdall/internal/db/heimdall/public/table"
	"github.com/progamesigner/heimdall/internal/hub"
	"github.com/progamesigner/heimdall/internal/netguard"
	"github.com/progamesigner/heimdall/internal/store"
)

const (
	Scope             = "heimdall"
	accessTTL         = time.Hour
	refreshTTL        = 60 * 24 * time.Hour
	codeTTL           = 5 * time.Minute
	requestTTL        = 15 * time.Minute
	cimdTTL           = 10 * time.Minute
	maxClients        = 1000
	maxCIMD           = 128
	registrationTTL   = 24 * time.Hour
	registrationBurst = 20
	maxAttempts       = 5
)

type Config struct {
	// Issuer is the public base URL, e.g. https://heimdall.example.com. Empty: taken from each request.
	Issuer     string
	OwnerToken string
	// AllowInsecure lets Client ID Metadata Documents come from http and private addresses. Tests only.
	AllowInsecure bool
}

// Request is an authorization waiting for the owner.
type Request struct {
	ID           string    `json:"id"`
	Code         string    `json:"code"`
	ClientID     string    `json:"clientId"`
	ClientName   string    `json:"clientName"`
	RedirectHost string    `json:"redirectHost"`
	Localhost    bool      `json:"localhost"`
	Created      time.Time `json:"created"`
	Expires      time.Time `json:"expires"`
	Status       string    `json:"status"`
	redirectURI  string
	state        string
	challenge    string
	resource     string
	issuer       string
	csrf         string
	nonce        string
}

type client struct {
	ID           string   `json:"client_id"`
	Name         string   `json:"client_name"`
	RedirectURIs []string `json:"redirect_uris"`
	secretHash   string
}

type Server struct {
	hub    *hub.Hub
	db     *sql.DB
	log    *slog.Logger
	cfg    Config
	fetch  *http.Client
	mu     sync.Mutex
	cimd   map[string]cimdEntry
	nowFor func() time.Time
}

type cimdEntry struct {
	c       client
	fetched time.Time
}

func New(h *hub.Hub, db *sql.DB, log *slog.Logger, cfg Config) *Server {
	cfg.Issuer = strings.TrimRight(cfg.Issuer, "/")
	s := &Server{hub: h, db: db, log: log, cfg: cfg, fetch: netguard.Client(10 * time.Second),
		cimd: map[string]cimdEntry{}, nowFor: time.Now}
	if cfg.AllowInsecure {
		s.fetch = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return s
}

func (s *Server) now() time.Time { return s.nowFor() }

func random(prefix string, n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

func hash(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

// Issuer is the authorization server's identifier for a request on the public port.
func (s *Server) Issuer(r *http.Request) string {
	if s.cfg.Issuer != "" {
		return s.cfg.Issuer
	}
	// OAuth needs https off this machine, and some tunnels terminate TLS without saying so.
	scheme := "https"
	proto := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]))
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	if r.TLS == nil && (proto == "http" || (proto == "" && isLoopback(strings.Trim(host, "[]")))) {
		scheme = "http"
	}
	return scheme + "://" + r.Host
}

// Resource is the canonical URI of the MCP endpoint, the audience of every access token.
func (s *Server) Resource(r *http.Request) string { return s.Issuer(r) + "/mcp" }

func (s *Server) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", s.protectedResource)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", s.protectedResource)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", s.serverMetadata)
	mux.HandleFunc("GET /.well-known/openid-configuration", s.serverMetadata)
	mux.HandleFunc("POST /oauth/register", s.register)
	mux.HandleFunc("GET /oauth/authorize", s.authorize)
	mux.HandleFunc("POST /oauth/authorize", s.consent)
	mux.HandleFunc("GET /oauth/authorize/continue", s.continueAuth)
	mux.HandleFunc("GET /oauth/authorize/approve", s.approveForm)
	mux.HandleFunc("POST /oauth/token", s.token)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) protectedResource(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 s.Resource(r),
		"authorization_servers":    []string{s.Issuer(r)},
		"scopes_supported":         []string{Scope},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "Heimdall",
	})
}

func (s *Server) serverMetadata(w http.ResponseWriter, r *http.Request) {
	iss := s.Issuer(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         iss,
		"authorization_endpoint":                         iss + "/oauth/authorize",
		"token_endpoint":                                 iss + "/oauth/token",
		"registration_endpoint":                          iss + "/oauth/register",
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none", "client_secret_post", "client_secret_basic"},
		"scopes_supported":                               []string{Scope},
		"client_id_metadata_document_supported":          true,
		"authorization_response_iss_parameter_supported": true,
	})
}

// Challenge answers an unauthenticated MCP request so the client can discover how to sign in.
func (s *Server) Challenge(w http.ResponseWriter, r *http.Request, invalid bool) {
	v := fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp", scope="%s"`, s.Issuer(r), Scope)
	if invalid {
		v += `, error="invalid_token"`
	}
	w.Header().Set("WWW-Authenticate", v)
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token"})
}

// Authenticate maps an OAuth access token to its agent, if it was issued for this resource.
func (s *Server) Authenticate(r *http.Request, token string) (hub.Agent, bool, error) {
	var id, resource string
	var expires time.Time
	t, g := table.OAuthToken, table.OAuthGrant
	query, args := pg.SELECT(g.Agent, g.Resource, t.ExpiresAt).FROM(t.INNER_JOIN(g, g.ID.EQ(t.GrantID))).
		WHERE(t.Hash.EQ(pg.String(hash(token))).AND(t.Kind.EQ(pg.String("access"))).AND(g.RevokedAt.IS_NULL())).Sql()
	err := s.db.QueryRowContext(r.Context(), query, args...).Scan(&id, &resource, &expires)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return hub.Agent{}, false, err
	}
	if errors.Is(err, sql.ErrNoRows) || !s.now().Before(expires) || resource != s.Resource(r) {
		return hub.Agent{}, false, nil
	}
	// Agent IDs are never reused, so a removed agent's token cannot reach its successor.
	agent, err := s.hub.Agent(id)
	return agent, err == nil, nil
}

// ---- client registration ----

func validRedirect(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || strings.Contains(raw, "#") || !validURLHost(u) {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		return isLoopback(u.Hostname())
	}
	return false
}

func isLoopback(host string) bool { return host == "localhost" || host == "127.0.0.1" || host == "::1" }

func validURLHost(u *url.URL) bool {
	if u.Hostname() == "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		_, err := strconv.ParseUint(port, 10, 16)
		return err == nil
	}
	return true
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RedirectURIs []string `json:"redirect_uris"`
		ClientName   string   `json:"client_name"`
		AuthMethod   string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata", "error_description": "body must be JSON"})
		return
	}
	if len(in.RedirectURIs) == 0 || len(in.RedirectURIs) > 10 || slices.ContainsFunc(in.RedirectURIs, func(u string) bool { return !validRedirect(u) }) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_redirect_uri", "error_description": "redirect_uris must be 1 to 10 https or localhost URLs"})
		return
	}
	name := strings.TrimSpace(in.ClientName)
	if name == "" {
		name = "Unnamed client"
	}
	name = clip(name)
	method := in.AuthMethod
	if method == "" {
		method = "none"
	}
	if method != "none" && method != "client_secret_post" && method != "client_secret_basic" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata", "error_description": "token_endpoint_auth_method must be none, client_secret_post or client_secret_basic"})
		return
	}
	tx, err := store.Begin(r.Context(), s.db)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	defer tx.Rollback()
	now := s.now()
	if err := cleanupClients(r.Context(), tx, now); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	var n, recent int
	c := table.OAuthClient
	burst := pg.CASE().WHEN(c.CreatedAt.GT(pg.TimestampzT(now.Add(-time.Minute)))).THEN(c.ID)
	query, args := pg.SELECT(pg.COUNT(c.ID), pg.COUNT(burst)).FROM(c).Sql()
	if err := tx.QueryRowContext(r.Context(), query, args...).Scan(&n, &recent); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	if recent >= registrationBurst {
		w.Header().Set("Retry-After", "60")
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "temporarily_unavailable"})
		return
	}
	if n >= maxClients {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata", "error_description": "too many registered clients"})
		return
	}
	id := random("rc_", 18)
	secret, secretHash := "", ""
	if method != "none" {
		secret = random("rcs_", 32)
		secretHash = hash(secret)
	}
	uris, _ := json.Marshal(in.RedirectURIs)
	if _, err := c.INSERT(c.ID, c.SecretHash, c.Name, c.RedirectUris, c.CreatedAt).
		VALUES(id, secretHash, name, string(uris), now).ExecContext(r.Context(), tx); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	if err := tx.Commit(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	out := map[string]any{
		"client_id": id, "client_name": name, "redirect_uris": in.RedirectURIs, "client_id_issued_at": now.Unix(),
		"token_endpoint_auth_method": method, "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
	}
	if secret != "" {
		out["client_secret"], out["client_secret_expires_at"] = secret, 0
	}
	writeJSON(w, http.StatusCreated, out)
}

func clip(name string) string {
	r := []rune(name)
	return string(r[:min(len(r), 100)])
}

func isMetadataURL(id string, insecure bool) bool {
	u, err := url.Parse(id)
	if err != nil || !validURLHost(u) || u.Path == "" || u.Path == "/" || strings.Contains(id, "#") {
		return false
	}
	return u.Scheme == "https" || (insecure && u.Scheme == "http")
}

var (
	errClientLookup = errors.New("client database unavailable")
	errClientFetch  = errors.New("cannot fetch client metadata")
)

func (s *Server) client(r *http.Request, id string) (client, error) {
	if isMetadataURL(id, s.cfg.AllowInsecure) {
		return s.metadataClient(r, id)
	}
	var c client
	var uris string
	clients, g := table.OAuthClient, table.OAuthGrant
	hasGrant := pg.EXISTS(pg.SELECT(g.ID).FROM(g).WHERE(g.ClientID.EQ(clients.ID)))
	query, args := pg.SELECT(clients.ID, clients.Name, clients.RedirectUris, clients.SecretHash).FROM(clients).
		WHERE(clients.ID.EQ(pg.String(id)).AND(clients.CreatedAt.GT(pg.TimestampzT(s.now().Add(-registrationTTL))).OR(hasGrant))).Sql()
	err := s.db.QueryRowContext(r.Context(), query, args...).Scan(&c.ID, &c.Name, &uris, &c.secretHash)
	if errors.Is(err, sql.ErrNoRows) {
		return client{}, errors.New("unknown client_id")
	}
	if err != nil || json.Unmarshal([]byte(uris), &c.RedirectURIs) != nil {
		return client{}, errClientLookup
	}
	return c, nil
}

// metadataClient fetches a Client ID Metadata Document: the client_id is the URL of its own description.
func (s *Server) metadataClient(r *http.Request, id string) (client, error) {
	s.mu.Lock()
	s.gcLocked()
	e, ok := s.cimd[id]
	s.mu.Unlock()
	if ok && s.now().Sub(e.fetched) < cimdTTL {
		return e.c, nil
	}
	req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, id, nil)
	req.Header.Set("Accept", "application/json")
	res, err := s.fetch.Do(req)
	if err != nil {
		return client{}, fmt.Errorf("%w: %w", errClientFetch, err)
	}
	defer res.Body.Close()
	if res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests {
		return client{}, fmt.Errorf("%w: HTTP %d", errClientFetch, res.StatusCode)
	}
	if res.StatusCode != http.StatusOK {
		return client{}, fmt.Errorf("client metadata returned HTTP %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 64*1024))
	if err != nil {
		return client{}, fmt.Errorf("%w: %w", errClientFetch, err)
	}
	var c client
	if err := json.Unmarshal(body, &c); err != nil {
		return client{}, errors.New("client metadata is not JSON")
	}
	if c.ID != id {
		return client{}, errors.New("client metadata client_id does not match its URL")
	}
	if len(c.RedirectURIs) == 0 || slices.ContainsFunc(c.RedirectURIs, func(u string) bool { return !validRedirect(u) }) {
		return client{}, errors.New("client metadata redirect_uris must be https or localhost URLs")
	}
	if c.Name == "" {
		u, _ := url.Parse(id)
		c.Name = u.Host
	}
	c.Name = clip(c.Name)
	s.mu.Lock()
	s.gcLocked()
	if len(s.cimd) >= maxCIMD {
		oldest := ""
		for key, entry := range s.cimd {
			if oldest == "" || entry.fetched.Before(s.cimd[oldest].fetched) {
				oldest = key
			}
		}
		delete(s.cimd, oldest)
	}
	s.cimd[id] = cimdEntry{c: c, fetched: s.now()}
	s.mu.Unlock()
	return c, nil
}

// ---- authorization ----

var humanCode = regexp.MustCompile(`.{3}`)

func newHumanCode() string {
	const alphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return strings.Join(humanCode.FindAllString(string(b), -1), "-")
}

func (s *Server) gcLocked() {
	now := s.now()
	for id, entry := range s.cimd {
		if !now.Before(entry.fetched.Add(cimdTTL)) {
			delete(s.cimd, id)
		}
	}
}

func errorRedirect(redirectURI, state, iss, code, desc string) string {
	u, _ := url.Parse(redirectURI)
	q := u.Query()
	q.Set("error", code)
	if desc != "" {
		q.Set("error_description", desc)
	}
	if state != "" {
		q.Set("state", state)
	}
	q.Set("iss", iss)
	u.RawQuery = q.Encode()
	return u.String()
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	iss := s.Issuer(r)
	c, err := s.client(r, q.Get("client_id"))
	if errors.Is(err, errClientLookup) {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		s.page(w, http.StatusBadRequest, pageData{Title: "Cannot connect", Error: err.Error()})
		return
	}
	redirect := q.Get("redirect_uri")
	if redirect == "" && len(c.RedirectURIs) == 1 {
		redirect = c.RedirectURIs[0]
	}
	if !slices.Contains(c.RedirectURIs, redirect) {
		// Never redirect to an address the client did not register.
		s.page(w, http.StatusBadRequest, pageData{Title: "Cannot connect", Error: "redirect_uri is not registered for this client"})
		return
	}
	state := q.Get("state")
	fail := func(code, desc string) {
		http.Redirect(w, r, errorRedirect(redirect, state, iss, code, desc), http.StatusFound)
	}
	if q.Get("response_type") != "code" {
		fail("unsupported_response_type", "response_type must be code")
		return
	}
	if q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256" {
		fail("invalid_request", "PKCE with code_challenge_method S256 is required")
		return
	}
	resource := s.Resource(r)
	if res := strings.TrimRight(q.Get("resource"), "/"); res != "" && res != resource && res != iss {
		fail("invalid_target", "resource must be "+resource)
		return
	}
	u, _ := url.Parse(redirect)
	now := s.now()
	req := &Request{
		ID: random("ar_", 18), Code: newHumanCode(), ClientID: c.ID, ClientName: c.Name, RedirectHost: u.Host, Localhost: isLoopback(u.Hostname()),
		Created: now, Expires: now.Add(requestTTL), Status: "pending",
		redirectURI: redirect, state: state, challenge: q.Get("code_challenge"), resource: resource, issuer: iss, csrf: random("", 18),
	}
	if err := s.createRequest(req); err != nil {
		http.Error(w, "database unavailable", http.StatusInternalServerError)
		return
	}
	// A stable address, so reloading or auto-refreshing never opens another request.
	http.Redirect(w, r, "/oauth/authorize/continue?request="+req.ID, http.StatusSeeOther)
}

// approveForm asks for the owner token; it does not refresh, so typing is never interrupted.
func (s *Server) approveForm(w http.ResponseWriter, r *http.Request) {
	snapshot, err := s.request(r.URL.Query().Get("request"))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "database unavailable", http.StatusInternalServerError)
		return
	}
	if err != nil || snapshot.Status != "pending" || s.now().After(snapshot.Expires) {
		s.continueAuth(w, r)
		return
	}
	s.consentPage(w, r, http.StatusOK, &snapshot, "")
}

func (s *Server) createRequest(r *Request) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	a := table.OAuthRequest
	now := pg.TimestampzT(s.now())
	if _, err := a.DELETE().WHERE(a.Expires.LT(now).AND(a.CodeExpires.IS_NULL().OR(a.CodeExpires.LT(now)))).Exec(tx); err != nil {
		return err
	}
	_, err = a.INSERT(a.ID, a.HumanCode, a.ClientID, a.ClientName, a.RedirectHost, a.Localhost,
		a.CreatedAt, a.Expires, a.Status, a.RedirectURI, a.State, a.Challenge, a.Resource, a.Issuer, a.Csrf).
		VALUES(r.ID, r.Code, r.ClientID, r.ClientName, r.RedirectHost, r.Localhost,
			r.Created, r.Expires, r.Status, r.redirectURI, r.state, r.challenge, r.resource, r.issuer, r.csrf).Exec(tx)
	if err != nil {
		return err
	}
	return notify(tx)
}

func bumpRevision(tx *sql.Tx) error {
	v := table.SchemaVersion
	_, err := v.UPDATE(v.Revision).SET(v.Revision.ADD(pg.Int(1))).WHERE(pg.Bool(true)).Exec(tx)
	return err
}

func notify(tx *sql.Tx) error {
	if err := bumpRevision(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func requestQuery() pg.SelectStatement {
	a := table.OAuthRequest
	return pg.SELECT(a.ID, a.HumanCode, a.ClientID, a.ClientName, a.RedirectHost, a.Localhost, a.CreatedAt, a.Expires, a.Status,
		a.RedirectURI, a.State, a.Challenge, a.Resource, a.Issuer, a.Csrf, pg.COALESCE(a.Nonce, pg.String(""))).FROM(a)
}

func scanRequest(row interface{ Scan(...any) error }) (Request, error) {
	var r Request
	err := row.Scan(&r.ID, &r.Code, &r.ClientID, &r.ClientName, &r.RedirectHost, &r.Localhost,
		&r.Created, &r.Expires, &r.Status, &r.redirectURI, &r.state, &r.challenge, &r.resource, &r.issuer, &r.csrf, &r.nonce)
	return r, err
}

func (s *Server) request(id string) (Request, error) {
	return scanRequest(store.Row(s.db, requestQuery().WHERE(table.OAuthRequest.ID.EQ(pg.String(id)))))
}

func (s *Server) Pending() ([]Request, error) {
	a := table.OAuthRequest
	query, args := requestQuery().WHERE(a.Status.EQ(pg.String("pending")).AND(a.Expires.GT_EQ(pg.TimestampzT(s.now())))).ORDER_BY(a.CreatedAt.ASC()).Sql()
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Request
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func closed(id string) error {
	return &hub.Error{Code: "not_found", Message: "no pending connection " + id}
}

func (s *Server) Approve(id, agent, name string) error {
	req, err := s.request(id)
	if errors.Is(err, sql.ErrNoRows) {
		return closed(id)
	}
	if err != nil {
		return err
	}
	if req.Status != "pending" || s.now().After(req.Expires) {
		return closed(id)
	}
	if name == "" {
		name = req.ClientName
	}
	if agent != "" {
		// Settle who a handle means now, before waiting for the lock lets it change hands.
		if err := s.hub.Sync(context.Background()); err != nil {
			return err
		}
		a, err := s.hub.Agent(agent)
		if err != nil {
			return err
		}
		agent = a.ID
	}
	grant := random("gr_", 12)
	now := s.now()
	return s.hub.Grant(agent, name, func(tx *sql.Tx, as string) error {
		a, g := table.OAuthRequest, table.OAuthGrant
		res, err := a.UPDATE(a.Status, a.GrantID, a.Nonce, a.Expires).SET("approved", grant, random("", 32), now.Add(requestTTL)).
			WHERE(a.ID.EQ(pg.String(id)).AND(a.Status.EQ(pg.String("pending"))).AND(a.Expires.GT_EQ(pg.TimestampzT(now)))).Exec(tx)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return closed(id)
		}
		if _, err := g.INSERT(g.ID, g.ClientID, g.ClientName, g.RedirectHost, g.Agent, g.Resource, g.CreatedAt).
			VALUES(grant, req.ClientID, req.ClientName, req.RedirectHost, as, req.resource, now).Exec(tx); err != nil {
			return err
		}
		return bumpRevision(tx)
	})
}

func (s *Server) target(id string) (string, error) {
	req, err := s.request(id)
	if err != nil {
		return "", err
	}
	if s.now().After(req.Expires) {
		return "", nil
	}
	if req.Status == "denied" {
		return errorRedirect(req.redirectURI, req.state, req.issuer, "access_denied", "the owner declined"), nil
	}
	if req.Status != "approved" {
		return "", nil
	}
	// A repeated redirect reproduces the same code without storing it or extending its lifetime.
	mac := hmac.New(sha256.New, []byte(s.cfg.OwnerToken))
	fmt.Fprintf(mac, "heimdall/oauth/authorization-code/v1/%s/%s", id, req.nonce)
	code := "rac_" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:24])
	a := table.OAuthRequest
	if _, err := a.UPDATE(a.CodeHash, a.CodeExpires).SET(hash(code), s.now().Add(codeTTL)).
		WHERE(a.ID.EQ(pg.String(id)).AND(a.CodeHash.IS_NULL())).Exec(s.db); err != nil {
		return "", err
	}
	u, _ := url.Parse(req.redirectURI)
	q := u.Query()
	q.Set("code", code)
	if req.state != "" {
		q.Set("state", req.state)
	}
	q.Set("iss", req.issuer)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (s *Server) Deny(id string) error {
	_, err := s.reject(id, 0)
	return err
}

func (s *Server) reject(id string, limit int) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var denied bool
	a := table.OAuthRequest
	attempts := a.Attempts.ADD(pg.Int(1))
	status := pg.CASE().WHEN(attempts.GT_EQ(pg.Int(int64(limit)))).THEN(pg.String("denied")).ELSE(a.Status)
	err = store.Row(tx, a.UPDATE(a.Attempts, a.Status).SET(attempts, status).
		WHERE(a.ID.EQ(pg.String(id)).AND(a.Status.EQ(pg.String("pending")))).RETURNING(a.Status.EQ(pg.String("denied")))).Scan(&denied)
	if errors.Is(err, sql.ErrNoRows) {
		return false, closed(id)
	}
	if err != nil {
		return false, err
	}
	if denied {
		return true, notify(tx)
	}
	return false, tx.Commit()
}

func (s *Server) consent(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	if err := r.ParseForm(); err != nil {
		s.page(w, http.StatusBadRequest, pageData{Title: "Cannot connect", Error: "bad form"})
		return
	}
	id := r.PostForm.Get("request")
	snapshot, err := s.request(id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "database unavailable", http.StatusInternalServerError)
		return
	}
	if err != nil || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf")), []byte(snapshot.csrf)) != 1 {
		s.page(w, http.StatusBadRequest, pageData{Title: "Cannot connect", Error: "This request has expired. Start a new connection from your app."})
		return
	}
	if snapshot.Status != "pending" {
		s.continueAuth(w, r)
		return
	}
	if r.PostForm.Get("action") == "deny" {
		if err := s.Deny(id); err != nil && !hub.IsCode(err, "not_found") {
			http.Error(w, "database unavailable", http.StatusInternalServerError)
			return
		}
		s.redirectFor(w, r, id)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.PostForm.Get("owner_token")), []byte(s.cfg.OwnerToken)) != 1 || s.cfg.OwnerToken == "" {
		tooMany, err := s.reject(id, maxAttempts)
		if err != nil && !hub.IsCode(err, "not_found") {
			http.Error(w, "database unavailable", http.StatusInternalServerError)
			return
		}
		if tooMany || err != nil {
			s.redirectFor(w, r, id)
			return
		}
		s.consentPage(w, r, http.StatusUnauthorized, &snapshot, "Incorrect owner token. Check the token on the machine running Heimdall and try again.")
		return
	}
	agent, name := strings.TrimSpace(r.PostForm.Get("agent")), ""
	if agent == "" {
		name = strings.TrimSpace(r.PostForm.Get("name"))
	}
	if err := s.Approve(id, agent, name); err != nil {
		s.consentPage(w, r, http.StatusBadRequest, &snapshot, err.Error())
		return
	}
	s.redirectFor(w, r, id)
}

func (s *Server) redirectFor(w http.ResponseWriter, r *http.Request, id string) {
	target, err := s.target(id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "database unavailable", http.StatusInternalServerError)
		return
	}
	if target == "" {
		s.page(w, http.StatusBadRequest, pageData{Title: "Cannot connect", Error: "This request has expired. Start a new connection from your app."})
		return
	}
	http.Redirect(w, r, target, http.StatusFound)
}

// continueAuth finishes in the browser once the owner decided elsewhere (Herdr, CLI).
func (s *Server) continueAuth(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("request")
	if id == "" {
		id = r.PostFormValue("request")
	}
	snapshot, err := s.request(id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "database unavailable", http.StatusInternalServerError)
		return
	}
	switch {
	case err != nil || s.now().After(snapshot.Expires):
		s.page(w, http.StatusBadRequest, pageData{Title: "Cannot connect", Error: "This request has expired. Start a new connection from your app."})
	case snapshot.Status == "pending":
		s.page(w, http.StatusOK, pageData{Title: "Review connection", Request: &snapshot, CSRF: snapshot.csrf, Waiting: true})
	default:
		s.redirectFor(w, r, id)
	}
}

// ---- tokens ----

type tokenError struct {
	status      int
	code, desc  string
	revokeGrant string
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	f := r.PostForm
	clientID, secret, basic := r.BasicAuth()
	if !basic {
		clientID, secret = f.Get("client_id"), f.Get("client_secret")
	} else {
		clientID, _ = url.QueryUnescape(clientID)
		secret, _ = url.QueryUnescape(secret)
	}
	c, err := s.client(r, clientID)
	if errors.Is(err, errClientLookup) || errors.Is(err, errClientFetch) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "server_error"})
		return
	}
	if err != nil || (c.secretHash != "" && subtle.ConstantTimeCompare([]byte(hash(secret)), []byte(c.secretHash)) != 1) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	tx, err := store.Begin(r.Context(), s.db)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	defer tx.Rollback()
	var grant string
	var terr *tokenError
	switch f.Get("grant_type") {
	case "authorization_code":
		grant, terr = s.exchangeCode(tx, c, f)
	case "refresh_token":
		grant, terr = s.refresh(tx, c, f)
	default:
		terr = &tokenError{status: http.StatusBadRequest, code: "unsupported_grant_type"}
	}
	if terr != nil {
		if terr.revokeGrant != "" {
			_, err = revokeGrant(terr.revokeGrant, s.now()).Exec(tx)
		}
		if err != nil || tx.Commit() != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
			return
		}
		writeJSON(w, terr.status, map[string]string{"error": terr.code, "error_description": terr.desc})
		return
	}
	access, refreshTok := random("rat_", 32), random("rrt_", 32)
	now := s.now()
	t := table.OAuthToken
	_, err = t.INSERT(t.Hash, t.GrantID, t.Kind, t.ExpiresAt).
		VALUES(hash(access), grant, "access", now.Add(accessTTL)).
		VALUES(hash(refreshTok), grant, "refresh", now.Add(refreshTTL)).Exec(tx)
	if err != nil {
		s.log.Error("store tokens", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	if err := tx.Commit(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": access, "token_type": "Bearer", "expires_in": int(accessTTL.Seconds()), "refresh_token": refreshTok, "scope": Scope,
	})
}

var verifierPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

func (s *Server) exchangeCode(tx *sql.Tx, c client, f url.Values) (string, *tokenError) {
	h := hash(f.Get("code"))
	invalid := &tokenError{status: http.StatusBadRequest, code: "invalid_grant", desc: "the code is invalid, expired or used"}
	failure := &tokenError{status: http.StatusInternalServerError, code: "server_error"}
	now := s.now()
	spent := table.OAuthSpentCode
	if _, err := spent.DELETE().WHERE(spent.ExpiresAt.LT_EQ(pg.TimestampzT(now))).Exec(tx); err != nil {
		return "", failure
	}
	var grant, clientID, redirectURI, challenge, resource string
	err := store.Row(tx, pg.SELECT(spent.GrantID).FROM(spent).WHERE(spent.Hash.EQ(pg.String(h)))).Scan(&grant)
	if err == nil {
		invalid.revokeGrant = grant
		return "", invalid
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", failure
	}
	a := table.OAuthRequest
	err = store.Row(tx, pg.SELECT(a.GrantID, a.ClientID, a.RedirectURI, a.Challenge, a.Resource).FROM(a).
		WHERE(a.CodeHash.EQ(pg.String(h)).AND(a.CodeExpires.GT_EQ(pg.TimestampzT(now))))).Scan(&grant, &clientID, &redirectURI, &challenge, &resource)
	if errors.Is(err, sql.ErrNoRows) {
		return "", invalid
	}
	if err != nil {
		return "", failure
	}
	if _, err := spent.INSERT(spent.Hash, spent.GrantID, spent.ExpiresAt).VALUES(h, grant, now.Add(refreshTTL)).Exec(tx); err != nil {
		return "", failure
	}
	if clientID != c.ID {
		return "", invalid
	}
	if ru := f.Get("redirect_uri"); ru != "" && ru != redirectURI {
		return "", &tokenError{status: http.StatusBadRequest, code: "invalid_grant", desc: "redirect_uri does not match"}
	}
	v := f.Get("code_verifier")
	sum := sha256.Sum256([]byte(v))
	if !verifierPattern.MatchString(v) || base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
		return "", &tokenError{status: http.StatusBadRequest, code: "invalid_grant", desc: "code_verifier does not match"}
	}
	if res := strings.TrimRight(f.Get("resource"), "/"); res != "" && res != resource && res+"/mcp" != resource {
		return "", &tokenError{status: http.StatusBadRequest, code: "invalid_target"}
	}
	return grant, nil
}

func (s *Server) refresh(tx *sql.Tx, c client, f url.Values) (string, *tokenError) {
	var grant, clientID string
	var expires time.Time
	var used, revoked sql.NullTime
	t, g := table.OAuthToken, table.OAuthGrant
	digest := pg.String(hash(f.Get("refresh_token")))
	err := store.Row(tx, pg.SELECT(t.GrantID, g.ClientID, t.ExpiresAt, t.UsedAt, g.RevokedAt).
		FROM(t.INNER_JOIN(g, g.ID.EQ(t.GrantID))).WHERE(t.Hash.EQ(digest).AND(t.Kind.EQ(pg.String("refresh"))))).Scan(&grant, &clientID, &expires, &used, &revoked)
	invalid := &tokenError{status: http.StatusBadRequest, code: "invalid_grant", desc: "the refresh token is invalid, expired or used"}
	failure := &tokenError{status: http.StatusInternalServerError, code: "server_error"}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", invalid
	case err != nil:
		return "", failure
	case revoked.Valid, clientID != c.ID:
		return "", invalid
	case used.Valid:
		// Refresh tokens rotate; seeing a used one again means it leaked.
		invalid.revokeGrant = grant
		return "", invalid
	case !s.now().Before(expires):
		return "", invalid
	}
	res, err := t.UPDATE(t.UsedAt).SET(s.now()).WHERE(t.Hash.EQ(digest).AND(t.UsedAt.IS_NULL())).Exec(tx)
	if err != nil {
		return "", failure
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", failure
	}
	if n != 1 {
		invalid.revokeGrant = grant
		return "", invalid
	}
	return grant, nil
}

// ---- grants ----

type Grant struct {
	ID           string     `json:"id"`
	ClientID     string     `json:"clientId"`
	ClientName   string     `json:"clientName"`
	RedirectHost string     `json:"redirectHost"`
	Agent        string     `json:"agent"`
	Created      time.Time  `json:"created"`
	Revoked      *time.Time `json:"revoked,omitempty"`
}

func (s *Server) Grants() ([]Grant, error) {
	g := table.OAuthGrant
	query, args := pg.SELECT(g.ID, g.ClientID, g.ClientName, g.RedirectHost, g.Agent, g.CreatedAt, g.RevokedAt).FROM(g).ORDER_BY(g.CreatedAt.DESC()).Sql()
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		var created time.Time
		var revoked sql.NullTime
		if err := rows.Scan(&g.ID, &g.ClientID, &g.ClientName, &g.RedirectHost, &g.Agent, &created, &revoked); err != nil {
			return nil, err
		}
		g.Created = created.UTC()
		if revoked.Valid {
			t := revoked.Time.UTC()
			g.Revoked = &t
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func revokeGrant(id string, now time.Time) pg.UpdateStatement {
	g := table.OAuthGrant
	return g.UPDATE(g.RevokedAt).SET(now).WHERE(g.ID.EQ(pg.String(id)).AND(g.RevokedAt.IS_NULL()))
}

// Revoke ends a grant: its access and refresh tokens stop working at once.
func (s *Server) Revoke(id string) error {
	res, err := revokeGrant(id, s.now()).Exec(s.db)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return &hub.Error{Code: "not_found", Message: "no active connection " + id}
	}
	return nil
}

// Keep used refresh hashes while a replay could revoke a live token family.
func (s *Server) Cleanup(ctx context.Context) error {
	tx, err := store.Begin(ctx, s.db)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now()
	t, g := table.OAuthToken, table.OAuthGrant
	live := t.AS("live")
	active := pg.EXISTS(pg.SELECT(live.Hash).FROM(live.INNER_JOIN(g, g.ID.EQ(live.GrantID))).
		WHERE(live.GrantID.EQ(t.GrantID).AND(live.ExpiresAt.GT(pg.TimestampzT(now))).AND(live.UsedAt.IS_NULL()).AND(g.RevokedAt.IS_NULL())))
	if _, err := t.DELETE().WHERE(t.ExpiresAt.LT_EQ(pg.TimestampzT(now)).AND(t.UsedAt.IS_NULL().OR(pg.NOT(active)))).ExecContext(ctx, tx); err != nil {
		return err
	}
	if err := cleanupClients(ctx, tx, now); err != nil {
		return err
	}
	return tx.Commit()
}

func cleanupClients(ctx context.Context, tx *sql.Tx, now time.Time) error {
	c, g, a := table.OAuthClient, table.OAuthGrant, table.OAuthRequest
	active := pg.EXISTS(pg.SELECT(g.ID).FROM(g).WHERE(g.ClientID.EQ(c.ID).AND(g.RevokedAt.IS_NULL())))
	pending := pg.EXISTS(pg.SELECT(a.ID).FROM(a).WHERE(a.ClientID.EQ(c.ID).AND(a.Status.EQ(pg.String("pending"))).AND(a.Expires.GT_EQ(pg.TimestampzT(now)))))
	_, err := c.DELETE().WHERE(c.CreatedAt.LT_EQ(pg.TimestampzT(now.Add(-registrationTTL))).AND(pg.NOT(active)).AND(pg.NOT(pending))).ExecContext(ctx, tx)
	return err
}
