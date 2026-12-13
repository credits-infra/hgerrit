package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"

	"github.com/endcredits/hgerrit/internal/actions"
	"github.com/endcredits/hgerrit/internal/config"
	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/daemon"
)

const (
	defaultHTTPProtocolVersion = "2025-03-26"
	maxMCPHTTPBodyBytes        = 16 << 20
)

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

type progressMeta struct {
	ProgressToken json.RawMessage `json:"progressToken,omitempty"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Meta      *progressMeta   `json:"_meta,omitempty"`
}

type progressNotification struct {
	JSONRPC string         `json:"jsonrpc"`
	Method  string         `json:"method"`
	Params  map[string]any `json:"params"`
}

type httpHandler struct {
	daemonCtx context.Context
	pool      *daemon.Pool
}

// NewHTTPHandler constructs the Streamable HTTP MCP handler mounted at /mcp/{role}/{actor}.
func NewHTTPHandler(daemonCtx context.Context, pool *daemon.Pool) http.Handler {
	if daemonCtx == nil {
		daemonCtx = context.Background()
	}
	return &httpHandler{
		daemonCtx: daemonCtx,
		pool:      pool,
	}
}

func (h *httpHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(r.Header.Get("Origin")) != "" {
		writeHTTPErrorJSON(w, http.StatusForbidden, "Origin header is not allowed on /mcp")
		return
	}
	if !IsLoopbackHostHeader(r.Host) {
		writeHTTPErrorJSON(w, http.StatusForbidden, "non-loopback Host header is not allowed on /mcp")
		return
	}

	role, actor, code, msg := parseMCPEndpoint(r.URL.Path)
	if code != 0 {
		writeHTTPErrorJSON(w, code, msg)
		return
	}

	switch r.Method {
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
		return

	case http.MethodPost:
		mediaType, _, ctErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if ctErr != nil || !strings.EqualFold(mediaType, "application/json") {
			writeHTTPErrorJSON(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
			return
		}

	default:
		w.Header().Set("Allow", "POST, DELETE")
		writeHTTPErrorJSON(w, http.StatusMethodNotAllowed, "method not allowed; use POST or DELETE")
		return
	}

	if h.pool == nil {
		writeHTTPErrorJSON(w, http.StatusInternalServerError, "daemon pool is unavailable")
		return
	}

	body := http.MaxBytesReader(w, r.Body, maxMCPHTTPBodyBytes)
	defer body.Close()
	rawBody, err := io.ReadAll(body)
	if err != nil {
		writeHTTPJSON(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: -32700, Message: fmt.Sprintf("read request body: %v", err)},
		})
		return
	}

	var req rpcRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeHTTPJSON(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: -32700, Message: "parse error"},
		})
		return
	}

	// JSON-RPC notifications have no id and must receive 202 Accepted with an empty body.
	trimmedID := bytes.TrimSpace(req.ID)
	if len(trimmedID) == 0 || string(trimmedID) == "null" {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	h.handleJSONRPC(w, r, role, actor, req)
}

func parseMCPEndpoint(urlPath string) (role, actor string, status int, errMsg string) {
	if !strings.HasPrefix(urlPath, "/mcp/") {
		return "", "", http.StatusNotFound, "unknown MCP endpoint"
	}
	trimmed := strings.TrimPrefix(urlPath, "/mcp/")
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", http.StatusNotFound, "expected /mcp/{role}/{actor}"
	}
	role, actor = parts[0], parts[1]
	if role == core.RoleHuman {
		return "", "", http.StatusForbidden, "human role is forbidden on MCP"
	}
	if role != core.RoleOrchestrator && role != core.RoleExecutor && role != core.RoleReviewer {
		return "", "", http.StatusBadRequest, fmt.Sprintf("unsupported MCP role %q", role)
	}
	if err := config.ValidateActor(actor); err != nil {
		return "", "", http.StatusBadRequest, err.Error()
	}
	return role, actor, 0, ""
}

func (h *httpHandler) handleJSONRPC(w http.ResponseWriter, r *http.Request, role, actor string, req rpcRequest) {
	switch req.Method {
	case "initialize":
		var p initializeParams
		_ = json.Unmarshal(req.Params, &p)
		proto := defaultHTTPProtocolVersion
		if p.ProtocolVersion == defaultHTTPProtocolVersion {
			proto = p.ProtocolVersion
		}
		sid, err := newSessionID()
		if err != nil {
			writeHTTPJSON(w, http.StatusInternalServerError, rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32603, Message: err.Error()},
			})
			return
		}
		w.Header().Set("Mcp-Session-Id", sid)
		writeHTTPJSON(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": proto,
				"capabilities": map[string]any{
					"tools": map[string]any{"listChanged": false},
				},
				"serverInfo": map[string]any{
					"name":    "hgerrit",
					"version": "1.3.0",
				},
			},
		})

	case "ping":
		writeHTTPJSON(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		})

	case "tools/list":
		allowed := actions.NewRegistry(nil).ListForChannelRole(actions.ChannelMCP, role)
		tools := make([]map[string]any, 0, len(allowed))
		for _, a := range allowed {
			tools = append(tools, map[string]any{
				"name":        a.Name,
				"description": a.Description,
				"inputSchema": cloneSchemaWithCWD(a.InputSchema),
			})
		}
		writeHTTPJSON(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": tools},
		})

	case "tools/call":
		h.handleToolCall(w, r, role, actor, req)

	default:
		writeHTTPJSON(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)},
		})
	}
}

func (h *httpHandler) handleToolCall(w http.ResponseWriter, r *http.Request, role, actor string, req rpcRequest) {
	var p toolCallParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		writeHTTPJSON(w, http.StatusOK, rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32602, Message: fmt.Sprintf("invalid params: %v", err)},
		})
		return
	}

	cwd, cleanArgs, errMsg := extractCWDAndCleanArgs(p.Arguments)
	if errMsg != "" {
		writeHTTPJSON(w, http.StatusOK, rpcToolErrorResponse(req.ID, errMsg))
		return
	}

	actionCtx := h.daemonCtx
	if p.Name == "wait_for_triage" {
		var cancelWait context.CancelFunc
		actionCtx, cancelWait = context.WithCancel(r.Context())
		stopDaemonWatch := context.AfterFunc(h.daemonCtx, cancelWait)
		defer func() {
			stopDaemonWatch()
			cancelWait()
		}()
	}

	re, release, err := h.pool.GetOrLoadAcquired(actionCtx, cwd)
	if err != nil {
		writeHTTPJSON(w, http.StatusOK, rpcToolErrorResponse(req.ID, err.Error()))
		return
	}
	defer release()

	flusher, canFlush := w.(http.Flusher)
	hasProgressToken := p.Meta != nil && len(bytes.TrimSpace(p.Meta.ProgressToken)) > 0 && string(bytes.TrimSpace(p.Meta.ProgressToken)) != "null"
	wantSSE := canFlush && hasProgressToken && strings.Contains(r.Header.Get("Accept"), "text/event-stream")

	var sseMu sync.Mutex
	var progressFn func(progress, total float64, message string)
	if wantSSE {
		var progressTok any
		if err := json.Unmarshal(p.Meta.ProgressToken, &progressTok); err == nil {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			w.WriteHeader(http.StatusOK)
			flusher.Flush()

			progressFn = func(progress, total float64, message string) {
				note := progressNotification{
					JSONRPC: "2.0",
					Method:  "notifications/progress",
					Params: map[string]any{
						"progressToken": progressTok,
						"progress":      progress,
						"total":         total,
						"message":       message,
					},
				}
				sseMu.Lock()
				defer sseMu.Unlock()
				writeSSEEvent(w, flusher, note)
			}
		} else {
			wantSSE = false
		}
	}

	inv := actions.Invocation{
		Channel:    actions.ChannelMCP,
		Role:       role,
		Actor:      actor,
		ProgressFn: progressFn,
	}
	res, err := re.InvokeJSON(actionCtx, inv, p.Name, cleanArgs)
	var resp rpcResponse
	if err != nil {
		resp = rpcToolErrorResponse(req.ID, err.Error())
	} else {
		payload, mErr := json.Marshal(res)
		if mErr != nil {
			resp = rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32603, Message: fmt.Sprintf("marshal result: %v", mErr)},
			}
		} else {
			toolResult := map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": string(payload)},
				},
			}
			if trimmed := bytes.TrimSpace(payload); len(trimmed) > 0 && trimmed[0] == '{' {
				toolResult["structuredContent"] = res
			}
			resp = rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  toolResult,
			}
		}
	}

	if wantSSE {
		sseMu.Lock()
		defer sseMu.Unlock()
		writeSSEEvent(w, flusher, resp)
		return
	}
	writeHTTPJSON(w, http.StatusOK, resp)
}

func extractCWDAndCleanArgs(raw json.RawMessage) (cwd string, cleanArgs json.RawMessage, errMsg string) {
	const missingCWDHint = "missing required argument 'cwd': pass the absolute path to your Git repository or worktree (run `pwd` or `git status` if unsure)"
	if len(bytes.TrimSpace(raw)) == 0 {
		return "", nil, missingCWDHint
	}
	var argMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &argMap); err != nil {
		return "", nil, fmt.Sprintf("invalid arguments JSON: %v", err)
	}
	rawCWD, ok := argMap["cwd"]
	if !ok {
		return "", nil, missingCWDHint
	}
	if err := json.Unmarshal(rawCWD, &cwd); err != nil {
		return "", nil, "argument 'cwd' must be a string path"
	}
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return "", nil, missingCWDHint
	}
	if !filepath.IsAbs(cwd) {
		return "", nil, fmt.Sprintf("argument 'cwd' must be an absolute path to your Git repository or worktree (got %q)", cwd)
	}
	delete(argMap, "cwd")
	if len(argMap) == 0 {
		return cwd, json.RawMessage(`{}`), ""
	}
	cleaned, err := json.Marshal(argMap)
	if err != nil {
		return "", nil, fmt.Sprintf("re-encode arguments: %v", err)
	}
	return cwd, cleaned, ""
}

func cloneSchemaWithCWD(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}

	props := make(map[string]any)
	if origProps, ok := src["properties"].(map[string]any); ok {
		for k, v := range origProps {
			props[k] = v
		}
	}
	props["cwd"] = map[string]any{
		"type":        "string",
		"description": "Absolute path to the target Git repository or worktree (run `pwd` or `git status` if unsure)",
	}
	out["properties"] = props

	var reqs []string
	seenCWD := false
	if origReq, ok := src["required"].([]string); ok {
		reqs = append(reqs, origReq...)
		for _, item := range origReq {
			if item == "cwd" {
				seenCWD = true
				break
			}
		}
	} else if origReqAny, ok := src["required"].([]any); ok {
		for _, item := range origReqAny {
			if s, ok := item.(string); ok {
				reqs = append(reqs, s)
				if s == "cwd" {
					seenCWD = true
				}
			}
		}
	}
	if !seenCWD {
		reqs = append(reqs, "cwd")
	}
	out["required"] = reqs
	return out
}

func rpcToolErrorResponse(id json.RawMessage, msg string) rpcResponse {
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": msg},
			},
			"isError": true,
		},
	}
}

func writeSSEEvent(w http.ResponseWriter, flusher http.Flusher, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
	flusher.Flush()
}

func writeHTTPJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeHTTPErrorJSON(w http.ResponseWriter, status int, msg string) {
	writeHTTPJSON(w, status, map[string]any{"error": msg})
}

func newSessionID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate session id: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// IsLoopbackHostName reports whether host is localhost or a loopback IP literal.
func IsLoopbackHostName(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// IsLoopbackHostHeader reports whether an HTTP Host header names localhost, 127.0.0.1, or [::1].
// Empty Host headers are rejected.
func IsLoopbackHostHeader(hostHeader string) bool {
	hostHeader = strings.TrimSpace(hostHeader)
	if hostHeader == "" {
		return false
	}
	host := hostHeader
	if strings.HasPrefix(host, "[") {
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		} else if strings.HasSuffix(host, "]") {
			host = host[1 : len(host)-1]
		}
	} else if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return IsLoopbackHostName(host)
}
