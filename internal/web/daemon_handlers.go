package web

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/endcredits/hgerrit/internal/daemon"
	"github.com/endcredits/hgerrit/internal/mcp"
)

func (s *Server) mountDaemonRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/changes", requireLoopbackAPI(s.handleDaemonChangesList))
	mux.HandleFunc("/api/events", requireLoopbackAPI(s.handleDaemonEvents))
	mux.HandleFunc("/api/repos/", requireLoopbackAPI(s.handleDaemonReposAPI))
	mux.HandleFunc("/mcp/", s.handleMCP)
}

func requireLoopbackAPI(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !mcp.IsLoopbackHostHeader(r.Host) {
			writeJSONError(w, http.StatusForbidden, "non-loopback Host header is not allowed")
			return
		}
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || !strings.EqualFold(u.Scheme, "http") || !sameHTTPOriginHost(u.Host, r.Host) {
				writeJSONError(w, http.StatusForbidden, "cross-origin request is not allowed")
				return
			}
		}
		next(w, r)
	}
}

func sameHTTPOriginHost(originHost, reqHost string) bool {
	h1, p1, ok1 := splitHTTPHostPort(originHost)
	h2, p2, ok2 := splitHTTPHostPort(reqHost)
	if !ok1 || !ok2 {
		return false
	}
	return strings.EqualFold(h1, h2) && p1 == p2
}

func splitHTTPHostPort(hp string) (host, port string, ok bool) {
	hp = strings.TrimSpace(hp)
	if hp == "" {
		return "", "", false
	}
	if strings.HasPrefix(hp, "[") {
		if h, p, err := net.SplitHostPort(hp); err == nil {
			return h, p, true
		}
		if strings.HasSuffix(hp, "]") {
			return hp[1 : len(hp)-1], "80", true
		}
		return "", "", false
	}
	if h, p, err := net.SplitHostPort(hp); err == nil {
		return h, p, true
	}
	return hp, "80", true
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	s.addrMu.RLock()
	h := s.mcpHandler
	s.addrMu.RUnlock()
	if h == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "MCP endpoint is unavailable")
		return
	}
	h.ServeHTTP(w, r)
}

func (s *Server) handleDaemonChangesList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	rows, err := s.pool.AggregateChanges(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if rows == nil {
		rows = []daemon.AggregatedChange{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"mode":    "daemon",
		"changes": rows,
	})
}

func (s *Server) handleDaemonEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	streamSSE(w, r, s.pool.Hub().Subscribe, func(ev daemon.GlobalEvent) string {
		return ev.Event.Type
	})
}

func (s *Server) handleDaemonReposAPI(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/repos/")
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) < 3 || parts[0] == "" || parts[1] != "changes" || parts[2] == "" {
		writeJSONError(w, http.StatusNotFound, "unknown endpoint")
		return
	}
	repoID := parts[0]
	changeID := parts[2]

	if len(parts) == 3 && r.Method == http.MethodGet {
		s.handleDaemonGetChange(w, r, repoID, changeID)
		return
	}

	if len(parts) == 4 {
		switch {
		case parts[3] == "diff" && r.Method == http.MethodGet:
			re, release, err := s.pool.GetByIDAcquired(r.Context(), repoID)
			if err != nil {
				writeJSONError(w, http.StatusNotFound, err.Error())
				return
			}
			defer release()
			serveChangeDiff(w, r, re.Engine, changeID)
			return
		case parts[3] == "override" && r.Method == http.MethodPost:
			s.handleDaemonOverride(w, r, repoID, changeID)
			return
		case parts[3] == "reviewer-skip" && r.Method == http.MethodPost:
			s.handleDaemonReviewerSkip(w, r, repoID, changeID)
			return
		}
	}

	if len(parts) == 6 && parts[3] == "logs" && r.Method == http.MethodGet {
		psNum, err := strconv.Atoi(parts[4])
		if err != nil || psNum < 1 {
			writeJSONError(w, http.StatusBadRequest, "invalid patchset number")
			return
		}
		re, release, err := s.pool.GetByIDAcquired(r.Context(), repoID)
		if err != nil {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		defer release()
		serveChangeLog(w, re.GitCommonDir, changeID, psNum, parts[5])
		return
	}

	writeJSONError(w, http.StatusNotFound, "unknown endpoint")
}

func (s *Server) handleDaemonGetChange(w http.ResponseWriter, r *http.Request, repoID, changeID string) {
	re, release, err := s.pool.GetByIDAcquired(r.Context(), repoID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	defer release()
	detail, err := re.Engine.GetChangeDetail(r.Context(), changeID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"detail":    detail,
		"repo_id":   re.RepoID,
		"repo_name": re.RepoName,
		"watch":     true,
		"mode":      "daemon",
		"can_write": s.validateToken(r),
	})
}

func (s *Server) handleDaemonOverride(w http.ResponseWriter, r *http.Request, repoID, changeID string) {
	if !s.validateToken(r) {
		writeJSONError(w, http.StatusUnauthorized, "invalid or missing web token")
		return
	}
	score, desc, err := decodeOverrideRequest(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err))
		return
	}
	re, release, err := s.pool.GetByIDAcquired(r.Context(), repoID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	defer release()
	ch, err := re.HumanOverride(r.Context(), "human-web", changeID, score, desc)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"change":     ch,
		"repo_id":    re.RepoID,
		"auto_close": false,
	})
}

func (s *Server) handleDaemonReviewerSkip(w http.ResponseWriter, r *http.Request, repoID, changeID string) {
	if !s.validateToken(r) {
		writeJSONError(w, http.StatusUnauthorized, "invalid or missing web token")
		return
	}
	actor, err := decodeReviewerSkipRequest(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err))
		return
	}
	re, release, err := s.pool.GetByIDAcquired(r.Context(), repoID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	defer release()
	ch, err := re.SkipReviewer(r.Context(), "human-web", changeID, actor)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"change":  ch,
		"repo_id": re.RepoID,
	})
}
