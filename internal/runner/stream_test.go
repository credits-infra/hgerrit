package runner

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStreamParserPiModeJSONAcrossChunksAndDrainUpdates(t *testing.T) {
	p := NewStreamParser()

	events := []string{
		`{"type":"session","version":3,"id":"sess-1","cwd":"/tmp/wt"}`,
		`{"type":"agent_start"}`,
		`{"type":"turn_start"}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"thinking_start"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"Checking pool lock"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":" ordering"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"thinking_end"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"toolcall_start","toolName":"read"}}`,
		`{"type":"tool_execution_start","toolCallId":"tc-1","toolName":"read","args":{"path":"internal/daemon/pool.go"}}`,
		`{"type":"tool_execution_update","toolCallId":"tc-1","partialResult":"line 1\nline 2"}`,
		`{"type":"tool_execution_end","toolCallId":"tc-1","toolName":"read","isError":false,"durationMs":120,"result":{"content":[{"type":"text","text":"package daemon"}]}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_start"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"Looks solid."}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_end"}}`,
		`{"type":"turn_end"}`,
		`{"type":"agent_end"}`,
	}
	payload := strings.Join(events, "\n") + "\n"

	// Split mid-line across multiple chunks to verify line buffering.
	mid := len(payload) / 2
	p.Feed([]byte(payload[:mid]))
	fmt1, act1, cnt1, upd1 := p.DrainUpdates()
	if fmt1 != LogFormatJSONL || act1 == "" || cnt1 == 0 || len(upd1) == 0 {
		t.Fatalf("unexpected first drain: fmt=%q act=%q cnt=%d upd=%+v", fmt1, act1, cnt1, upd1)
	}

	p.Feed([]byte(payload[mid:]))
	p.Flush()
	fmt2, act2, cnt2, upd2 := p.DrainUpdates()
	if fmt2 != LogFormatJSONL || act2 != "Completed" || cnt2 != 3 {
		t.Fatalf("unexpected second drain: fmt=%q act=%q cnt=%d upd=%+v", fmt2, act2, cnt2, upd2)
	}
	if len(upd2) == 0 {
		t.Fatal("expected incremental updates in second drain")
	}

	// Draining again with no new input must yield empty updatedSteps.
	_, _, cnt3, upd3 := p.DrainUpdates()
	if cnt3 != 3 || len(upd3) != 0 {
		t.Fatalf("expected no duplicate dirty steps on idle drain, got cnt=%d upd=%+v", cnt3, upd3)
	}

	snap := p.Snapshot()
	if snap.Format != LogFormatJSONL || len(snap.Steps) != 3 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	if snap.Steps[0].Kind != StepKindThinking || snap.Steps[0].Status != StepStatusDone || snap.Steps[0].Content != "Checking pool lock ordering" {
		t.Fatalf("unexpected thinking step: %+v", snap.Steps[0])
	}
	if snap.Steps[1].Kind != StepKindTool || snap.Steps[1].Title != "Tool: read internal/daemon/pool.go" || snap.Steps[1].DurationMs != 120 || snap.Steps[1].Status != StepStatusDone {
		t.Fatalf("unexpected tool step: %+v", snap.Steps[1])
	}
	if snap.Steps[2].Kind != StepKindText || snap.Steps[2].Content != "Looks solid." || snap.Steps[2].Status != StepStatusDone {
		t.Fatalf("unexpected text step: %+v", snap.Steps[2])
	}
}

func TestStreamParserClaudeCodexGeminiAndMixedFallback(t *testing.T) {
	// 1. Claude Code stream-json
	claudeLog := strings.Join([]string{
		`{"type":"system","subtype":"init"}`,
		`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Inspecting diff"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_stop","index":0}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tu-1","name":"Bash","input":{"command":"go test ./..."}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu-1","is_error":true,"content":"test failed"}]}}`,
		`{"type":"result","is_error":false}`,
	}, "\n")
	cSnap := ParseLog(claudeLog)
	if cSnap.Format != LogFormatJSONL || len(cSnap.Steps) != 2 {
		t.Fatalf("unexpected Claude parsed log: %+v", cSnap)
	}
	if cSnap.Steps[1].Status != StepStatusError || cSnap.Steps[1].Title != "Tool: Bash go test ./..." {
		t.Fatalf("expected Claude failed tool step, got %+v", cSnap.Steps[1])
	}

	// 2. Codex CLI exec --json
	codexLog := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t-1"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.completed","item":{"id":"i-1","type":"reasoning","text":"Checking lock"}}`,
		`{"type":"item.completed","item":{"id":"i-2","type":"command_execution","command":"git status","status":"completed","aggregated_output":"clean"}}`,
		`{"type":"item.completed","item":{"id":"i-3","type":"agent_message","text":"All good"}}`,
		`{"type":"turn.completed"}`,
	}, "\n")
	xSnap := ParseLog(codexLog)
	if xSnap.Format != LogFormatJSONL || len(xSnap.Steps) != 3 {
		t.Fatalf("unexpected Codex parsed log: %+v", xSnap)
	}
	if xSnap.Steps[1].Title != "Tool: bash git status" || !strings.Contains(xSnap.Steps[1].Content, "clean") {
		t.Fatalf("unexpected Codex command step: %+v", xSnap.Steps[1])
	}

	// 3. Gemini CLI stream-json + mixed stderr line
	geminiLog := strings.Join([]string{
		`{"type":"init","model":"gemini-2.5"}`,
		`{"type":"tool_use","tool_id":"g-1","tool_name":"read_file","parameters":{"file_path":"main.go"}}`,
		`stderr warning: cache miss`,
		`{"type":"tool_result","tool_id":"g-1","status":"success","output":"package main"}`,
		`{"type":"message","role":"assistant","content":"Reviewed main.go"}`,
		`{"type":"result","status":"success"}`,
	}, "\n")
	gSnap := ParseLog(geminiLog)
	if gSnap.Format != LogFormatJSONL || len(gSnap.Steps) != 3 {
		t.Fatalf("unexpected Gemini parsed log: %+v", gSnap)
	}
	if gSnap.Steps[1].Kind != StepKindRaw || !strings.Contains(gSnap.Steps[1].Content, "stderr warning") {
		t.Fatalf("expected mixed stderr preserved in raw step, got %+v", gSnap.Steps[1])
	}

	// 4. Plain text fallback
	plainSnap := ParseLog("line one\n{\"ok\":true}\nfinal status line\n")
	if plainSnap.Format != LogFormatPlain || len(plainSnap.Steps) != 0 {
		t.Fatalf("expected plain fallback without fake steps, got %+v", plainSnap)
	}
	if plainSnap.CurrentActivity != "final status line" {
		t.Fatalf("expected CurrentActivity='final status line', got %q", plainSnap.CurrentActivity)
	}
}

func TestStreamParserHardeningAndBounds(t *testing.T) {
	// 1. Claude stream_event with message_start and ping must not pollute raw steps.
	claudePartial := strings.Join([]string{
		`{"type":"stream_event","event":{"type":"message_start"}}`,
		`{"type":"stream_event","event":{"type":"ping"}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_stop","index":0}}`,
	}, "\n") + "\n"
	cSnap := ParseLog(claudePartial)
	if cSnap.Format != LogFormatJSONL || len(cSnap.Steps) != 1 || cSnap.Steps[0].Kind != StepKindText {
		t.Fatalf("expected only 1 text step without raw fallback, got %+v", cSnap)
	}

	// 2. Oversized tool arguments (> 20 KB) must be capped at maxStepContentBytes in Pi/Claude/Gemini.
	bigArg := strings.Repeat("A", 24*1024)
	piBig := `{"type":"tool_execution_start","toolCallId":"big-pi","toolName":"write","args":{"content":"` + bigArg + `"}}` + "\n"
	claudeBig := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"big-cl","name":"Write","input":{"content":"` + bigArg + `"}}]}}` + "\n"
	geminiBig := `{"type":"tool_use","tool_id":"big-gm","tool_name":"write","parameters":{"content":"` + bigArg + `"}}` + "\n"
	for name, payload := range map[string]string{"pi": piBig, "claude": claudeBig, "gemini": geminiBig} {
		snap := ParseLog(payload)
		if len(snap.Steps) != 1 {
			t.Fatalf("%s: expected 1 step, got %+v", name, snap)
		}
		if len(snap.Steps[0].Content) > maxStepContentBytes || !strings.HasSuffix(snap.Steps[0].Content, "\n...[truncated]") {
			t.Fatalf("%s: expected step content capped at %d with truncation marker, got len=%d", name, maxStepContentBytes, len(snap.Steps[0].Content))
		}
	}

	// 3. Oversized line > 1 MiB without newline stays bounded and parser recovers after '\n'.
	p := NewStreamParser()
	huge := strings.Repeat("X", maxLineBufferBytes+128*1024) + "\n"
	p.Feed([]byte(huge))
	p.Feed([]byte(`{"type":"agent_start"}` + "\n"))
	p.Flush()
	hugeSnap := p.Snapshot()
	if hugeSnap.Format != LogFormatJSONL || hugeSnap.CurrentActivity != "Agent started" {
		t.Fatalf("expected parser to recover after oversized line, got %+v", hugeSnap)
	}

	// 4. In-progress JSONL log ending mid-JSON object must ignore truncated trailing fragment.
	inProgress := strings.Join([]string{
		`{"type":"agent_start"}`,
		`{"type":"tool_execution_start","toolCallId":"t1","toolName":"read","args":{"path":"a.go"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"partial`,
	}, "\n")
	liveSnap := ParseLog(inProgress)
	if liveSnap.Format != LogFormatJSONL || len(liveSnap.Steps) != 1 {
		t.Fatalf("expected truncated trailing JSON fragment ignored without raw step, got %+v", liveSnap)
	}
	if liveSnap.CurrentActivity != "Tool: read a.go" {
		t.Fatalf("expected CurrentActivity preserved as 'Tool: read a.go', got %q", liveSnap.CurrentActivity)
	}
}

func TestStreamParserClaudePartialMessagesDeduplicatesBlocks(t *testing.T) {
	cases := []struct {
		name  string
		msgID string
	}{
		{name: "with_message_id", msgID: "msg_01abc"},
		{name: "without_message_id", msgID: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msgHeader := `{"role":"assistant"}`
			assistantMsg := `{"role":"assistant","content":[{"type":"thinking","thinking":"First thought"},{"type":"text","text":"Final answer"}]}`
			if tc.msgID != "" {
				msgHeader = `{"id":"` + tc.msgID + `","role":"assistant"}`
				assistantMsg = `{"id":"` + tc.msgID + `","role":"assistant","content":[{"type":"thinking","thinking":"First thought"},{"type":"text","text":"Final answer"}]}`
			}

			lines := []string{
				`{"type":"stream_event","event":{"type":"message_start","message":` + msgHeader + `}}`,
				`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}}`,
				`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"First thought"}}}`,
				`{"type":"stream_event","event":{"type":"content_block_stop","index":0}}`,
				`{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}}`,
				`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Final answer"}}}`,
				`{"type":"stream_event","event":{"type":"content_block_stop","index":1}}`,
				`{"type":"stream_event","event":{"type":"message_stop"}}`,
				`{"type":"assistant","message":` + assistantMsg + `}`,
			}

			p := NewStreamParser()
			for _, line := range lines {
				p.Feed([]byte(line + "\n"))
			}
			p.Flush()

			snap := p.Snapshot()
			if snap.Format != LogFormatJSONL {
				t.Fatalf("expected JSONL format, got %q", snap.Format)
			}
			if len(snap.Steps) != 2 {
				t.Fatalf("expected 2 deduplicated steps (thinking+text), got %d: %+v", len(snap.Steps), snap.Steps)
			}
			if snap.Steps[0].Kind != StepKindThinking || snap.Steps[0].Status != StepStatusDone || snap.Steps[0].Content != "First thought" {
				t.Fatalf("unexpected thinking step: %+v", snap.Steps[0])
			}
			if snap.Steps[1].Kind != StepKindText || snap.Steps[1].Status != StepStatusDone || snap.Steps[1].Content != "Final answer" {
				t.Fatalf("unexpected text step: %+v", snap.Steps[1])
			}
		})
	}
}

func TestStreamParserTruncatedStepAvoidsRedirtyAndKeepsLiveActivity(t *testing.T) {
	p := NewStreamParser()
	p.Feed([]byte(`{"type":"agent_start"}` + "\n"))
	p.Feed([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"thinking_start"}}` + "\n"))

	chunk := strings.Repeat("a", 5000)
	for i := 0; i < 4; i++ {
		line, _ := json.Marshal(map[string]any{
			"type": "message_update",
			"assistantMessageEvent": map[string]any{
				"type":  "thinking_delta",
				"delta": chunk + "\n",
			},
		})
		p.Feed(append(line, '\n'))
	}

	_, act, _, updated := p.DrainUpdates()
	if len(updated) != 1 {
		t.Fatalf("expected 1 updated step during truncation, got %d", len(updated))
	}
	if !strings.HasSuffix(updated[0].Content, stepTruncMarker) {
		t.Fatalf("expected truncated step content, got len=%d", len(updated[0].Content))
	}
	if strings.Contains(updated[0].Summary, "[truncated]") || strings.Contains(act, "[truncated]") {
		t.Fatalf("expected summary/activity free of truncation marker, summary=%q activity=%q", updated[0].Summary, act)
	}

	for _, d := range []string{"\nAnalyzing runner.go", "\nDone with check"} {
		line, _ := json.Marshal(map[string]any{
			"type": "message_update",
			"assistantMessageEvent": map[string]any{
				"type":  "thinking_delta",
				"delta": d,
			},
		})
		p.Feed(append(line, '\n'))
	}

	_, act, _, updated = p.DrainUpdates()
	if len(updated) != 0 {
		t.Fatalf("expected truncated step NOT to be re-dirtied on subsequent deltas, got %d updates", len(updated))
	}
	if act != "Thinking: Done with check" {
		t.Fatalf("expected live activity 'Thinking: Done with check', got %q", act)
	}

	p.Feed([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"thinking_end"}}` + "\n"))
	_, _, _, updated = p.DrainUpdates()
	if len(updated) != 1 {
		t.Fatalf("expected 1 updated step on thinking_end, got %d", len(updated))
	}
	if updated[0].Status != StepStatusDone || updated[0].Summary != "Done with check" {
		t.Fatalf("expected done step with summary 'Done with check', got %+v", updated[0])
	}
}
