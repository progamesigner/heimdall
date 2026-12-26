// Package server wires the hub to two listeners: the public port (MCP and OAuth; tunnel
// this one) and the private owner port.
package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/progamesigner/heimdall/internal/events"
	"github.com/progamesigner/heimdall/internal/hub"
	"github.com/progamesigner/heimdall/internal/huginn"
	"github.com/progamesigner/heimdall/internal/mcp"
	"github.com/progamesigner/heimdall/internal/oauth"
	"github.com/progamesigner/heimdall/internal/owner"
	"github.com/progamesigner/heimdall/internal/store"
	"github.com/progamesigner/heimdall/internal/wake"
)

type Config struct {
	Huginn     huginn.Config
	DataDir    string
	PublicAddr string // MCP and OAuth
	OwnerAddr  string
	PublicURL  string // OAuth issuer; empty: taken from each request
	OwnerToken string // empty: read or created in DataDir
	// AllowInsecure permits http and private addresses for callbacks and client metadata. Tests only.
	AllowInsecure bool
	Wake          wake.Options
	EventsBackoff func(n int) time.Duration
	Log           *slog.Logger
}

type Server struct {
	stopPoll   context.CancelFunc
	poll       sync.WaitGroup
	Hub        *hub.Hub
	Events     *events.Events
	Waker      *wake.Waker
	OAuth      *oauth.Server
	OwnerToken string
	PublicURL  string // where the public listener is, e.g. http://127.0.0.1:7841
	OwnerURL   string
	store      *store.Store
	lock       *os.File
	public     *http.Server
	owner      *http.Server
}

// OwnerToken reads the owner token from dataDir, creating it on first use.
func OwnerToken(dataDir string) (string, error) {
	path := filepath.Join(dataDir, "owner-token")
	if raw, err := os.ReadFile(path); err == nil {
		return strings.TrimSpace(string(raw)), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return "", err
	}
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	token := "ho_" + base64.RawURLEncoding.EncodeToString(b)
	return token, os.WriteFile(path, []byte(token+"\n"), 0o600)
}

func Start(ctx context.Context, cfg Config) (*Server, error) {
	if err := cfg.Huginn.Validate(); err != nil {
		return nil, err
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	lock, err := store.LockDataDir(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	started := false
	defer func() {
		if !started {
			_ = lock.Close()
		}
	}()
	if cfg.OwnerToken == "" {
		t, err := OwnerToken(cfg.DataDir)
		if err != nil {
			return nil, err
		}
		cfg.OwnerToken = t
	}
	if cfg.OwnerToken != "" && (cfg.OwnerToken == cfg.Huginn.DispatchToken || cfg.OwnerToken == cfg.Huginn.Token || cfg.OwnerToken == cfg.Huginn.Memory.Token) {
		return nil, errors.New("bridge credentials must differ from the owner token")
	}
	st, err := store.Open(ctx, filepath.Join(cfg.DataDir, "heimdall.db"))
	if err != nil {
		return nil, err
	}
	h, err := hub.New(ctx, st, cfg.Log)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	s := &Server{Hub: h, store: st, lock: lock, OwnerToken: cfg.OwnerToken}
	s.Events = events.New(h, st.DB(), cfg.Log, events.Options{AllowInsecure: cfg.AllowInsecure, Backoff: cfg.EventsBackoff})
	cfg.Wake.AllowInsecure = cfg.AllowInsecure
	bridge := &huginn.Bridge{Config: cfg.Huginn, Hub: h, DB: st.DB(), Log: cfg.Log}
	handler := &mcp.Handler{Bridge: bridge, Hub: h, Events: s.Events, Log: cfg.Log}
	s.OAuth = oauth.New(h, st.DB(), cfg.Log, oauth.Config{Issuer: cfg.PublicURL, OwnerToken: cfg.OwnerToken, AllowInsecure: cfg.AllowInsecure, ToolNames: handler.ToolNames})
	handler.OAuth = s.OAuth

	pub := http.NewServeMux()
	pub.Handle("/mcp", handler)
	pub.Handle("/mcp/{token}", handler)
	pub.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	s.OAuth.Routes(pub)

	own := http.NewServeMux()
	if bridge.DispatchToken != "" {
		own.Handle("/mcp", mcp.Private(h, bridge.DispatchToken, bridge.Residents))
	}
	(&owner.API{Hub: h, Events: s.Events, OAuth: s.OAuth, Token: cfg.OwnerToken, Log: cfg.Log}).Routes(own)

	pl, err := net.Listen("tcp", cfg.PublicAddr)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	ol, err := net.Listen("tcp", cfg.OwnerAddr)
	if err != nil {
		_ = pl.Close()
		_ = st.Close()
		return nil, err
	}
	s.PublicURL, s.OwnerURL = "http://"+pl.Addr().String(), "http://"+ol.Addr().String()
	s.public = &http.Server{Handler: pub, ReadHeaderTimeout: 10 * time.Second}
	s.owner = &http.Server{Handler: own, ReadHeaderTimeout: 10 * time.Second}
	s.Waker = wake.New(h, cfg.Log, cfg.Wake)
	if bridge.URL != "" {
		pollCtx, stop := context.WithCancel(ctx)
		s.stopPoll = stop
		s.poll.Go(func() { bridge.Poll(pollCtx) })
	}
	go func() { _ = s.public.Serve(pl) }()
	go func() { _ = s.owner.Serve(ol) }()
	started = true
	return s, nil
}

// DB is the hub's database, for inspection.
func (s *Server) DB() *sql.DB { return s.store.DB() }

// Close stops listening, lets deliveries and wakes finish, then closes the database.
func (s *Server) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.public.Shutdown(ctx)
	_ = s.owner.Shutdown(ctx)
	if s.stopPoll != nil {
		s.stopPoll()
		s.poll.Wait()
	}
	s.Waker.Stop()
	s.Events.Settle()
	err := s.store.Close()
	_ = s.lock.Close()
	return err
}
