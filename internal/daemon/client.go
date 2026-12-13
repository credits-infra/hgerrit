package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"time"
)

// ErrDaemonUnavailable indicates the user-level daemon UDS socket is unreachable.
var ErrDaemonUnavailable = errors.New("hgerrit daemon is not running")

// Client communicates with the user-level hgerrit daemon over UDS.
type Client struct {
	socketPath string
}

// NewClient constructs a UDS thin client targeting socketPath.
func NewClient(socketPath string) *Client {
	if socketPath == "" {
		socketPath = DefaultSocketPath()
	}
	return &Client{socketPath: socketPath}
}

// SocketPath returns the configured UDS path.
func (c *Client) SocketPath() string {
	return c.socketPath
}

// Ping checks whether the daemon is accepting UDS connections.
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.call(ctx, RPCRequest{Op: "ping"}, nil)
	return err
}

// Status fetches daemon PID, HTTP UI address, token path, and mounted repos.
func (c *Client) Status(ctx context.Context) (StatusInfo, error) {
	raw, err := c.call(ctx, RPCRequest{Op: "status"}, nil)
	if err != nil {
		return StatusInfo{}, err
	}
	var info StatusInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return StatusInfo{}, err
	}
	return info, nil
}

// ToolsList returns the role-filtered MCP tools list from the daemon.
func (c *Client) ToolsList(ctx context.Context, role string) ([]map[string]any, error) {
	raw, err := c.call(ctx, RPCRequest{Op: "tools_list", Role: role}, nil)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	return resp.Tools, nil
}

// ResolveRepoID resolves a repository directory to its daemon RepoID and metadata.
func (c *Client) ResolveRepoID(ctx context.Context, dir string) (repoID string, repoName string, err error) {
	raw, err := c.call(ctx, RPCRequest{Op: "resolve_repo", Cwd: resolveClientDir(dir)}, nil)
	if err != nil {
		return "", "", err
	}
	var resp struct {
		RepoID   string `json:"repo_id"`
		RepoName string `json:"repo_name"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", "", err
	}
	return resp.RepoID, resp.RepoName, nil
}

// CallAction executes an action on the daemon, forwarding streaming progress events if provided.
func (c *Client) CallAction(ctx context.Context, req RPCRequest, onProgress func(progress, total float64, message string)) (json.RawMessage, error) {
	req.Op = "action"
	req.WantProgress = onProgress != nil
	return c.call(ctx, req, onProgress)
}

// GetLogs fetches raw execution logs for a change/patchset/actor via the daemon.
func (c *Client) GetLogs(ctx context.Context, dir, changeID, logActor string, patchset int) (string, error) {
	raw, err := c.call(ctx, RPCRequest{
		Op:       "logs",
		Cwd:      resolveClientDir(dir),
		ChangeID: changeID,
		LogActor: logActor,
		Patchset: patchset,
	}, nil)
	if err != nil {
		return "", err
	}
	var resp struct {
		Log string `json:"log"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", err
	}
	return resp.Log, nil
}

func resolveClientDir(dir string) string {
	if dir == "" {
		return ""
	}
	if !filepath.IsAbs(dir) {
		if abs, err := filepath.Abs(dir); err == nil {
			return abs
		}
	}
	return dir
}

func (c *Client) call(ctx context.Context, req RPCRequest, onProgress func(float64, float64, string)) (json.RawMessage, error) {
	dialer := net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", c.socketPath)
	if err != nil {
		return nil, fmt.Errorf("%w (%s): %v", ErrDaemonUnavailable, c.socketPath, err)
	}
	defer conn.Close()

	// Close conn if ctx cancels so blocked reads unblock immediately.
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stopWatch:
		}
	}()

	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintf(conn, "%s\n", payload); err != nil {
		return nil, err
	}

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var frame RPCFrame
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			return nil, fmt.Errorf("invalid daemon frame: %w", err)
		}
		switch frame.Type {
		case "progress":
			if onProgress != nil {
				onProgress(frame.Progress, frame.Total, frame.Message)
			}
		case "result":
			return frame.Data, nil
		case "error":
			return nil, errors.New(frame.Error)
		default:
			return nil, fmt.Errorf("unknown daemon frame type %q", frame.Type)
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("daemon closed UDS connection without result")
}
