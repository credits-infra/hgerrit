package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"

	"github.com/endcredits/hgerrit/internal/actions"
	"github.com/endcredits/hgerrit/internal/daemon"
)

// Proxy implements a lightweight STDIO JSON-RPC 2.0 MCP connector that forwards
// tools/list and tools/call requests to the user-level hgerrit daemon over UDS.
type Proxy struct {
	client  *daemon.Client
	cwd     string
	repo    string
	role    string
	actor   string
	in      io.Reader
	out     io.Writer
	logger  *log.Logger
	writeMu sync.Mutex
}

// NewDaemonProxy constructs an MCP STDIO proxy backed by a daemon UDS client.
func NewDaemonProxy(client *daemon.Client, cwd, repo, role, actor string, in io.Reader, out, errOut io.Writer) *Proxy {
	if errOut == nil {
		errOut = io.Discard
	}
	return &Proxy{
		client: client,
		cwd:    cwd,
		repo:   repo,
		role:   role,
		actor:  actor,
		in:     in,
		out:    out,
		logger: log.New(errOut, "[hgerrit-mcp] ", log.LstdFlags),
	}
}

// Serve reads newline-delimited JSON-RPC 2.0 requests until EOF or context cancellation.
func (p *Proxy) Serve(ctx context.Context) error {
	scanner := bufio.NewScanner(p.in)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)

	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			p.logger.Printf("parse error: %v", err)
			_ = p.writeJSON(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32700, Message: "parse error"},
			})
			continue
		}

		// Notifications have no ID and receive no response.
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}

		resp := p.handleRequest(ctx, req)
		if err := p.writeJSON(resp); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func (p *Proxy) handleRequest(ctx context.Context, req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		var params initializeParams
		_ = json.Unmarshal(req.Params, &params)
		proto := params.ProtocolVersion
		if proto == "" {
			proto = defaultProtocolVersion
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": proto,
				"capabilities": map[string]any{
					"tools": map[string]any{"listChanged": false},
				},
				"serverInfo": map[string]any{
					"name":    "hgerrit",
					"version": "1.2.0",
				},
			},
		}

	case "ping":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}

	case "tools/list":
		tools, err := p.client.ToolsList(ctx, p.role)
		if err != nil {
			p.logger.Printf("tools/list error: %v", err)
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32603, Message: fmt.Sprintf("tools/list failed: %v", err)},
			}
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": tools},
		}

	case "tools/call":
		var params toolCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: fmt.Sprintf("invalid params: %v", err)},
			}
		}

		progressCb := p.newProgressNotifier(params.Meta)
		raw, err := p.client.CallAction(ctx, daemon.RPCRequest{
			Cwd:       p.cwd,
			Repo:      p.repo,
			Channel:   actions.ChannelMCP,
			Role:      p.role,
			Actor:     p.actor,
			Action:    params.Name,
			Arguments: params.Arguments,
		}, progressCb)
		if err != nil {
			p.logger.Printf("tool %s error: %v", params.Name, err)
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": err.Error()},
					},
					"isError": true,
				},
			}
		}

		var structured any
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &structured); err != nil {
				p.logger.Printf("tool %s unmarshal result error: %v", params.Name, err)
				return rpcResponse{
					JSONRPC: "2.0",
					ID:      req.ID,
					Error:   &rpcError{Code: -32603, Message: fmt.Sprintf("unmarshal result: %v", err)},
				}
			}
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": string(raw)},
				},
				"structuredContent": structured,
			},
		}

	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)},
		}
	}
}

func (p *Proxy) newProgressNotifier(meta *progressMeta) func(progress, total float64, message string) {
	if meta == nil || len(meta.ProgressToken) == 0 || string(meta.ProgressToken) == "null" {
		return nil
	}
	var token any
	if err := json.Unmarshal(meta.ProgressToken, &token); err != nil {
		return nil
	}
	return func(progress, total float64, message string) {
		_ = p.writeJSON(progressNotification{
			JSONRPC: "2.0",
			Method:  "notifications/progress",
			Params: map[string]any{
				"progressToken": token,
				"progress":      progress,
				"total":         total,
				"message":       message,
			},
		})
	}
}

func (p *Proxy) writeJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, err = fmt.Fprintf(p.out, "%s\n", data)
	return err
}
