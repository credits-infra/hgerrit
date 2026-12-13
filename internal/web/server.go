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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/daemon"
	"github.com/endcredits/hgerrit/internal/mcp"
)

// Options configures the local on-demand Web UI server.
type Options struct {
	ChangeID string
	Watch    bool
	Port     int
}

// DaemonOptions configures the persistent multi-repo daemon Web UI server.
type DaemonOptions struct {
	ListenAddr string
	TokenPath  string
}

// Server serves the local arbitration and watch Web UI over HTTP + SSE.
type Server struct {
	engine     *core.Engine
	opts       Options
	pool       *daemon.Pool
	daemonMode bool
	listenAddr string
	actualAddr string
	addrMu     sync.RWMutex
	token      string
	tokenPath  string
	httpSrv    *http.Server
	mcpHandler http.Handler
	listener   net.Listener
	doneCh     chan struct{}
	stopOnce   sync.Once
	indexHTML  []byte
	uiFS       http.Handler
}

// NewServer constructs a Web server with a 32-byte cryptographic random token.
func NewServer(eng *core.Engine, opts Options) (*Server, error) {
	token, err := generateToken()
	if err != nil {
		return nil, err
	}
	indexHTML, assetHandler := newAssetsHandler()
	s := &Server{
		engine:     eng,
		opts:       opts,
		listenAddr: fmt.Sprintf("127.0.0.1:%d", opts.Port),
		token:      token,
		doneCh:     make(chan struct{}),
		indexHTML:  indexHTML,
		uiFS:       assetHandler,
	}
	s.httpSrv = &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s, nil
}

// NewDaemonServer constructs a persistent multi-repo Web server restricted to loopback addresses;
// ui.token (0600) is written atomically when Start binds the listener.
func NewDaemonServer(pool *daemon.Pool, opts DaemonOptions) (*Server, error) {
	if pool == nil {
		return nil, errors.New("daemon pool is required")
	}
	if opts.ListenAddr == "" {
		opts.ListenAddr = "127.0.0.1:18080"
	}
	if err := validateLoopbackListenAddr(opts.ListenAddr); err != nil {
		return nil, err
	}
	if opts.TokenPath == "" {
		opts.TokenPath = daemon.DefaultTokenPath()
	}
	token, err := generateToken()
	if err != nil {
		return nil, err
	}

	indexHTML, assetHandler := newAssetsHandler()
	s := &Server{
		pool:       pool,
		daemonMode: true,
		listenAddr: opts.ListenAddr,
		token:      token,
		tokenPath:  opts.TokenPath,
		mcpHandler: mcp.NewHTTPHandler(context.Background(), pool),
		doneCh:     make(chan struct{}),
		indexHTML:  indexHTML,
		uiFS:       assetHandler,
	}
	s.httpSrv = &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s, nil
}

func validateLoopbackListenAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("daemon web UI must bind to a loopback address (127.0.0.1, ::1, localhost), got %q", addr)
}

func generateToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate web token: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

func writeTokenFile(path, token string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create token directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".ui.token.*")
	if err != nil {
		return fmt.Errorf("create temp token file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp token file: %w", err)
	}
	if _, err := tmp.WriteString(token); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp token file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp token file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename token file: %w", err)
	}
	cleanup = false
	return nil
}

// Token returns the generated hex token required for write endpoints.
func (s *Server) Token() string {
	return s.token
}

// Addr returns the bound listener address once started, or the configured listen address beforehand.
func (s *Server) Addr() string {
	s.addrMu.RLock()
	defer s.addrMu.RUnlock()
	if s.actualAddr != "" {
		return s.actualAddr
	}
	return s.listenAddr
}

// Start binds localhost and begins serving requests asynchronously.
func (s *Server) Start(ctx context.Context) (string, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", s.opts.Port)
	if s.daemonMode {
		addr = s.listenAddr
		if addr == "" {
			addr = "127.0.0.1:18080"
		}
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", fmt.Errorf("listen %s: %w", addr, err)
	}
	if s.daemonMode && s.tokenPath != "" {
		if err := writeTokenFile(s.tokenPath, s.token); err != nil {
			_ = ln.Close()
			return "", err
		}
	}
	s.addrMu.Lock()
	s.listener = ln
	s.actualAddr = ln.Addr().String()
	if s.daemonMode {
		s.mcpHandler = mcp.NewHTTPHandler(ctx, s.pool)
	}
	s.addrMu.Unlock()

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(shutdownCtx)
	}()

	go func() {
		defer close(s.doneCh)
		if err := s.httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return
		}
	}()

	if s.daemonMode {
		return "http://" + s.Addr(), nil
	}
	url := fmt.Sprintf("http://%s/?change=%s&token=%s", s.Addr(), s.opts.ChangeID, s.token)
	return url, nil
}

// Done is closed once the HTTP server stops.
func (s *Server) Done() <-chan struct{} {
	return s.doneCh
}

// Shutdown gracefully closes the HTTP server, force-closing lingering SSE connections on timeout.
func (s *Server) Shutdown(ctx context.Context) error {
	var err error
	s.stopOnce.Do(func() {
		err = s.httpSrv.Shutdown(ctx)
		if err != nil {
			_ = s.httpSrv.Close()
		}
	})
	return err
}

func (s *Server) tokenMatches(cand string) bool {
	if len(cand) != len(s.token) || len(s.token) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(cand), []byte(s.token)) == 1
}

func (s *Server) validateToken(r *http.Request) bool {
	if c, err := r.Cookie("hgerrit_session"); err == nil && s.tokenMatches(c.Value) {
		return true
	}
	if s.tokenMatches(r.Header.Get("X-HGerrit-Token")) {
		return true
	}
	if s.tokenMatches(r.URL.Query().Get("token")) {
		return true
	}
	return false
}
