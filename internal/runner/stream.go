package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"unicode"
)

const (
	LogFormatPlain = "plain"
	LogFormatJSONL = "jsonl"

	StepKindThinking = "thinking"
	StepKindTool     = "tool"
	StepKindText     = "text"
	StepKindStatus   = "status"
	StepKindError    = "error"
	StepKindRaw      = "raw"

	StepStatusRunning = "running"
	StepStatusDone    = "done"
	StepStatusError   = "error"

	maxStepContentBytes = 16 * 1024
	maxSummaryRunes     = 160
	maxStreamSteps      = 200
	maxLineBufferBytes  = 1 << 20
	stepTruncMarker     = "\n...[truncated]"
	maxStepTailBytes    = 512
)

type stepTailState struct {
	current      string
	lastNonEmpty string
}

// StreamStep represents a parsed logical step from an agent harness JSONL or text log stream.
type StreamStep struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Title      string `json:"title"`
	Summary    string `json:"summary,omitempty"`
	Content    string `json:"content,omitempty"`
	Status     string `json:"status"`
	DurationMs int64  `json:"duration_ms,omitempty"`
}

// ParsedLog represents the full parsed log view returned by /logs/ and Snapshot.
type ParsedLog struct {
	Format          string       `json:"format"`
	CurrentActivity string       `json:"current_activity,omitempty"`
	Steps           []StreamStep `json:"steps,omitempty"`
}

// StreamParser incrementally parses JSONL streams from Pi, Claude Code, Codex CLI,
// and Gemini CLI, falling back cleanly to plain text when no harness JSONL is present.
type StreamParser struct {
	mu              sync.Mutex
	format          string
	currentActivity string
	lineBuf         bytes.Buffer

	steps         []*StreamStep
	stepIndexByID map[string]int
	stepTails     map[string]*stepTailState
	dirtyIDs      map[string]struct{}
	dirtyOrder    []string
	nextSeq       int
	activeThinkID string
	activeTextID  string
	activeRawID   string
	claudeMsgID   string
	claudeBlocks  map[int]string
	skipOversized bool
}

// NewStreamParser constructs a new incremental stream parser defaulting to plain format.
func NewStreamParser() *StreamParser {
	return &StreamParser{
		format:        LogFormatPlain,
		stepIndexByID: make(map[string]int),
		stepTails:     make(map[string]*stepTailState),
		dirtyIDs:      make(map[string]struct{}),
		claudeBlocks:  make(map[int]string),
	}
}

// ParseLog parses a complete raw log payload into a ParsedLog snapshot.
func ParseLog(raw string) ParsedLog {
	p := NewStreamParser()
	p.Feed([]byte(raw))
	p.Flush()
	return p.Snapshot()
}

// Feed ingests a chunk of stdout/stderr bytes and parses any completed lines.
func (p *StreamParser) Feed(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	for len(chunk) > 0 {
		nl := bytes.IndexByte(chunk, '\n')
		if p.skipOversized {
			if nl < 0 {
				return
			}
			chunk = chunk[nl+1:]
			p.skipOversized = false
			continue
		}
		if nl >= 0 {
			seg := chunk[:nl]
			chunk = chunk[nl+1:]
			if p.lineBuf.Len() == 0 {
				if len(seg) > maxLineBufferBytes {
					seg = seg[:maxLineBufferBytes]
				}
				line := strings.TrimSuffix(string(seg), "\r")
				p.processLineLocked(line)
			} else {
				remaining := maxLineBufferBytes - p.lineBuf.Len()
				if remaining > 0 {
					if len(seg) > remaining {
						seg = seg[:remaining]
					}
					p.lineBuf.Write(seg)
				}
				line := strings.TrimSuffix(p.lineBuf.String(), "\r")
				p.lineBuf.Reset()
				p.processLineLocked(line)
			}
			continue
		}
		remaining := maxLineBufferBytes - p.lineBuf.Len()
		if len(chunk) >= remaining {
			if remaining > 0 {
				p.lineBuf.Write(chunk[:remaining])
			}
			line := strings.TrimSuffix(p.lineBuf.String(), "\r")
			p.lineBuf.Reset()
			p.skipOversized = true
			p.processLineLocked(line)
			return
		}
		p.lineBuf.Write(chunk)
		return
	}
}

// Flush parses any trailing partial line remaining in the buffer.
// Unterminated invalid JSON fragments in jsonl mode are ignored to avoid
// polluting in-progress log snapshots with phantom raw steps.
func (p *StreamParser) Flush() {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.skipOversized = false
	if p.lineBuf.Len() == 0 {
		return
	}
	line := strings.TrimSuffix(p.lineBuf.String(), "\r")
	p.lineBuf.Reset()
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return
	}
	if p.format == LogFormatJSONL && strings.HasPrefix(trimmed, "{") && !json.Valid([]byte(trimmed)) {
		return
	}
	p.processLineLocked(line)
}

// DrainUpdates returns the current format, activity, total step count, and only the
// steps created or modified since the last DrainUpdates call.
func (p *StreamParser) DrainUpdates() (format string, currentActivity string, stepCount int, updatedSteps []StreamStep) {
	p.mu.Lock()
	defer p.mu.Unlock()

	format = p.format
	currentActivity = p.currentActivity
	stepCount = len(p.steps)
	if len(p.dirtyOrder) > 0 {
		updatedSteps = make([]StreamStep, 0, len(p.dirtyOrder))
		for _, id := range p.dirtyOrder {
			if idx, ok := p.stepIndexByID[id]; ok && idx >= 0 && idx < len(p.steps) {
				updatedSteps = append(updatedSteps, *p.steps[idx])
			}
		}
		p.dirtyOrder = p.dirtyOrder[:0]
		clear(p.dirtyIDs)
	}
	return format, currentActivity, stepCount, updatedSteps
}

// Snapshot returns a complete copy of the parsed state.
func (p *StreamParser) Snapshot() ParsedLog {
	p.mu.Lock()
	defer p.mu.Unlock()

	out := ParsedLog{
		Format:          p.format,
		CurrentActivity: p.currentActivity,
	}
	if len(p.steps) > 0 {
		out.Steps = make([]StreamStep, len(p.steps))
		for i, st := range p.steps {
			out.Steps[i] = *st
		}
	}
	return out
}

func (p *StreamParser) nextID(prefix string) string {
	p.nextSeq++
	return fmt.Sprintf("%s-%d", prefix, p.nextSeq)
}

func (p *StreamParser) markDirtyLocked(id string) {
	if _, exists := p.dirtyIDs[id]; !exists {
		p.dirtyIDs[id] = struct{}{}
		p.dirtyOrder = append(p.dirtyOrder, id)
	}
}

func (p *StreamParser) upsertStepLocked(id, kind, title, status string) *StreamStep {
	if idx, ok := p.stepIndexByID[id]; ok && idx >= 0 && idx < len(p.steps) {
		st := p.steps[idx]
		changed := false
		if kind != "" && st.Kind != kind {
			st.Kind = kind
			changed = true
		}
		if title != "" && st.Title != title {
			st.Title = title
			changed = true
		}
		if status != "" && st.Status != status {
			st.Status = status
			changed = true
		}
		if changed {
			p.markDirtyLocked(id)
		}
		return st
	}

	st := &StreamStep{
		ID:     id,
		Kind:   kind,
		Title:  title,
		Status: status,
	}
	p.steps = append(p.steps, st)
	p.stepIndexByID[id] = len(p.steps) - 1
	p.evictOverflowStepsLocked()
	p.markDirtyLocked(id)
	return st
}

func (p *StreamParser) evictOverflowStepsLocked() {
	if len(p.steps) <= maxStreamSteps {
		return
	}
	drop := len(p.steps) - maxStreamSteps
	for i := 0; i < drop; i++ {
		evictedID := p.steps[i].ID
		delete(p.stepIndexByID, evictedID)
		delete(p.stepTails, evictedID)
		delete(p.dirtyIDs, evictedID)
	}
	p.steps = append([]*StreamStep(nil), p.steps[drop:]...)
	clear(p.stepIndexByID)
	for i, st := range p.steps {
		p.stepIndexByID[st.ID] = i
	}
	if len(p.dirtyOrder) > 0 {
		filtered := p.dirtyOrder[:0]
		for _, id := range p.dirtyOrder {
			if _, ok := p.stepIndexByID[id]; ok {
				filtered = append(filtered, id)
			}
		}
		p.dirtyOrder = filtered
	}
}

func (p *StreamParser) recordStepTailLocked(stepID, delta string) string {
	if stepID == "" {
		return ""
	}
	state := p.stepTails[stepID]
	if state == nil {
		state = &stepTailState{}
		p.stepTails[stepID] = state
	}
	if delta != "" {
		lines := strings.Split(delta, "\n")
		for i, seg := range lines {
			if i == 0 {
				state.current += seg
			} else {
				state.current = seg
			}
			if len(state.current) > maxStepTailBytes {
				start := len(state.current) - maxStepTailBytes
				for start < len(state.current) && (state.current[start]&0xC0) == 0x80 {
					start++
				}
				state.current = state.current[start:]
			}
			if trimmed := strings.TrimSpace(state.current); trimmed != "" {
				state.lastNonEmpty = trimmed
			}
		}
	}
	return state.lastNonEmpty
}

func (p *StreamParser) consumeStepTailLocked(stepID string) string {
	state := p.stepTails[stepID]
	if state == nil {
		return ""
	}
	delete(p.stepTails, stepID)
	return state.lastNonEmpty
}

func (p *StreamParser) appendStepContentLocked(st *StreamStep, delta string) bool {
	if st == nil || delta == "" {
		return false
	}
	if strings.HasSuffix(st.Content, stepTruncMarker) {
		return false
	}
	combined := st.Content + delta
	if len(combined) > maxStepContentBytes {
		cut := maxStepContentBytes - len(stepTruncMarker)
		if cut < 0 {
			cut = 0
		}
		for cut > 0 && (combined[cut]&0xC0) == 0x80 {
			cut--
		}
		combined = combined[:cut] + stepTruncMarker
	}
	st.Content = combined
	p.markDirtyLocked(st.ID)
	return true
}

func (p *StreamParser) setStepContentLocked(st *StreamStep, content string) {
	if st == nil {
		return
	}
	st.Content = ""
	if content != "" {
		p.appendStepContentLocked(st, content)
		return
	}
	p.markDirtyLocked(st.ID)
}

func (p *StreamParser) setActivityLocked(s string) {
	s = compactSnippet(s, maxSummaryRunes)
	if s != "" {
		p.currentActivity = s
	}
}

func (p *StreamParser) finishActiveTextAndThinkingLocked() {
	if p.activeThinkID != "" {
		if idx, ok := p.stepIndexByID[p.activeThinkID]; ok {
			if p.steps[idx].Status == StepStatusRunning {
				p.steps[idx].Status = StepStatusDone
				p.markDirtyLocked(p.activeThinkID)
			}
		}
		p.activeThinkID = ""
	}
	if p.activeTextID != "" {
		if idx, ok := p.stepIndexByID[p.activeTextID]; ok {
			if p.steps[idx].Status == StepStatusRunning {
				p.steps[idx].Status = StepStatusDone
				p.markDirtyLocked(p.activeTextID)
			}
		}
		p.activeTextID = ""
	}
}

func (p *StreamParser) processLineLocked(line string) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return
	}

	if strings.HasPrefix(trimmed, "{") {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &raw); err == nil {
			var evType string
			if rawType, ok := raw["type"]; ok {
				_ = json.Unmarshal(rawType, &evType)
			}
			if evType != "" && p.handleJSONEventLocked(evType, raw) {
				p.format = LogFormatJSONL
				return
			}
		}
	}

	if p.format == LogFormatJSONL {
		if p.activeRawID == "" {
			p.activeRawID = p.nextID("raw")
		}
		st := p.upsertStepLocked(p.activeRawID, StepKindRaw, "Stderr / Unstructured output", StepStatusDone)
		if p.appendStepContentLocked(st, line+"\n") {
			st.Summary = compactSnippet(trimmed, maxSummaryRunes)
		}
		p.setActivityLocked(trimmed)
		return
	}

	p.setActivityLocked(trimmed)
}

func (p *StreamParser) handleJSONEventLocked(evType string, raw map[string]json.RawMessage) bool {
	switch evType {
	// Pi (--mode json) lifecycle
	case "session":
		p.setActivityLocked("Session initialized")
		return true
	case "agent_start":
		p.setActivityLocked("Agent started")
		return true
	case "turn_start":
		p.setActivityLocked("Turn started")
		return true
	case "message_start":
		return true
	case "message_update":
		p.handlePiMessageUpdateLocked(raw)
		return true
	case "message_end":
		p.finishActiveTextAndThinkingLocked()
		return true
	case "turn_end":
		p.finishActiveTextAndThinkingLocked()
		return true
	case "agent_end":
		p.finishActiveTextAndThinkingLocked()
		p.setActivityLocked("Completed")
		return true
	case "tool_execution_start":
		p.handlePiToolStartLocked(raw)
		return true
	case "tool_execution_update":
		p.handlePiToolUpdateLocked(raw)
		return true
	case "tool_execution_end":
		p.handlePiToolEndLocked(raw)
		return true

	// Claude Code (--output-format stream-json)
	case "stream_event":
		var inner map[string]json.RawMessage
		if rawEv, ok := raw["event"]; ok {
			if err := json.Unmarshal(rawEv, &inner); err == nil {
				var innerType string
				if rt, ok := inner["type"]; ok {
					_ = json.Unmarshal(rt, &innerType)
				}
				p.handleClaudeStreamEventLocked(innerType, inner)
			}
		}
		return true
	case "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop":
		return p.handleClaudeStreamEventLocked(evType, raw)
	case "assistant":
		p.handleClaudeAssistantLocked(raw)
		return true
	case "user":
		p.handleClaudeUserLocked(raw)
		return true
	case "system":
		p.setActivityLocked("Session initialized")
		return true
	case "result":
		p.handleGenericResultLocked(raw)
		return true

	// Codex CLI (codex exec --json)
	case "thread.started":
		p.setActivityLocked("Thread started")
		return true
	case "turn.started":
		p.setActivityLocked("Turn started")
		return true
	case "turn.completed":
		p.finishActiveTextAndThinkingLocked()
		p.setActivityLocked("Turn completed")
		return true
	case "turn.failed":
		p.finishActiveTextAndThinkingLocked()
		errMsg := extractStringField(raw, "error", "message")
		if errMsg == "" {
			errMsg = "Turn failed"
		}
		id := p.nextID("err")
		st := p.upsertStepLocked(id, StepKindError, "Turn failed", StepStatusError)
		st.Summary = compactSnippet(errMsg, maxSummaryRunes)
		p.appendStepContentLocked(st, errMsg)
		p.setActivityLocked("Error: " + errMsg)
		return true
	case "item.started", "item.updated", "item.completed":
		p.handleCodexItemLocked(evType, raw)
		return true
	case "error":
		errMsg := extractStringField(raw, "message", "error")
		if errMsg == "" {
			errMsg = "Stream error"
		}
		id := p.nextID("err")
		st := p.upsertStepLocked(id, StepKindError, "Error", StepStatusError)
		st.Summary = compactSnippet(errMsg, maxSummaryRunes)
		p.appendStepContentLocked(st, errMsg)
		p.setActivityLocked("Error: " + errMsg)
		return true

	// Gemini CLI (--output-format stream-json)
	case "init":
		p.setActivityLocked("Session initialized")
		return true
	case "message":
		p.handleGeminiMessageLocked(raw)
		return true
	case "tool_use":
		p.handleGeminiToolUseLocked(raw)
		return true
	case "tool_result":
		p.handleGeminiToolResultLocked(raw)
		return true
	}

	return false
}

func (p *StreamParser) handlePiMessageUpdateLocked(raw map[string]json.RawMessage) {
	rawAME, ok := raw["assistantMessageEvent"]
	if !ok {
		return
	}
	var ame struct {
		Type     string `json:"type"`
		Delta    string `json:"delta"`
		ToolName string `json:"toolName"`
	}
	if err := json.Unmarshal(rawAME, &ame); err != nil {
		return
	}
	switch ame.Type {
	case "thinking_start":
		if p.activeThinkID == "" {
			p.activeThinkID = p.nextID("think")
		}
		p.upsertStepLocked(p.activeThinkID, StepKindThinking, "Thinking", StepStatusRunning)
		p.setActivityLocked("Thinking...")
	case "thinking_delta":
		if p.activeThinkID == "" {
			p.activeThinkID = p.nextID("think")
		}
		st := p.upsertStepLocked(p.activeThinkID, StepKindThinking, "Thinking", StepStatusRunning)
		tail := p.recordStepTailLocked(st.ID, ame.Delta)
		changed := p.appendStepContentLocked(st, ame.Delta)
		if tail != "" {
			if changed {
				st.Summary = compactSnippet(tail, maxSummaryRunes)
			}
			p.setActivityLocked("Thinking: " + tail)
		}
	case "thinking_end":
		if p.activeThinkID != "" {
			st := p.upsertStepLocked(p.activeThinkID, StepKindThinking, "Thinking", StepStatusDone)
			tail := p.consumeStepTailLocked(p.activeThinkID)
			if tail == "" && !strings.HasSuffix(st.Content, stepTruncMarker) {
				tail = lastNonEmptyLine(st.Content)
			}
			if tail != "" {
				if next := compactSnippet(tail, maxSummaryRunes); next != st.Summary {
					st.Summary = next
					p.markDirtyLocked(st.ID)
				}
			}
			p.activeThinkID = ""
		}

	case "text_start":
		if p.activeTextID == "" {
			p.activeTextID = p.nextID("text")
		}
		p.upsertStepLocked(p.activeTextID, StepKindText, "Assistant response", StepStatusRunning)
		p.setActivityLocked("Responding...")
	case "text_delta":
		if p.activeTextID == "" {
			p.activeTextID = p.nextID("text")
		}
		st := p.upsertStepLocked(p.activeTextID, StepKindText, "Assistant response", StepStatusRunning)
		tail := p.recordStepTailLocked(st.ID, ame.Delta)
		changed := p.appendStepContentLocked(st, ame.Delta)
		if tail != "" {
			if changed {
				st.Summary = compactSnippet(tail, maxSummaryRunes)
			}
			p.setActivityLocked("Responding: " + tail)
		}
	case "text_end":
		if p.activeTextID != "" {
			st := p.upsertStepLocked(p.activeTextID, StepKindText, "Assistant response", StepStatusDone)
			tail := p.consumeStepTailLocked(p.activeTextID)
			if tail == "" && !strings.HasSuffix(st.Content, stepTruncMarker) {
				tail = lastNonEmptyLine(st.Content)
			}
			if tail != "" {
				if next := compactSnippet(tail, maxSummaryRunes); next != st.Summary {
					st.Summary = next
					p.markDirtyLocked(st.ID)
				}
			}
			p.activeTextID = ""
		}

	case "toolcall_start":
		if ame.ToolName != "" {
			p.setActivityLocked("Preparing tool: " + ame.ToolName)
		} else {
			p.setActivityLocked("Preparing tool call...")
		}
	case "toolcall_delta", "toolcall_end":
		if ame.ToolName != "" {
			p.setActivityLocked("Preparing tool: " + ame.ToolName)
		}
	}
}

func (p *StreamParser) handlePiToolStartLocked(raw map[string]json.RawMessage) {
	p.finishActiveTextAndThinkingLocked()
	toolCallID := extractStringField(raw, "toolCallId", "id")
	if toolCallID == "" {
		toolCallID = p.nextID("tool")
	}
	stepID := "tool:" + toolCallID
	toolName := extractStringField(raw, "toolName", "name")
	if toolName == "" {
		toolName = "tool"
	}
	title := formatToolTitle(toolName, raw["args"])
	st := p.upsertStepLocked(stepID, StepKindTool, title, StepStatusRunning)
	if argsText := formatRawJSONCompact(raw["args"]); argsText != "" {
		p.setStepContentLocked(st, argsText)
		st.Summary = compactSnippet(argsText, maxSummaryRunes)
	}
	p.setActivityLocked(title)
}

func (p *StreamParser) handlePiToolUpdateLocked(raw map[string]json.RawMessage) {
	toolCallID := extractStringField(raw, "toolCallId", "id")
	if toolCallID == "" {
		return
	}
	stepID := "tool:" + toolCallID
	idx, ok := p.stepIndexByID[stepID]
	if !ok {
		return
	}
	st := p.steps[idx]
	chunk := extractTextPayload(raw["partialResult"])
	if chunk == "" {
		chunk = extractStringField(raw, "delta", "output", "text")
	}
	if chunk != "" {
		if st.Content != "" && !strings.HasSuffix(st.Content, "\n") {
			p.appendStepContentLocked(st, "\n")
		}
		changed := p.appendStepContentLocked(st, chunk)
		if tail := lastNonEmptyLine(chunk); tail != "" {
			if changed {
				st.Summary = compactSnippet(tail, maxSummaryRunes)
			}
			p.setActivityLocked(st.Title + " — " + tail)
		}
	}
}

func (p *StreamParser) handlePiToolEndLocked(raw map[string]json.RawMessage) {
	toolCallID := extractStringField(raw, "toolCallId", "id")
	if toolCallID == "" {
		return
	}
	stepID := "tool:" + toolCallID
	toolName := extractStringField(raw, "toolName", "name")
	if toolName == "" {
		toolName = "tool"
	}

	var isErr bool
	if rawErr, ok := raw["isError"]; ok {
		_ = json.Unmarshal(rawErr, &isErr)
	}
	status := StepStatusDone
	if isErr {
		status = StepStatusError
	}

	st := p.upsertStepLocked(stepID, StepKindTool, "", status)
	if st.Title == "" {
		st.Title = "Tool: " + toolName
	}
	if rawDur, ok := raw["durationMs"]; ok {
		var dur int64
		if json.Unmarshal(rawDur, &dur) == nil && dur > 0 {
			st.DurationMs = dur
		}
	}
	resText := extractTextPayload(raw["result"])
	if resText == "" {
		resText = extractTextPayload(raw["error"])
	}
	if resText != "" {
		if st.Content != "" && !strings.HasSuffix(st.Content, "\n") {
			p.appendStepContentLocked(st, "\n---\n")
		}
		p.appendStepContentLocked(st, resText)
		if tail := lastNonEmptyLine(resText); tail != "" {
			st.Summary = compactSnippet(tail, maxSummaryRunes)
		}
	}
	p.markDirtyLocked(stepID)
}

func (p *StreamParser) claudeBlockStepIDLocked(prefix string, idx int) string {
	if p.claudeMsgID != "" {
		return fmt.Sprintf("claude:%s:%d", p.claudeMsgID, idx)
	}
	if stepID := p.claudeBlocks[idx]; stepID != "" {
		return stepID
	}
	return p.nextID(prefix)
}

func (p *StreamParser) handleClaudeStreamEventLocked(evType string, raw map[string]json.RawMessage) bool {
	switch evType {
	case "content_block_start":
		var pld struct {
			Index        int `json:"index"`
			ContentBlock struct {
				Type  string          `json:"type"`
				ID    string          `json:"id"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			} `json:"content_block"`
		}
		if json.Unmarshal(raw["content_block"], &pld.ContentBlock) != nil {
			return true
		}
		_ = json.Unmarshal(raw["index"], &pld.Index)
		switch pld.ContentBlock.Type {
		case "thinking":
			stepID := p.claudeBlockStepIDLocked("think", pld.Index)
			p.claudeBlocks[pld.Index] = stepID
			p.upsertStepLocked(stepID, StepKindThinking, "Thinking", StepStatusRunning)
			p.setActivityLocked("Thinking...")
		case "text":
			stepID := p.claudeBlockStepIDLocked("text", pld.Index)
			p.claudeBlocks[pld.Index] = stepID
			p.upsertStepLocked(stepID, StepKindText, "Assistant response", StepStatusRunning)
			p.setActivityLocked("Responding...")
		case "tool_use":
			id := pld.ContentBlock.ID
			if id == "" {
				id = p.nextID("tool")
			}
			stepID := "tool:" + id
			p.claudeBlocks[pld.Index] = stepID
			title := formatToolTitle(pld.ContentBlock.Name, pld.ContentBlock.Input)
			p.upsertStepLocked(stepID, StepKindTool, title, StepStatusRunning)
			p.setActivityLocked(title)
		}
		return true

	case "content_block_delta":
		var idx int
		_ = json.Unmarshal(raw["index"], &idx)
		stepID := p.claudeBlocks[idx]
		var delta struct {
			Type        string `json:"type"`
			Thinking    string `json:"thinking"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
		}
		if json.Unmarshal(raw["delta"], &delta) != nil {
			return true
		}
		switch delta.Type {
		case "thinking_delta":
			if stepID == "" {
				stepID = p.claudeBlockStepIDLocked("think", idx)
				p.claudeBlocks[idx] = stepID
			}
			st := p.upsertStepLocked(stepID, StepKindThinking, "Thinking", StepStatusRunning)
			tail := p.recordStepTailLocked(st.ID, delta.Thinking)
			changed := p.appendStepContentLocked(st, delta.Thinking)
			if tail != "" {
				if changed {
					st.Summary = compactSnippet(tail, maxSummaryRunes)
				}
				p.setActivityLocked("Thinking: " + tail)
			}
		case "text_delta":
			if stepID == "" {
				stepID = p.claudeBlockStepIDLocked("text", idx)
				p.claudeBlocks[idx] = stepID
			}
			st := p.upsertStepLocked(stepID, StepKindText, "Assistant response", StepStatusRunning)
			tail := p.recordStepTailLocked(st.ID, delta.Text)
			changed := p.appendStepContentLocked(st, delta.Text)
			if tail != "" {
				if changed {
					st.Summary = compactSnippet(tail, maxSummaryRunes)
				}
				p.setActivityLocked("Responding: " + tail)
			}
		case "input_json_delta":
			if stepID != "" {
				if sIdx, ok := p.stepIndexByID[stepID]; ok {
					st := p.steps[sIdx]
					p.appendStepContentLocked(st, delta.PartialJSON)
				}
			}
		}
		return true

	case "content_block_stop":
		var idx int
		_ = json.Unmarshal(raw["index"], &idx)
		if stepID := p.claudeBlocks[idx]; stepID != "" {
			if sIdx, ok := p.stepIndexByID[stepID]; ok {
				st := p.steps[sIdx]
				if st.Kind != StepKindTool && st.Status == StepStatusRunning {
					st.Status = StepStatusDone
					if tail := p.consumeStepTailLocked(stepID); tail != "" {
						st.Summary = compactSnippet(tail, maxSummaryRunes)
					}
					p.markDirtyLocked(stepID)
				}
			}
		}
		return true

	case "message_start":
		var msg struct {
			ID string `json:"id"`
		}
		if rawMsg, ok := raw["message"]; ok {
			_ = json.Unmarshal(rawMsg, &msg)
		}
		p.claudeMsgID = msg.ID
		p.claudeBlocks = make(map[int]string)
		return true
	case "ping", "message_delta":
		return true
	case "message_stop":
		p.finishActiveTextAndThinkingLocked()
		for _, stepID := range p.claudeBlocks {
			if sIdx, ok := p.stepIndexByID[stepID]; ok {
				st := p.steps[sIdx]
				if st.Kind != StepKindTool && st.Status == StepStatusRunning {
					st.Status = StepStatusDone
					if tail := p.consumeStepTailLocked(stepID); tail != "" {
						st.Summary = compactSnippet(tail, maxSummaryRunes)
					}
					p.markDirtyLocked(stepID)
				}
			}
		}
		return true
	}
	return false
}

func (p *StreamParser) resolveClaudeAssistantStepIDLocked(msgID string, idx int, kind string, blkID string, fallbackPrefix string) (string, bool) {
	if msgID != "" {
		return fmt.Sprintf("claude:%s:%d", msgID, idx), msgID == p.claudeMsgID
	}
	if p.claudeMsgID != "" {
		return fmt.Sprintf("claude:%s:%d", p.claudeMsgID, idx), true
	}
	if existing := p.claudeBlocks[idx]; existing != "" {
		if sIdx, ok := p.stepIndexByID[existing]; ok && p.steps[sIdx].Kind == kind {
			return existing, true
		}
	}
	id := blkID
	if id == "" {
		id = p.nextID(fmt.Sprintf("%s-%d", fallbackPrefix, idx))
	}
	prefix := "text:"
	if kind == StepKindThinking {
		prefix = "think:"
	}
	return prefix + id, false
}

func (p *StreamParser) handleClaudeAssistantLocked(raw map[string]json.RawMessage) {
	var msg struct {
		ID      string `json:"id"`
		Content []struct {
			Type     string          `json:"type"`
			ID       string          `json:"id"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
			Text     string          `json:"text"`
			Thinking string          `json:"thinking"`
		} `json:"content"`
	}
	if rawMsg, ok := raw["message"]; !ok || json.Unmarshal(rawMsg, &msg) != nil {
		return
	}
	matchedStream := false
	for i, blk := range msg.Content {
		switch blk.Type {
		case "thinking":
			stepID, reused := p.resolveClaudeAssistantStepIDLocked(msg.ID, i, StepKindThinking, blk.ID, "cthink")
			if reused {
				matchedStream = true
			}
			st := p.upsertStepLocked(stepID, StepKindThinking, "Thinking", StepStatusDone)
			if st.Content == "" && blk.Thinking != "" {
				p.appendStepContentLocked(st, blk.Thinking)
				st.Summary = compactSnippet(lastNonEmptyLine(blk.Thinking), maxSummaryRunes)
			}
			p.setActivityLocked("Thinking: " + blk.Thinking)
		case "text":
			stepID, reused := p.resolveClaudeAssistantStepIDLocked(msg.ID, i, StepKindText, blk.ID, "ctext")
			if reused {
				matchedStream = true
			}
			st := p.upsertStepLocked(stepID, StepKindText, "Assistant response", StepStatusDone)
			if st.Content == "" && blk.Text != "" {
				p.appendStepContentLocked(st, blk.Text)
				st.Summary = compactSnippet(lastNonEmptyLine(blk.Text), maxSummaryRunes)
			}
			p.setActivityLocked("Responding: " + blk.Text)
		case "tool_use":
			id := blk.ID
			if id == "" {
				id = p.nextID("tool")
			}
			title := formatToolTitle(blk.Name, blk.Input)
			st := p.upsertStepLocked("tool:"+id, StepKindTool, title, StepStatusRunning)
			if st.Content == "" {
				if argsText := formatRawJSONCompact(blk.Input); argsText != "" {
					p.setStepContentLocked(st, argsText)
				}
			}
			p.setActivityLocked(title)
		}
	}
	if matchedStream {
		p.claudeBlocks = make(map[int]string)
		p.claudeMsgID = ""
	}
}

func (p *StreamParser) handleClaudeUserLocked(raw map[string]json.RawMessage) {
	var msg struct {
		Content []struct {
			Type      string          `json:"type"`
			ToolUseID string          `json:"tool_use_id"`
			IsError   bool            `json:"is_error"`
			Content   json.RawMessage `json:"content"`
		} `json:"content"`
	}
	if rawMsg, ok := raw["message"]; !ok || json.Unmarshal(rawMsg, &msg) != nil {
		return
	}
	for _, blk := range msg.Content {
		if blk.Type != "tool_result" || blk.ToolUseID == "" {
			continue
		}
		stepID := "tool:" + blk.ToolUseID
		status := StepStatusDone
		if blk.IsError {
			status = StepStatusError
		}
		st := p.upsertStepLocked(stepID, StepKindTool, "", status)
		if resText := extractTextPayload(blk.Content); resText != "" {
			if st.Content != "" && !strings.HasSuffix(st.Content, "\n") {
				p.appendStepContentLocked(st, "\n---\n")
			}
			p.appendStepContentLocked(st, resText)
			if next := compactSnippet(lastNonEmptyLine(resText), maxSummaryRunes); next != st.Summary {
				st.Summary = next
				p.markDirtyLocked(st.ID)
			}
		}
	}
}

func (p *StreamParser) handleCodexItemLocked(evType string, raw map[string]json.RawMessage) {
	var item struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Text    string `json:"text"`
		Command string `json:"command"`
		Tool    string `json:"tool"`
		Server  string `json:"server"`
		Status  string `json:"status"`
		Output  string `json:"aggregated_output"`
	}
	if rawItem, ok := raw["item"]; !ok || json.Unmarshal(rawItem, &item) != nil {
		return
	}
	id := item.ID
	if id == "" {
		id = p.nextID("codex")
	}
	stepID := "codex:" + id
	status := StepStatusRunning
	if evType == "item.completed" {
		status = StepStatusDone
		if strings.EqualFold(item.Status, "failed") || strings.EqualFold(item.Status, "error") {
			status = StepStatusError
		}
	}

	switch item.Type {
	case "reasoning":
		st := p.upsertStepLocked(stepID, StepKindThinking, "Reasoning", status)
		if item.Text != "" {
			p.setStepContentLocked(st, item.Text)
			st.Summary = compactSnippet(lastNonEmptyLine(item.Text), maxSummaryRunes)
			p.setActivityLocked("Thinking: " + item.Text)
		}
	case "agent_message":
		st := p.upsertStepLocked(stepID, StepKindText, "Assistant response", status)
		if item.Text != "" {
			p.setStepContentLocked(st, item.Text)
			st.Summary = compactSnippet(lastNonEmptyLine(item.Text), maxSummaryRunes)
			p.setActivityLocked("Responding: " + item.Text)
		}
	case "command_execution":
		title := "Tool: bash"
		if item.Command != "" {
			title = "Tool: bash " + compactSnippet(item.Command, 80)
		}
		st := p.upsertStepLocked(stepID, StepKindTool, title, status)
		if item.Output != "" {
			p.setStepContentLocked(st, item.Output)
			st.Summary = compactSnippet(lastNonEmptyLine(item.Output), maxSummaryRunes)
		}
		p.setActivityLocked(title)
	case "mcp_tool_call":
		toolLabel := item.Tool
		if item.Server != "" && toolLabel != "" {
			toolLabel = item.Server + "/" + toolLabel
		}
		if toolLabel == "" {
			toolLabel = "mcp"
		}
		title := "Tool: " + toolLabel
		p.upsertStepLocked(stepID, StepKindTool, title, status)
		p.setActivityLocked(title)
	default:
		title := "Item: " + item.Type
		p.upsertStepLocked(stepID, StepKindTool, title, status)
		p.setActivityLocked(title)
	}
}

func (p *StreamParser) handleGeminiMessageLocked(raw map[string]json.RawMessage) {
	role := extractStringField(raw, "role")
	if role != "" && role != "assistant" && role != "model" {
		return
	}
	content := extractStringField(raw, "content", "text")
	if content == "" {
		return
	}
	stepID := p.nextID("gtext")
	st := p.upsertStepLocked(stepID, StepKindText, "Assistant response", StepStatusDone)
	p.appendStepContentLocked(st, content)
	st.Summary = compactSnippet(lastNonEmptyLine(content), maxSummaryRunes)
	p.setActivityLocked("Responding: " + content)
}

func (p *StreamParser) handleGeminiToolUseLocked(raw map[string]json.RawMessage) {
	id := extractStringField(raw, "tool_id", "id")
	if id == "" {
		id = p.nextID("gtool")
	}
	name := extractStringField(raw, "tool_name", "name")
	if name == "" {
		name = "tool"
	}
	argsRaw := raw["parameters"]
	if len(argsRaw) == 0 {
		argsRaw = raw["args"]
	}
	title := formatToolTitle(name, argsRaw)
	st := p.upsertStepLocked("tool:"+id, StepKindTool, title, StepStatusRunning)
	if argsText := formatRawJSONCompact(argsRaw); argsText != "" {
		p.setStepContentLocked(st, argsText)
	}
	p.setActivityLocked(title)
}

func (p *StreamParser) handleGeminiToolResultLocked(raw map[string]json.RawMessage) {
	id := extractStringField(raw, "tool_id", "id")
	if id == "" {
		return
	}
	statusStr := extractStringField(raw, "status")
	status := StepStatusDone
	if strings.EqualFold(statusStr, "error") || strings.EqualFold(statusStr, "failed") {
		status = StepStatusError
	}
	st := p.upsertStepLocked("tool:"+id, StepKindTool, "", status)
	resText := extractTextPayload(raw["output"])
	if resText == "" {
		resText = extractTextPayload(raw["error"])
	}
	if resText != "" {
		if st.Content != "" && !strings.HasSuffix(st.Content, "\n") {
			p.appendStepContentLocked(st, "\n---\n")
		}
		p.appendStepContentLocked(st, resText)
		if next := compactSnippet(lastNonEmptyLine(resText), maxSummaryRunes); next != st.Summary {
			st.Summary = next
			p.markDirtyLocked(st.ID)
		}
	}
}

func (p *StreamParser) handleGenericResultLocked(raw map[string]json.RawMessage) {
	p.finishActiveTextAndThinkingLocked()
	var isErr bool
	if re, ok := raw["is_error"]; ok {
		_ = json.Unmarshal(re, &isErr)
	}
	if isErr || strings.EqualFold(extractStringField(raw, "status"), "error") {
		msg := extractStringField(raw, "result", "error", "message")
		if msg == "" {
			msg = "Failed"
		}
		id := p.nextID("err")
		st := p.upsertStepLocked(id, StepKindError, "Result error", StepStatusError)
		st.Summary = compactSnippet(msg, maxSummaryRunes)
		p.appendStepContentLocked(st, msg)
		p.setActivityLocked("Error: " + msg)
		return
	}
	p.setActivityLocked("Completed")
}

func formatToolTitle(toolName string, rawArgs json.RawMessage) string {
	if toolName == "" {
		toolName = "tool"
	}
	var args map[string]any
	if len(rawArgs) > 0 && json.Unmarshal(rawArgs, &args) == nil && len(args) > 0 {
		for _, key := range []string{"path", "file_path", "command", "change_id", "query", "pattern", "cwd", "actor"} {
			if val, ok := args[key]; ok {
				if s, ok := val.(string); ok && strings.TrimSpace(s) != "" {
					return fmt.Sprintf("Tool: %s %s", toolName, compactSnippet(s, 80))
				}
			}
		}
	}
	return "Tool: " + toolName
}

func formatRawJSONCompact(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	var buf bytes.Buffer
	if json.Indent(&buf, trimmed, "", "  ") == nil {
		return buf.String()
	}
	return string(trimmed)
}

func extractStringField(raw map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		v, ok := raw[k]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(v, &s) == nil && s != "" {
			return s
		}
	}
	return ""
}

func extractTextPayload(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(trimmed, &obj) == nil {
		if text := extractStringField(obj, "text", "message", "output", "error"); text != "" {
			return text
		}
		if contentRaw, ok := obj["content"]; ok {
			if c := extractTextPayload(contentRaw); c != "" {
				return c
			}
		}
		// Fall back to compact JSON for structured result objects.
		return formatRawJSONCompact(trimmed)
	}
	var arr []json.RawMessage
	if json.Unmarshal(trimmed, &arr) == nil {
		var parts []string
		for _, item := range arr {
			if p := extractTextPayload(item); p != "" {
				parts = append(parts, p)
			}
		}
		return strings.Join(parts, "\n")
	}
	return string(trimmed)
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		t := strings.TrimSpace(lines[i])
		if t != "" {
			return t
		}
	}
	return ""
}

func compactSnippet(s string, maxRunes int) string {
	var b strings.Builder
	b.Grow(min(len(s), maxRunes))
	lastSpace := false
	runeCount := 0
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteByte(' ')
				runeCount++
				lastSpace = true
			}
		} else {
			b.WriteRune(r)
			runeCount++
			lastSpace = false
		}
		if maxRunes > 0 && runeCount >= maxRunes {
			return strings.TrimSpace(b.String()) + "..."
		}
	}
	return strings.TrimSpace(b.String())
}
