package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/endcredits/hgerrit/internal/actions"
	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/runner"
)

// StatusInfo reports running daemon metadata and mounted repositories.
type StatusInfo struct {
	PID          int      `json:"pid"`
	SocketPath   string   `json:"socket_path"`
	HTTPAddr     string   `json:"http_addr,omitempty"`
	TokenPath    string   `json:"token_path,omitempty"`
	MountedRepos []string `json:"mounted_repos,omitempty"`
}

// RPCRequest is the newline-delimited request sent from thin clients to the daemon UDS server.
type RPCRequest struct {
	Op           string          `json:"op"`
	Cwd          string          `json:"cwd,omitempty"`
	Repo         string          `json:"repo,omitempty"`
	Channel      actions.Channel `json:"channel,omitempty"`
	Role         string          `json:"role,omitempty"`
	Actor        string          `json:"actor,omitempty"`
	Action       string          `json:"action,omitempty"`
	Arguments    json.RawMessage `json:"arguments,omitempty"`
	WantProgress bool            `json:"want_progress,omitempty"`
	ChangeID     string          `json:"change_id,omitempty"`
	LogActor     string          `json:"log_actor,omitempty"`
	Patchset     int             `json:"patchset,omitempty"`
}

// RPCFrame is a newline-delimited response or progress stream frame from daemon UDS.
type RPCFrame struct {
	Type     string          `json:"type"` // "progress", "result", "error"
	Progress float64         `json:"progress,omitempty"`
	Total    float64         `json:"total,omitempty"`
	Message  string          `json:"message,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
	Error    string          `json:"error,omitempty"`
}

const (
	maxUDSRequestBytes = 16 << 20
	maxUDSLogBytes     = 12 << 20
)

// UDSServer accepts thin-client requests over a user-level Unix Domain Socket.
type UDSServer struct {
	pool         *Pool
	socketPath   string
	statusFn     func() StatusInfo
	listener     net.Listener
	serverCtx    context.Context
	serverCancel context.CancelFunc
	serving      atomic.Bool
	doneCh       chan struct{}
	stopOnce     sync.Once
	wg           sync.WaitGroup
}

// NewUDSServer constructs a UDS RPC server backed by pool.
func NewUDSServer(pool *Pool, socketPath string, statusFn func() StatusInfo) *UDSServer {
	if socketPath == "" {
		socketPath = DefaultSocketPath()
	}
	return &UDSServer{
		pool:       pool,
		socketPath: socketPath,
		statusFn:   statusFn,
		doneCh:     make(chan struct{}),
	}
}

// SocketPath returns the listening socket path.
func (s *UDSServer) SocketPath() string {
	return s.socketPath
}

// Listen binds the UDS socket with 0600 permissions, cleaning any stale socket first.
// Call Serve to begin accepting connections.
func (s *UDSServer) Listen() error {
	if s.listener != nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.socketPath), 0o700); err != nil {
		return fmt.Errorf("create socket dir: %w", err)
	}

	if _, err := os.Lstat(s.socketPath); err == nil {
		conn, dialErr := net.DialTimeout("unix", s.socketPath, 200*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			return fmt.Errorf("daemon already running at %s", s.socketPath)
		}
		if rmErr := os.Remove(s.socketPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("remove stale socket %s: %w", s.socketPath, rmErr)
		}
	}

	ln, err := net.Listen("unix", s.socketPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", s.socketPath, err)
	}
	if err := os.Chmod(s.socketPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(s.socketPath)
		return fmt.Errorf("chmod socket %s: %w", s.socketPath, err)
	}
	s.listener = ln
	return nil
}

// Serve begins accepting UDS connections on the previously bound listener until ctx is canceled.
func (s *UDSServer) Serve(ctx context.Context) error {
	if s.listener == nil {
		return errors.New("uds listener is not initialized")
	}
	s.serverCtx, s.serverCancel = context.WithCancel(ctx)
	s.serving.Store(true)

	go func() {
		<-s.serverCtx.Done()
		_ = s.Shutdown()
	}()

	ln := s.listener
	go func() {
		defer close(s.doneCh)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.wg.Add(1)
			go func(c net.Conn) {
				defer s.wg.Done()
				s.serveConn(s.serverCtx, c)
			}(conn)
		}
	}()

	return nil
}

// Start binds the UDS socket with 0600 permissions and begins accepting connections.
func (s *UDSServer) Start(ctx context.Context) error {
	if err := s.Listen(); err != nil {
		return err
	}
	return s.Serve(ctx)
}

// Done is closed when the UDS accept loop exits.
func (s *UDSServer) Done() <-chan struct{} {
	return s.doneCh
}

// Shutdown closes the UDS listener, cancels active RPCs, waits for handlers, and deletes the socket file.
func (s *UDSServer) Shutdown() error {
	var err error
	s.stopOnce.Do(func() {
		if s.serverCancel != nil {
			s.serverCancel()
		}
		if s.listener != nil {
			err = s.listener.Close()
		}
		if s.serving.Load() {
			<-s.doneCh
		}
		s.wg.Wait()
		_ = os.Remove(s.socketPath)
	})
	return err
}

func (s *UDSServer) serveConn(parentCtx context.Context, conn net.Conn) {
	defer conn.Close()

	lr := &io.LimitedReader{R: conn, N: maxUDSRequestBytes}
	reader := bufio.NewReaderSize(lr, 64*1024)
	line, err := reader.ReadBytes('\n')
	if lr.N <= 0 && (len(line) == 0 || line[len(line)-1] != '\n') {
		_ = writeFrame(conn, &sync.Mutex{}, RPCFrame{Type: "error", Error: "request exceeds 16MB limit"})
		return
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return
	}
	if len(line) == 0 {
		return
	}

	var req RPCRequest
	if err := json.Unmarshal(line, &req); err != nil {
		_ = writeFrame(conn, &sync.Mutex{}, RPCFrame{Type: "error", Error: fmt.Sprintf("invalid request: %v", err)})
		return
	}

	connCtx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	// Cancel connCtx only when the client closes/breaks the connection.
	go func() {
		buf := make([]byte, 64)
		for {
			if _, rErr := conn.Read(buf); rErr != nil {
				cancel()
				return
			}
		}
	}()

	var writeMu sync.Mutex
	s.dispatch(parentCtx, connCtx, conn, &writeMu, req)
}

func resolveRequestDir(req RPCRequest) string {
	if req.Repo == "" {
		return req.Cwd
	}
	if !filepath.IsAbs(req.Repo) && req.Cwd != "" {
		return filepath.Join(req.Cwd, req.Repo)
	}
	return req.Repo
}

func (s *UDSServer) dispatch(daemonCtx, connCtx context.Context, conn net.Conn, writeMu *sync.Mutex, req RPCRequest) {
	sendResult := func(v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			_ = writeFrame(conn, writeMu, RPCFrame{Type: "error", Error: err.Error()})
			return
		}
		_ = writeFrame(conn, writeMu, RPCFrame{Type: "result", Data: raw})
	}
	sendErr := func(err error) {
		_ = writeFrame(conn, writeMu, RPCFrame{Type: "error", Error: err.Error()})
	}

	switch req.Op {
	case "ping":
		sendResult(map[string]any{"ok": true})

	case "status":
		info := StatusInfo{
			PID:          os.Getpid(),
			SocketPath:   s.socketPath,
			MountedRepos: s.pool.MountedRepoNames(),
		}
		if s.statusFn != nil {
			extra := s.statusFn()
			info.HTTPAddr = extra.HTTPAddr
			info.TokenPath = extra.TokenPath
			if len(extra.MountedRepos) > 0 {
				info.MountedRepos = extra.MountedRepos
			}
		}
		sendResult(info)

	case "tools_list":
		reg := actions.NewRegistry(nil)
		role := req.Role
		if role == "" {
			role = core.RoleReviewer
		}
		allowed := reg.ListForChannelRole(actions.ChannelMCP, role)
		tools := make([]map[string]any, 0, len(allowed))
		for _, a := range allowed {
			tools = append(tools, map[string]any{
				"name":        a.Name,
				"description": a.Description,
				"inputSchema": a.InputSchema,
			})
		}
		sendResult(map[string]any{"tools": tools})

	case "resolve_repo":
		dir := resolveRequestDir(req)
		re, err := s.pool.GetOrLoad(daemonCtx, dir)
		if err != nil {
			sendErr(err)
			return
		}
		sendResult(map[string]any{
			"repo_id":        re.RepoID,
			"repo_name":      re.RepoName,
			"repo_root":      re.RepoRoot,
			"git_common_dir": re.GitCommonDir,
		})

	case "action":
		dir := resolveRequestDir(req)
		re, release, err := s.pool.GetOrLoadAcquired(daemonCtx, dir)
		if err != nil {
			sendErr(err)
			return
		}
		defer release()

		ch := req.Channel
		if ch == "" {
			ch = actions.ChannelCLI
		}
		inv := actions.Invocation{
			Channel: ch,
			Role:    req.Role,
			Actor:   req.Actor,
		}
		if req.WantProgress {
			inv.ProgressFn = func(progress, total float64, message string) {
				_ = writeFrame(conn, writeMu, RPCFrame{
					Type:     "progress",
					Progress: progress,
					Total:    total,
					Message:  message,
				})
			}
		}

		// Use connCtx only for wait_for_triage so client disconnect aborts polling without killing verified/hooks.
		actionCtx := daemonCtx
		if req.Action == "wait_for_triage" {
			actionCtx = connCtx
		}
		res, err := re.InvokeJSON(actionCtx, inv, req.Action, req.Arguments)
		if err != nil {
			sendErr(err)
			return
		}
		sendResult(res)

	case "logs":
		if err := validateLogSegment(req.ChangeID, "change_id"); err != nil {
			sendErr(err)
			return
		}
		if err := validateLogSegment(req.LogActor, "log_actor"); err != nil {
			sendErr(err)
			return
		}
		dir := resolveRequestDir(req)
		re, release, err := s.pool.GetOrLoadAcquired(daemonCtx, dir)
		if err != nil {
			sendErr(err)
			return
		}
		defer release()
		ps := req.Patchset
		if ps <= 0 {
			ch, err := re.Engine.Store.GetChange(daemonCtx, req.ChangeID)
			if err != nil {
				sendErr(err)
				return
			}
			ps = ch.CurrentPS
		}
		if ps <= 0 {
			sendErr(fmt.Errorf("change %s has no patchsets", req.ChangeID))
			return
		}
		logsRoot := filepath.Join(re.GitCommonDir, "hgerrit", "logs")
		logPath := runner.LogPath(re.GitCommonDir, req.ChangeID, ps, req.LogActor)
		rel, relErr := filepath.Rel(logsRoot, logPath)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			sendErr(fmt.Errorf("invalid log path"))
			return
		}
		text, err := readBoundedLog(logPath, maxUDSLogBytes)
		if err != nil {
			sendErr(fmt.Errorf("read log %s: %w", logPath, err))
			return
		}
		sendResult(map[string]any{"log": text})

	default:
		sendErr(fmt.Errorf("unknown daemon op %q", req.Op))
	}
}

func validateLogSegment(val, field string) error {
	if val == "" || val == "." || val == ".." || strings.Contains(val, "..") || strings.ContainsAny(val, `/\`+"\x00") {
		return fmt.Errorf("invalid %s", field)
	}
	return nil
}

func readBoundedLog(path string, maxBytes int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if fi.Size() <= maxBytes {
		data, err := io.ReadAll(io.LimitReader(f, maxBytes))
		if err != nil {
			return "", err
		}
		return string(data), nil
	}
	if _, err := f.Seek(-maxBytes, io.SeekEnd); err != nil {
		return "", err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return "", err
	}
	return "[truncated to last 12MB]\n" + string(data), nil
}

func writeFrame(conn net.Conn, mu *sync.Mutex, frame RPCFrame) error {
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	_, err = fmt.Fprintf(conn, "%s\n", data)
	return err
}
