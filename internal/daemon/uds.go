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
	"sync"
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

// UDSServer accepts thin-client requests over a user-level Unix Domain Socket.
type UDSServer struct {
	pool       *Pool
	socketPath string
	statusFn   func() StatusInfo
	listener   net.Listener
	doneCh     chan struct{}
	stopOnce   sync.Once
	wg         sync.WaitGroup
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

// Start binds the UDS socket with 0600 permissions, cleaning any stale socket first.
func (s *UDSServer) Start(ctx context.Context) error {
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

	go func() {
		<-ctx.Done()
		_ = s.Shutdown()
	}()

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
				s.serveConn(ctx, c)
			}(conn)
		}
	}()

	return nil
}

// Done is closed when the UDS accept loop exits.
func (s *UDSServer) Done() <-chan struct{} {
	return s.doneCh
}

// Shutdown closes the UDS listener, waits for active requests, and deletes the socket file.
func (s *UDSServer) Shutdown() error {
	var err error
	s.stopOnce.Do(func() {
		if s.listener != nil {
			err = s.listener.Close()
		}
		s.wg.Wait()
		_ = os.Remove(s.socketPath)
	})
	return err
}

func (s *UDSServer) serveConn(parentCtx context.Context, conn net.Conn) {
	defer conn.Close()

	reader := bufio.NewReaderSize(conn, 64*1024)
	line, err := reader.ReadBytes('\n')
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

	// Cancel connCtx if the thin client closes the connection mid-stream.
	go func() {
		buf := make([]byte, 1)
		_, _ = reader.Read(buf)
		cancel()
	}()

	var writeMu sync.Mutex
	s.dispatch(connCtx, conn, &writeMu, req)
}

func (s *UDSServer) dispatch(ctx context.Context, conn net.Conn, writeMu *sync.Mutex, req RPCRequest) {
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
		dir := req.Repo
		if dir == "" {
			dir = req.Cwd
		}
		re, err := s.pool.GetOrLoad(ctx, dir)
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
		dir := req.Repo
		if dir == "" {
			dir = req.Cwd
		}
		re, err := s.pool.GetOrLoad(ctx, dir)
		if err != nil {
			sendErr(err)
			return
		}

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

		res, err := re.InvokeJSON(ctx, inv, req.Action, req.Arguments)
		if err != nil {
			sendErr(err)
			return
		}
		sendResult(res)

	case "logs":
		dir := req.Repo
		if dir == "" {
			dir = req.Cwd
		}
		re, err := s.pool.GetOrLoad(ctx, dir)
		if err != nil {
			sendErr(err)
			return
		}
		ps := req.Patchset
		if ps <= 0 {
			ch, err := re.Engine.Store.GetChange(ctx, req.ChangeID)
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
		logPath := runner.LogPath(re.GitCommonDir, req.ChangeID, ps, req.LogActor)
		data, err := os.ReadFile(logPath)
		if err != nil {
			sendErr(fmt.Errorf("read log %s: %w", logPath, err))
			return
		}
		sendResult(map[string]any{"log": string(data)})

	default:
		sendErr(fmt.Errorf("unknown daemon op %q", req.Op))
	}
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
