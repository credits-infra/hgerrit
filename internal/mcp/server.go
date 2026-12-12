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
)

const defaultProtocolVersion = "2024-11-05"

// Server implements the STDIO JSON-RPC 2.0 MCP connector locked to a single role/actor.
type Server struct {
	reg     *actions.Registry
	role    string
	actor   string
	in      io.Reader
	out     io.Writer
	logger  *log.Logger
	writeMu sync.Mutex
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type initializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Meta      *progressMeta   `json:"_meta,omitempty"`
}

// NewServer constructs an MCP STDIO server bound to role and actor.
func NewServer(reg *actions.Registry, role, actor string, in io.Reader, out, errOut io.Writer) *Server {
	if errOut == nil {
		errOut = io.Discard
	}
	return &Server{
		reg:    reg,
		role:   role,
		actor:  actor,
		in:     in,
		out:    out,
		logger: log.New(errOut, "[hgerrit-mcp] ", log.LstdFlags),
	}
}

// Serve reads newline-delimited JSON-RPC 2.0 requests until EOF or context cancellation.
func (s *Server) Serve(ctx context.Context) error {
	scanner := bufio.NewScanner(s.in)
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
			s.logger.Printf("parse error: %v", err)
			_ = s.writeJSON(rpcResponse{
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

		resp := s.handleRequest(ctx, req)
		if err := s.writeJSON(resp); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func (s *Server) handleRequest(ctx context.Context, req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		var p initializeParams
		_ = json.Unmarshal(req.Params, &p)
		proto := p.ProtocolVersion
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
					"version": "1.1.0",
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
		allowed := s.reg.ListForChannelRole(actions.ChannelMCP, s.role)
		tools := make([]map[string]any, 0, len(allowed))
		for _, a := range allowed {
			tools = append(tools, map[string]any{
				"name":        a.Name,
				"description": a.Description,
				"inputSchema": a.InputSchema,
			})
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": tools},
		}

	case "tools/call":
		var p toolCallParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: fmt.Sprintf("invalid params: %v", err)},
			}
		}

		inv := actions.Invocation{
			Channel:    actions.ChannelMCP,
			Role:       s.role,
			Actor:      s.actor,
			ProgressFn: s.newProgressNotifier(p.Meta),
		}
		res, err := s.reg.InvokeJSON(ctx, inv, p.Name, p.Arguments)
		if err != nil {
			s.logger.Printf("tool %s error: %v", p.Name, err)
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
		payload, err := json.Marshal(res)
		if err != nil {
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32603, Message: fmt.Sprintf("marshal result: %v", err)},
			}
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": string(payload)},
				},
				"structuredContent": res,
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

func (s *Server) writeJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = fmt.Fprintf(s.out, "%s\n", data)
	return err
}
