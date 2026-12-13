package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/runner"
)

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleRoot)
	mux.HandleFunc("/assets/", s.handleAssets)
	if s.daemonMode {
		s.mountDaemonRoutes(mux)
	} else {
		mux.HandleFunc("/api/changes/", s.handleChangesAPI)
	}
	return mux
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodGet {
		q := r.URL.Query()
		if tok := q.Get("token"); tok != "" && s.tokenMatches(tok) {
			http.SetCookie(w, &http.Cookie{
				Name:     "hgerrit_session",
				Value:    s.token,
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteLaxMode,
			})
			q.Del("token")
			cleanURL := "/"
			if encoded := q.Encode(); encoded != "" {
				cleanURL += "?" + encoded
			}
			http.Redirect(w, r, cleanURL, http.StatusFound)
			return
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if len(s.indexHTML) > 0 {
		_, _ = w.Write(s.indexHTML)
		return
	}
	_, _ = fmt.Fprint(w, "<!doctype html><html><body><h1>hgerrit</h1></body></html>")
}

func (s *Server) handleAssets(w http.ResponseWriter, r *http.Request) {
	if s.uiFS == nil {
		http.NotFound(w, r)
		return
	}
	s.uiFS.ServeHTTP(w, r)
}

func (s *Server) handleChangesAPI(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/changes/")
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeJSONError(w, http.StatusNotFound, "missing change id")
		return
	}
	changeID := parts[0]

	if len(parts) == 1 && r.Method == http.MethodGet {
		s.handleGetChange(w, r, changeID)
		return
	}

	if len(parts) == 2 {
		switch {
		case parts[1] == "diff" && r.Method == http.MethodGet:
			s.handleGetDiff(w, r, changeID)
			return
		case parts[1] == "events" && r.Method == http.MethodGet:
			s.handleSSE(w, r, changeID)
			return
		case parts[1] == "override" && r.Method == http.MethodPost:
			s.handleOverride(w, r, changeID)
			return
		case parts[1] == "reviewer-skip" && r.Method == http.MethodPost:
			s.handleReviewerSkip(w, r, changeID)
			return
		}
	}

	if len(parts) == 4 && parts[1] == "logs" && r.Method == http.MethodGet {
		psNum, err := strconv.Atoi(parts[2])
		if err != nil || psNum < 1 {
			writeJSONError(w, http.StatusBadRequest, "invalid patchset number")
			return
		}
		s.handleGetLog(w, changeID, psNum, parts[3])
		return
	}

	writeJSONError(w, http.StatusNotFound, "unknown endpoint")
}

func (s *Server) handleGetChange(w http.ResponseWriter, r *http.Request, changeID string) {
	detail, err := s.engine.GetChangeDetail(r.Context(), changeID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"detail": detail,
		"watch":  s.opts.Watch,
	})
}

func (s *Server) handleGetDiff(w http.ResponseWriter, r *http.Request, changeID string) {
	serveChangeDiff(w, r, s.engine, changeID)
}

func serveChangeDiff(w http.ResponseWriter, r *http.Request, eng *core.Engine, changeID string) {
	ch, err := eng.Store.GetChange(r.Context(), changeID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	if ch.CurrentPS < 1 {
		writeJSON(w, http.StatusOK, map[string]any{"from_ps": 0, "to_ps": 0, "diff": "", "stats": []any{}})
		return
	}

	fromPS, _ := strconv.Atoi(r.URL.Query().Get("from"))
	toPS, _ := strconv.Atoi(r.URL.Query().Get("to"))
	if toPS <= 0 {
		toPS = ch.CurrentPS
	}

	toPatchset, err := eng.Store.GetPatchset(r.Context(), changeID, toPS)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	fromRef := ch.BaseRef
	if fromPS > 0 {
		fromPatchset, err := eng.Store.GetPatchset(r.Context(), changeID, fromPS)
		if err != nil {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		fromRef = fromPatchset.RefName
	}

	stats, err := eng.Git.DiffStat(r.Context(), fromRef, toPatchset.RefName, eng.Config.DiffExclude)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if r.URL.Query().Get("stats_only") == "1" {
		writeJSON(w, http.StatusOK, map[string]any{
			"from_ps": fromPS,
			"to_ps":   toPS,
			"diff":    "",
			"stats":   stats,
		})
		return
	}
	if filePath := r.URL.Query().Get("file"); filePath != "" {
		diffText, err := eng.Git.FileDiff(r.Context(), fromRef, toPatchset.RefName, filePath, eng.Config.DiffExclude)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"from_ps":   fromPS,
			"to_ps":     toPS,
			"file_path": filePath,
			"diff":      diffText,
		})
		return
	}

	diffText, err := eng.Git.FullDiff(r.Context(), fromRef, toPatchset.RefName, eng.Config.DiffExclude)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"from_ps": fromPS,
		"to_ps":   toPS,
		"diff":    diffText,
		"stats":   stats,
	})
}

func (s *Server) handleGetLog(w http.ResponseWriter, changeID string, psNum int, actor string) {
	serveChangeLog(w, s.engine.Git.GitCommonDir, changeID, psNum, actor)
}

func serveChangeLog(w http.ResponseWriter, gitCommonDir, changeID string, psNum int, actor string) {
	if strings.Contains(actor, "/") || strings.Contains(actor, "..") {
		writeJSONError(w, http.StatusBadRequest, "invalid actor name")
		return
	}
	path := runner.LogPath(gitCommonDir, changeID, psNum, actor)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusOK, map[string]any{"log": "", "exists": false})
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"log": string(data), "exists": true})
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request, changeID string) {
	streamSSE(w, r, func() (<-chan runner.Event, func()) {
		return s.engine.Broker.Subscribe(changeID)
	}, func(ev runner.Event) string {
		return ev.Type
	})
}

func streamSSE[T any](w http.ResponseWriter, r *http.Request, subscribe func() (<-chan T, func()), eventType func(T) string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch, unsub := subscribe()
	defer unsub()

	_, _ = fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, open := <-ch:
			if !open {
				return
			}
			payload, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventType(ev), payload)
			flusher.Flush()
		}
	}
}

func decodeOverrideRequest(r *http.Request) (int, string, error) {
	var req struct {
		Score       int    `json:"score"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return 0, "", err
	}
	return req.Score, req.Description, nil
}

func decodeReviewerSkipRequest(r *http.Request) (string, error) {
	var req struct {
		Actor string `json:"actor"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return "", err
	}
	return req.Actor, nil
}

func (s *Server) handleOverride(w http.ResponseWriter, r *http.Request, changeID string) {
	if !s.validateToken(r) {
		writeJSONError(w, http.StatusUnauthorized, "invalid or missing web token")
		return
	}
	score, desc, err := decodeOverrideRequest(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err))
		return
	}
	ch, err := s.engine.HumanOverride(r.Context(), "human-web", changeID, score, desc)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"change":     ch,
		"auto_close": !s.opts.Watch,
	})
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}

	if !s.opts.Watch {
		go func() {
			_ = s.Shutdown(context.Background())
		}()
	}
}

func (s *Server) handleReviewerSkip(w http.ResponseWriter, r *http.Request, changeID string) {
	if !s.validateToken(r) {
		writeJSONError(w, http.StatusUnauthorized, "invalid or missing web token")
		return
	}
	actor, err := decodeReviewerSkipRequest(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err))
		return
	}
	ch, err := s.engine.SkipReviewer(r.Context(), "human-web", changeID, actor)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"change": ch})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}
