package web

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/endcredits/hgerrit/internal/core"
)

// Options configures the local on-demand Web UI server.
type Options struct {
	ChangeID string
	Watch    bool
	Port     int
}

// Server serves the local arbitration and watch Web UI over HTTP + SSE.
type Server struct {
	engine    *core.Engine
	opts      Options
	token     string
	httpSrv   *http.Server
	listener  net.Listener
	doneCh    chan struct{}
	stopOnce  sync.Once
	indexHTML []byte
	uiFS      http.Handler
}

// NewServer constructs a Web server with a 32-byte cryptographic random token.
func NewServer(eng *core.Engine, opts Options) (*Server, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, fmt.Errorf("generate web token: %w", err)
	}
	indexHTML, assetHandler := newAssetsHandler()
	s := &Server{
		engine:    eng,
		opts:      opts,
		token:     hex.EncodeToString(raw[:]),
		doneCh:    make(chan struct{}),
		indexHTML: indexHTML,
		uiFS:      assetHandler,
	}
	s.httpSrv = &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s, nil
}

// Token returns the generated hex token required for write endpoints.
func (s *Server) Token() string {
	return s.token
}

// Start binds localhost and begins serving requests asynchronously.
func (s *Server) Start(ctx context.Context) (string, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", s.opts.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", fmt.Errorf("listen %s: %w", addr, err)
	}
	s.listener = ln

	go func() {
		<-ctx.Done()
		_ = s.Shutdown(context.Background())
	}()

	go func() {
		defer close(s.doneCh)
		if err := s.httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return
		}
	}()

	url := fmt.Sprintf("http://%s/?change=%s&token=%s", ln.Addr().String(), s.opts.ChangeID, s.token)
	return url, nil
}

// Done is closed once the HTTP server stops.
func (s *Server) Done() <-chan struct{} {
	return s.doneCh
}

// Shutdown gracefully closes the HTTP server.
func (s *Server) Shutdown(ctx context.Context) error {
	var err error
	s.stopOnce.Do(func() {
		err = s.httpSrv.Shutdown(ctx)
	})
	return err
}

func (s *Server) validateToken(r *http.Request) bool {
	cand := r.Header.Get("X-HGerrit-Token")
	if cand == "" {
		cand = r.URL.Query().Get("token")
	}
	if len(cand) != len(s.token) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(cand), []byte(s.token)) == 1
}
