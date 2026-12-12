package mcp

import "encoding/json"

type progressMeta struct {
	ProgressToken json.RawMessage `json:"progressToken,omitempty"`
}

type progressNotification struct {
	JSONRPC string         `json:"jsonrpc"`
	Method  string         `json:"method"`
	Params  map[string]any `json:"params"`
}

func (s *Server) newProgressNotifier(meta *progressMeta) func(progress, total float64, message string) {
	if meta == nil || len(meta.ProgressToken) == 0 || string(meta.ProgressToken) == "null" {
		return nil
	}
	var token any
	if err := json.Unmarshal(meta.ProgressToken, &token); err != nil {
		return nil
	}
	return func(progress, total float64, message string) {
		_ = s.writeJSON(progressNotification{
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
