package web

import (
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
	s.mountDaemonRoutes(mux)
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

	cfg := eng.CurrentConfig()
	if filePath := r.URL.Query().Get("file"); filePath != "" {
		diffText, err := eng.Git.FileDiff(r.Context(), fromRef, toPatchset.RefName, filePath, cfg.DiffExclude)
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

	stats, err := eng.Git.DiffStat(r.Context(), fromRef, toPatchset.RefName, cfg.DiffExclude)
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

	diffText, err := eng.Git.FullDiff(r.Context(), fromRef, toPatchset.RefName, cfg.DiffExclude)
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

const maxLogResponseBytes = 256 * 1024

func serveChangeLog(w http.ResponseWriter, gitCommonDir, changeID string, psNum int, actor string) {
	if strings.Contains(actor, "/") || strings.Contains(actor, "..") {
		writeJSONError(w, http.StatusBadRequest, "invalid actor name")
		return
	}
	path := runner.LogPath(gitCommonDir, changeID, psNum, actor)
	snap, err := runner.ReadLogSnapshot(path, maxLogResponseBytes)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusOK, map[string]any{
				"log":              "",
				"log_offset":       0,
				"size":             0,
				"truncated":        false,
				"exists":           false,
				"format":           runner.LogFormatPlain,
				"current_activity": "",
				"step_count":       0,
				"steps":            []runner.StreamStep{},
			})
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	steps := snap.Parsed.Steps
	if steps == nil {
		steps = []runner.StreamStep{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"log":              snap.Log,
		"log_offset":       snap.LogOffset,
		"size":             snap.Size,
		"truncated":        snap.Truncated,
		"exists":           true,
		"format":           snap.Parsed.Format,
		"current_activity": snap.Parsed.CurrentActivity,
		"step_count":       len(steps),
		"steps":            steps,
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

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}
