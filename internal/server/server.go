// Package server wires the hub to two listeners: the public port (MCP and OAuth; tunnel
// this one) and the private owner port.
package server

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/progamesigner/heimdall/internal/events"
	"github.com/progamesigner/heimdall/internal/hub"
	"github.com/progamesigner/heimdall/internal/mcp"
	"github.com/progamesigner/heimdall/internal/oauth"
	"github.com/progamesigner/heimdall/internal/owner"
	"github.com/progamesigner/heimdall/internal/store"
	"github.com/progamesigner/heimdall/internal/wake"
)

type Config struct {
	Version     string
	DatabaseURL string
	PublicAddr  string // MCP and OAuth
	OwnerAddr   string
	PublicURL   string // OAuth issuer; empty: taken from each request
	OwnerToken  string
	// AllowInsecure permits http and private addresses for callbacks and client metadata. Tests only.
	AllowInsecure bool
	Wake          wake.Options
	EventsBackoff func(n int) time.Duration
	Log           *slog.Logger
}

type Server struct {
	Hub        *hub.Hub
	Events     *events.Events
	Waker      *wake.Waker
	OAuth      *oauth.Server
	OwnerToken string
	PublicURL  string // where the public listener is, e.g. http://127.0.0.1:7841
	OwnerURL   string
	store      *store.Store
	cancel     context.CancelFunc
	done       chan struct{}
	public     *http.Server
	owner      *http.Server
}

func Start(ctx context.Context, cfg Config) (*Server, error) {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.OwnerToken == "" {
		return nil, errors.New("HEIMDALL_OWNER_TOKEN is required")
	}
	st, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}
	h, err := hub.New(ctx, st)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	s := &Server{Hub: h, store: st, OwnerToken: cfg.OwnerToken}
	s.Events = events.New(h, st.DB(), cfg.Log, events.Options{AllowInsecure: cfg.AllowInsecure, Backoff: cfg.EventsBackoff})
	cfg.Wake.AllowInsecure = cfg.AllowInsecure
	handler := &mcp.Handler{Version: cfg.Version, Hub: h, Events: s.Events, Log: cfg.Log}
	s.OAuth = oauth.New(h, st.DB(), cfg.Log, oauth.Config{Issuer: cfg.PublicURL, OwnerToken: cfg.OwnerToken, AllowInsecure: cfg.AllowInsecure})
	handler.OAuth = s.OAuth

	pub := http.NewServeMux()
	pub.Handle("/mcp", handler)
	pub.Handle("/mcp/{token}", handler)
	pub.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	s.OAuth.Routes(pub)

	own := http.NewServeMux()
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
	s.Events.Start()
	polling, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-polling.Done():
				return
			case <-ticker.C:
				if err := h.Sync(polling); err != nil && polling.Err() == nil {
					cfg.Log.Error("sync hub", "err", err)
				}
			}
		}
	}()
	go func() { _ = s.public.Serve(pl) }()
	go func() { _ = s.owner.Serve(ol) }()

	return s, nil
}

// DB is the hub's database, for inspection.
func (s *Server) DB() *sql.DB { return s.store.DB() }

// Close stops listening, lets deliveries and wakes finish, then closes the database.
func (s *Server) Close() error {
	s.cancel()
	s.Waker.StopClaiming()
	s.Events.Stop()
	done := make(chan struct{})
	go func() { defer close(done); _ = s.public.Shutdown(context.Background()) }()
	_ = s.owner.Shutdown(context.Background())
	<-done
	<-s.done
	s.Waker.Stop()
	s.Events.Wait()
	return s.store.Close()
}
