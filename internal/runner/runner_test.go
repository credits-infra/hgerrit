package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestRunCommandDualWriteEnvAndBatching(t *testing.T) {
	broker := NewBroker()
	ch, unsub := broker.Subscribe("chg-1")
	defer unsub()

	logFile := LogPath(t.TempDir(), "chg-1", 1, "kimi")
	script := `
printf "NO_COLOR=%s TERM=%s AGENT=%s\n" "$NO_COLOR" "$TERM" "$HGERRIT_AGENT"
for i in 1 2 3 4 5; do
  echo "line-$i"
done
echo "err-line" >&2
`
	res, err := RunCommand(context.Background(), broker, RunSpec{
		ChangeID:    "chg-1",
		PatchsetNum: 1,
		Actor:       "kimi",
		Workdir:     t.TempDir(),
		Cmd:         []string{"sh", "-c", script},
		LogPath:     logFile,
		Timeout:     5 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunCommand failed: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("expected exit 0, got %d", res.ExitCode)
	}

	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(raw)
	for _, want := range []string{"NO_COLOR=1 TERM=dumb AGENT=1", "line-1", "line-5", "err-line"} {
		if !strings.Contains(logText, want) {
			t.Fatalf("missing %q in log file:\n%s", want, logText)
		}
	}

	// Collect published batched log events.
	var sseCombined strings.Builder
	eventCount := 0
	for {
		select {
		case ev := <-ch:
			if ev.Type == EventLog {
				eventCount++
				if chunk, ok := ev.Data.(LogChunk); ok {
					sseCombined.WriteString(chunk.Text)
				}
			}
		default:
			goto doneCollect
		}
	}
doneCollect:
	if eventCount == 0 {
		t.Fatal("expected at least 1 batched SSE log event")
	}
	if sseCombined.String() != logText {
		t.Fatalf("SSE combined text mismatch:\ngot:  %q\nwant: %q", sseCombined.String(), logText)
	}
}

func TestRunCommandNonZeroAndTimeoutAndTail(t *testing.T) {
	broker := NewBroker()
	dir := t.TempDir()

	// Non-zero exit
	failLog := filepath.Join(dir, "fail.log")
	res, err := RunCommand(context.Background(), broker, RunSpec{
		ChangeID:    "chg-2",
		PatchsetNum: 1,
		Actor:       "verified",
		Workdir:     dir,
		Cmd:         []string{"sh", "-c", "echo a; echo b; echo c; exit 7"},
		LogPath:     failLog,
		Timeout:     5 * time.Second,
	})
	if err == nil || res.ExitCode != 7 {
		t.Fatalf("expected exit code 7 error, got res=%+v err=%v", res, err)
	}

	tail, err := ReadLogTail(failLog, 2)
	if err != nil {
		t.Fatal(err)
	}
	if tail != "b\nc" {
		t.Fatalf("expected tail \"b\\nc\", got %q", tail)
	}

	// Timeout
	timeoutLog := filepath.Join(dir, "timeout.log")
	res, err = RunCommand(context.Background(), broker, RunSpec{
		ChangeID:    "chg-2",
		PatchsetNum: 1,
		Actor:       "slow",
		Workdir:     dir,
		Cmd:         []string{"sh", "-c", "sleep 2"},
		LogPath:     timeoutLog,
		Timeout:     100 * time.Millisecond,
	})
	if err == nil || !res.TimedOut {
		t.Fatalf("expected timeout error, got res=%+v err=%v", res, err)
	}
}

func TestRunCommandIdleTimeoutResetsOnOutput(t *testing.T) {
	broker := NewBroker()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "idle-reset.log")

	script := `
i=0
while [ "$i" -lt 8 ]; do
  echo "tick-$i"
  sleep 0.04
  i=$((i + 1))
done
`
	res, err := RunCommand(context.Background(), broker, RunSpec{
		ChangeID:    "chg-idle",
		PatchsetNum: 1,
		Actor:       "streamer",
		Workdir:     dir,
		Cmd:         []string{"sh", "-c", script},
		LogPath:     logPath,
		Timeout:     150 * time.Millisecond,
		MaxTimeout:  2 * time.Second,
	})
	if err != nil {
		t.Fatalf("expected streaming command not to time out on active output, got res=%+v err=%v", res, err)
	}
	if res.TimedOut || res.ExitCode != 0 {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestRunCommandMaxTimeoutEnforcesHardCap(t *testing.T) {
	broker := NewBroker()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "max-cap.log")

	script := `
while true; do
  echo "keepalive"
  sleep 0.04
done
`
	start := time.Now()
	res, err := RunCommand(context.Background(), broker, RunSpec{
		ChangeID:    "chg-max",
		PatchsetNum: 1,
		Actor:       "chatty",
		Workdir:     dir,
		Cmd:         []string{"sh", "-c", script},
		LogPath:     logPath,
		Timeout:     200 * time.Millisecond,
		MaxTimeout:  250 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err == nil || !res.TimedOut {
		t.Fatalf("expected MaxTimeout error, got res=%+v err=%v", res, err)
	}
	if !strings.Contains(err.Error(), "max duration") {
		t.Fatalf("expected max duration error message, got %v", err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("expected MaxTimeout to kill process promptly, took %s", elapsed)
	}
}

func TestRunCommandStreamsParsedJSONLEvents(t *testing.T) {
	broker := NewBroker()
	ch, unsub := broker.Subscribe("chg-jsonl")
	defer unsub()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "pi.log")
	script := `
printf '%s\n' '{"type":"agent_start"}'
printf '%s\n' '{"type":"tool_execution_start","toolCallId":"t1","toolName":"read","args":{"path":"go.mod"}}'
printf '%s\n' '{"type":"tool_execution_end","toolCallId":"t1","toolName":"read","isError":false,"durationMs":15,"result":"ok"}'
printf '%s\n' '{"type":"agent_end"}'
`
	res, err := RunCommand(context.Background(), broker, RunSpec{
		ChangeID:    "chg-jsonl",
		PatchsetNum: 1,
		Actor:       "pi",
		Workdir:     dir,
		Cmd:         []string{"sh", "-c", script},
		LogPath:     logPath,
		Timeout:     5 * time.Second,
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("RunCommand failed: res=%+v err=%v", res, err)
	}

	var combinedText strings.Builder
	var lastFormat, lastActivity string
	var totalSteps int
	stepsByID := make(map[string]StreamStep)
	for {
		select {
		case ev := <-ch:
			if ev.Type != EventLog {
				continue
			}
			chunk, ok := ev.Data.(LogChunk)
			if !ok {
				continue
			}
			combinedText.WriteString(chunk.Text)
			if chunk.Format != "" {
				lastFormat = chunk.Format
			}
			if chunk.CurrentActivity != "" {
				lastActivity = chunk.CurrentActivity
			}
			if chunk.StepCount > 0 {
				totalSteps = chunk.StepCount
			}
			for _, st := range chunk.UpdatedSteps {
				stepsByID[st.ID] = st
			}
		default:
			goto done
		}
	}
done:
	rawBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if combinedText.String() != string(rawBytes) {
		t.Fatalf("raw log text mismatch:\ngot:  %q\nwant: %q", combinedText.String(), string(rawBytes))
	}
	if lastFormat != LogFormatJSONL || lastActivity != "Completed" || totalSteps != 1 {
		t.Fatalf("unexpected streamed metadata: format=%q activity=%q steps=%d", lastFormat, lastActivity, totalSteps)
	}
	st, ok := stepsByID["tool:t1"]
	if !ok || st.Title != "Tool: read go.mod" || st.Status != StepStatusDone || st.DurationMs != 15 {
		t.Fatalf("unexpected tool step: %+v", st)
	}
}

func TestRunCommandFlushesMetadataOnlyFinalUpdate(t *testing.T) {
	broker := NewBroker()
	ch, unsub := broker.Subscribe("chg-meta-flush")
	defer unsub()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "pi-trailing.log")
	script := `
printf '%s\n' '{"type":"agent_start"}'
printf '%s' '{"type":"agent_end"}'
sleep 0.25
`
	res, err := RunCommand(context.Background(), broker, RunSpec{
		ChangeID:    "chg-meta-flush",
		PatchsetNum: 1,
		Actor:       "pi",
		Workdir:     dir,
		Cmd:         []string{"sh", "-c", script},
		LogPath:     logPath,
		Timeout:     5 * time.Second,
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("RunCommand failed: res=%+v err=%v", res, err)
	}

	var activities []string
	for {
		select {
		case ev := <-ch:
			if ev.Type != EventLog {
				continue
			}
			chunk, ok := ev.Data.(LogChunk)
			if !ok {
				continue
			}
			if chunk.CurrentActivity != "" {
				activities = append(activities, chunk.CurrentActivity)
			}
		default:
			goto done
		}
	}
done:
	if len(activities) == 0 || activities[len(activities)-1] != "Completed" {
		t.Fatalf("expected final streamed activity 'Completed', got %v", activities)
	}
}

func TestRunCommandLogChunkOffsetsAreMonotonicAndMatchFileSize(t *testing.T) {
	broker := NewBroker()
	ch, unsub := broker.Subscribe("chg-offsets")
	defer unsub()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "utf8.log")
	script := `
printf '%s\n' '{"type":"agent_start"}'
printf '%s\n' '{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"中文日志第一段"}}'
sleep 0.15
printf '%s\n' '{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"第二段内容"}}'
printf '%s' '{"type":"agent_end"}'
sleep 0.15
`
	res, err := RunCommand(context.Background(), broker, RunSpec{
		ChangeID:    "chg-offsets",
		PatchsetNum: 1,
		Actor:       "pi",
		Workdir:     dir,
		Cmd:         []string{"sh", "-c", script},
		LogPath:     logPath,
		Timeout:     5 * time.Second,
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("RunCommand failed: res=%+v err=%v", res, err)
	}

	var prevSize int64
	var chunks int
	for {
		select {
		case ev := <-ch:
			if ev.Type != EventLog {
				continue
			}
			chunk, ok := ev.Data.(LogChunk)
			if !ok {
				continue
			}
			chunks++
			if chunk.Offset != prevSize {
				t.Fatalf("chunk %d offset mismatch: got %d want %d", chunks, chunk.Offset, prevSize)
			}
			wantSize := chunk.Offset + int64(len(chunk.Text))
			if chunk.Size != wantSize {
				t.Fatalf("chunk %d size mismatch: got %d want %d", chunks, chunk.Size, wantSize)
			}
			prevSize = chunk.Size
		default:
			goto done
		}
	}
done:
	rawBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if chunks == 0 || prevSize != int64(len(rawBytes)) {
		t.Fatalf("expected chunks=%d final size=%d to equal file size=%d", chunks, prevSize, len(rawBytes))
	}
}

func TestSanitizeUTF8AndLogChunkOffsetsWithInvalidAndSplitUTF8(t *testing.T) {
	if got := SanitizeUTF8([]byte("ok 中文 🚀")); got != "ok 中文 🚀" {
		t.Fatalf("valid UTF-8 altered: %q", got)
	}
	invalid := []byte{0xff, 0xfe, 'a', 0x80, 'b'}
	wantSanitized := "\uFFFD\uFFFDa\uFFFDb"
	if got := SanitizeUTF8(invalid); got != wantSanitized {
		t.Fatalf("SanitizeUTF8 mismatch: got %q want %q", got, wantSanitized)
	}
	encoded, err := json.Marshal(string(invalid))
	if err != nil {
		t.Fatal(err)
	}
	var roundTripped string
	if err := json.Unmarshal(encoded, &roundTripped); err != nil {
		t.Fatal(err)
	}
	if roundTripped != wantSanitized {
		t.Fatalf("SanitizeUTF8 differs from encoding/json coercion: got %q json=%q", wantSanitized, roundTripped)
	}

	broker := NewBroker()
	ch, unsub := broker.Subscribe("chg-utf8-split")
	defer unsub()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "invalid-and-split.log")
	script := `
printf '\377\376hello\n'
printf '\344\270'
sleep 0.15
printf '\255\n'
`
	res, err := RunCommand(context.Background(), broker, RunSpec{
		ChangeID:    "chg-utf8-split",
		PatchsetNum: 1,
		Actor:       "pi",
		Workdir:     dir,
		Cmd:         []string{"sh", "-c", script},
		LogPath:     logPath,
		Timeout:     5 * time.Second,
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("RunCommand failed: res=%+v err=%v", res, err)
	}

	var prevSize int64
	var combined strings.Builder
	chunks := 0
	for {
		select {
		case ev := <-ch:
			if ev.Type != EventLog {
				continue
			}
			chunk, ok := ev.Data.(LogChunk)
			if !ok {
				continue
			}
			rawJSON, err := json.Marshal(chunk)
			if err != nil {
				t.Fatal(err)
			}
			var decoded LogChunk
			if err := json.Unmarshal(rawJSON, &decoded); err != nil {
				t.Fatal(err)
			}
			chunks++
			if !utf8.ValidString(decoded.Text) {
				t.Fatalf("chunk %d text is not valid UTF-8: %q", chunks, decoded.Text)
			}
			if decoded.Offset != prevSize {
				t.Fatalf("chunk %d offset mismatch: got %d want %d", chunks, decoded.Offset, prevSize)
			}
			if decoded.Size != decoded.Offset+int64(len(decoded.Text)) {
				t.Fatalf("chunk %d size mismatch: got %d want %d", chunks, decoded.Size, decoded.Offset+int64(len(decoded.Text)))
			}
			prevSize = decoded.Size
			combined.WriteString(decoded.Text)
		default:
			goto done
		}
	}
done:
	fileBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	wantFull := SanitizeUTF8(fileBytes)
	if chunks == 0 || combined.String() != wantFull || prevSize != int64(len(wantFull)) {
		t.Fatalf("unexpected sanitized stream: chunks=%d size=%d wantSize=%d got=%q want=%q", chunks, prevSize, len(wantFull), combined.String(), wantFull)
	}
}

func TestTrailingIncompleteUTF8PrefixRules(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want int
	}{
		{name: "lone_0xE0", in: []byte{0xE0}, want: 1},
		{name: "overlong_0xE0_0x80", in: []byte{0xE0, 0x80}, want: 0},
		{name: "lone_0xF0", in: []byte{0xF0}, want: 1},
		{name: "overlong_0xF0_0x80", in: []byte{0xF0, 0x80}, want: 0},
		{name: "surrogate_0xED_0xA0", in: []byte{0xED, 0xA0}, want: 0},
		{name: "above_max_0xF4_0x90", in: []byte{0xF4, 0x90}, want: 0},
		{name: "prefix_3byte_2", in: []byte{0xE4, 0xB8}, want: 2},
		{name: "prefix_4byte_3", in: []byte{0xF0, 0x9F, 0x98}, want: 3},
		{name: "complete_cjk", in: []byte("中"), want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := trailingIncompleteUTF8(tc.in); got != tc.want {
				t.Fatalf("trailingIncompleteUTF8(%x) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestRunCommandSplitLoneF0AndTruncatedPrefixOrdering(t *testing.T) {
	cases := []struct {
		name   string
		script string
		want   string
	}{
		{
			name:   "split_lone_0xF0_to_U+10000",
			script: "printf '\\360'\nsleep 0.15\nprintf '\\220\\200\\200\\n'\n",
			want:   "\U00010000\n",
		},
		{
			name:   "truncated_0xE4_0xB8_followed_by_ascii",
			script: "printf 'head\\n\\344\\270'\nsleep 0.15\nprintf 'next\\n'\n",
			want:   "head\n\uFFFD\uFFFDnext\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			broker := NewBroker()
			ch, unsub := broker.Subscribe("chg-utf8-" + tc.name)
			defer unsub()

			dir := t.TempDir()
			logPath := filepath.Join(dir, "case.log")
			res, err := RunCommand(context.Background(), broker, RunSpec{
				ChangeID:    "chg-utf8-" + tc.name,
				PatchsetNum: 1,
				Actor:       "pi",
				Workdir:     dir,
				Cmd:         []string{"sh", "-c", tc.script},
				LogPath:     logPath,
				Timeout:     5 * time.Second,
			})
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("RunCommand failed: res=%+v err=%v", res, err)
			}

			var prevSize int64
			var combined strings.Builder
			for {
				select {
				case ev := <-ch:
					if ev.Type != EventLog {
						continue
					}
					chunk, ok := ev.Data.(LogChunk)
					if !ok {
						continue
					}
					if chunk.Offset != prevSize || chunk.Size != chunk.Offset+int64(len(chunk.Text)) {
						t.Fatalf("non-contiguous chunk: prev=%d chunk=%+v", prevSize, chunk)
					}
					prevSize = chunk.Size
					combined.WriteString(chunk.Text)
				default:
					goto done
				}
			}
		done:
			fileBytes, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			wantFull := SanitizeUTF8(fileBytes)
			if combined.String() != tc.want || combined.String() != wantFull || prevSize != int64(len(wantFull)) {
				t.Fatalf("got=%q size=%d, want=%q fileSanitized=%q", combined.String(), prevSize, tc.want, wantFull)
			}
		})
	}
}

func TestReadLogSnapshotBoundedTailAndChunkBoundaries(t *testing.T) {
	dir := t.TempDir()

	// 1. Small file <= cap returns full content without truncation.
	smallPath := filepath.Join(dir, "small.log")
	smallContent := "hello 中文\nline 2\n"
	if err := os.WriteFile(smallPath, []byte(smallContent), 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := ReadLogSnapshot(smallPath, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Truncated || snap.LogOffset != 0 || snap.Size != int64(len(smallContent)) || snap.Log != smallContent {
		t.Fatalf("unexpected small snapshot: %+v", snap)
	}
	if snap.Parsed.Format != LogFormatPlain || snap.Parsed.CurrentActivity != "line 2" {
		t.Fatalf("unexpected parsed metadata: %+v", snap.Parsed)
	}

	// 2. Large file with multi-byte UTF-8 rune split across 64 KiB read boundary + invalid byte.
	largePath := filepath.Join(dir, "large.log")
	var rawBuf []byte
	rawBuf = append(rawBuf, make([]byte, logReadChunkBytes-2)...)
	for i := range rawBuf {
		rawBuf[i] = 'a'
	}
	rawBuf[10] = 0xff // invalid byte early in file (expands to 3-byte U+FFFD in sanitized size)
	rawBuf = append(rawBuf, []byte("中")...)
	rawBuf = append(rawBuf, []byte("\n")...)
	tailMarker := "final-中文-activity\n"
	rawBuf = append(rawBuf, []byte(strings.Repeat("b", 1024)+"\n")...)
	rawBuf = append(rawBuf, []byte(tailMarker)...)
	if err := os.WriteFile(largePath, rawBuf, 0o644); err != nil {
		t.Fatal(err)
	}

	wantFull := SanitizeUTF8(rawBuf)
	maxTail := 200
	lSnap, err := ReadLogSnapshot(largePath, maxTail)
	if err != nil {
		t.Fatal(err)
	}
	if !lSnap.Truncated || lSnap.LogOffset <= 0 {
		t.Fatalf("expected truncated snapshot with positive offset, got offset=%d truncated=%v", lSnap.LogOffset, lSnap.Truncated)
	}
	if lSnap.Size != int64(len(wantFull)) {
		t.Fatalf("size mismatch: got %d want %d", lSnap.Size, len(wantFull))
	}
	if len(lSnap.Log) > maxTail || !utf8.ValidString(lSnap.Log) {
		t.Fatalf("expected valid UTF-8 tail <= %d bytes, got len=%d valid=%v", maxTail, len(lSnap.Log), utf8.ValidString(lSnap.Log))
	}
	if lSnap.LogOffset+int64(len(lSnap.Log)) != lSnap.Size {
		t.Fatalf("offset invariant violated: offset=%d len=%d size=%d", lSnap.LogOffset, len(lSnap.Log), lSnap.Size)
	}
	if !strings.HasSuffix(lSnap.Log, tailMarker) || wantFull[lSnap.LogOffset:] != lSnap.Log {
		t.Fatalf("tail content mismatch at offset %d", lSnap.LogOffset)
	}
	if lSnap.Parsed.CurrentActivity != "final-中文-activity" {
		t.Fatalf("expected CurrentActivity='final-中文-activity', got %q", lSnap.Parsed.CurrentActivity)
	}

	// 3. Tail cap smaller than a single trailing rune returns empty valid tail at EOF offset.
	tinyPath := filepath.Join(dir, "tiny.log")
	if err := os.WriteFile(tinyPath, []byte("🚀"), 0o644); err != nil {
		t.Fatal(err)
	}
	tSnap, err := ReadLogSnapshot(tinyPath, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !tSnap.Truncated || tSnap.Log != "" || tSnap.LogOffset != 4 || tSnap.Size != 4 {
		t.Fatalf("unexpected tiny-cap snapshot: %+v", tSnap)
	}

	// 4. Non-existent file propagates error.
	if _, err := ReadLogSnapshot(filepath.Join(dir, "missing.log"), 1024); !os.IsNotExist(err) {
		t.Fatalf("expected ErrNotExist, got %v", err)
	}

	// 5. Split UTF-8 across chunk boundary with maxTailBytes <= 0 preserves full sanitized content.
	splitFull, err := ReadLogSnapshot(largePath, 0)
	if err != nil {
		t.Fatal(err)
	}
	if splitFull.Truncated || splitFull.LogOffset != 0 || splitFull.Log != wantFull || splitFull.Size != int64(len(wantFull)) {
		t.Fatalf("full snapshot across 64KiB boundary mismatched: truncated=%v offset=%d size=%d want=%d", splitFull.Truncated, splitFull.LogOffset, splitFull.Size, len(wantFull))
	}

	// 6. Truncated 3-byte UTF-8 prefix at EOF (single read) and at exact chunk boundary (pending flush on EOF).
	for _, tc := range []struct {
		name string
		size int
	}{
		{name: "short_eof_truncated", size: 16},
		{name: "chunk_boundary_pending_eof_flush", size: logReadChunkBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".log")
			buf := []byte(strings.Repeat("x", tc.size))
			buf[tc.size-2] = 0xE4
			buf[tc.size-1] = 0xB8
			if err := os.WriteFile(p, buf, 0o644); err != nil {
				t.Fatal(err)
			}
			want := SanitizeUTF8(buf)
			s, err := ReadLogSnapshot(p, 10)
			if err != nil {
				t.Fatal(err)
			}
			if !s.Truncated || s.Size != int64(len(want)) || s.LogOffset+int64(len(s.Log)) != s.Size {
				t.Fatalf("unexpected truncated EOF snapshot invariants: %+v wantSize=%d", s, len(want))
			}
			if s.Log != "xxxx\uFFFD\uFFFD" || want[s.LogOffset:] != s.Log || !utf8.ValidString(s.Log) {
				t.Fatalf("expected tail xxxx\\uFFFD\\uFFFD, got %q (offset=%d size=%d)", s.Log, s.LogOffset, s.Size)
			}
		})
	}

	// 7. Invalid UTF-8 inside unstructured JSONL line matches ParseLog(SanitizeUTF8(data)) in-memory.
	invalidJSONLPath := filepath.Join(dir, "invalid-jsonl.log")
	invalidJSONL := append([]byte(`{"type":"agent_start"}`+"\n"), 0xff, 'b', 'a', 'd', '\n')
	if err := os.WriteFile(invalidJSONLPath, invalidJSONL, 0o644); err != nil {
		t.Fatal(err)
	}
	jSnap, err := ReadLogSnapshot(invalidJSONLPath, 1024)
	if err != nil {
		t.Fatal(err)
	}
	wantParsed := ParseLog(SanitizeUTF8(invalidJSONL))
	if jSnap.Parsed.Format != wantParsed.Format || len(jSnap.Parsed.Steps) != len(wantParsed.Steps) || jSnap.Parsed.Steps[0].Content != wantParsed.Steps[0].Content {
		t.Fatalf("Parsed mismatch vs ParseLog(SanitizeUTF8): got %+v want %+v", jSnap.Parsed, wantParsed)
	}
}

func TestTrimUTF8TailStringAndBurstEmission(t *testing.T) {
	// Edge case: tiny cap smaller than a 4-byte rune returns empty valid tail.
	if got := trimUTF8TailString("🚀", 2); got != "" {
		t.Fatalf("expected empty tail for cap < rune size, got %q", got)
	}
	if got := trimUTF8TailString("🚀ok", 4); got != "ok" {
		t.Fatalf("expected UTF-8 aligned tail %q, got %q", "ok", got)
	}

	// 1. Plain burst (> maxLogChunkBytes) emits bounded UTF-8 tail event(s) with exact offset/size invariants.
	broker := NewBroker()
	ch, unsub := broker.Subscribe("chg-burst")
	defer unsub()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "burst.log")
	line := "中文日志🚀0123456789abcdef\n"
	payload := strings.Repeat(line, 10000) // ~330 KiB UTF-8 (> 256 KiB)
	srcPath := filepath.Join(dir, "src.txt")
	if err := os.WriteFile(srcPath, []byte(payload), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := RunCommand(context.Background(), broker, RunSpec{
		ChangeID:    "chg-burst",
		PatchsetNum: 1,
		Actor:       "plain-burst",
		Workdir:     dir,
		Cmd:         []string{"cat", srcPath},
		LogPath:     logPath,
		Timeout:     5 * time.Second,
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("RunCommand failed: res=%+v err=%v", res, err)
	}

	var prevSize int64
	var lastChunk LogChunk
	sawTrimmed := false
	chunks := 0
	for {
		select {
		case ev := <-ch:
			if ev.Type != EventLog {
				continue
			}
			chunk, ok := ev.Data.(LogChunk)
			if !ok {
				continue
			}
			chunks++
			if len(chunk.Text) > maxLogChunkBytes {
				t.Fatalf("chunk %d exceeded maxLogChunkBytes: %d > %d", chunks, len(chunk.Text), maxLogChunkBytes)
			}
			if !utf8.ValidString(chunk.Text) {
				t.Fatalf("chunk %d contains invalid UTF-8", chunks)
			}
			if chunk.Offset < prevSize || chunk.Offset+int64(len(chunk.Text)) != chunk.Size {
				t.Fatalf("invalid chunk bounds %d: prev=%d offset=%d size=%d len=%d", chunks, prevSize, chunk.Offset, chunk.Size, len(chunk.Text))
			}
			if chunk.Offset > prevSize {
				sawTrimmed = true
			}
			if payload[chunk.Offset:chunk.Size] != chunk.Text {
				t.Fatalf("chunk %d text mismatch for range [%d,%d)", chunks, chunk.Offset, chunk.Size)
			}
			prevSize = chunk.Size
			lastChunk = chunk
		default:
			goto done
		}
	}
done:
	if chunks == 0 || !sawTrimmed || lastChunk.Size != int64(len(payload)) {
		t.Fatalf("unexpected burst emission: chunks=%d sawTrimmed=%v lastSize=%d wantSize=%d", chunks, sawTrimmed, lastChunk.Size, len(payload))
	}
	diskBytes, err := os.ReadFile(logPath)
	if err != nil || string(diskBytes) != payload {
		t.Fatalf("disk log must remain complete: err=%v len=%d want=%d", err, len(diskBytes), len(payload))
	}

	// 2. Direct single-flush JSONL burst (> maxLogChunkBytes) delivers UpdatedSteps on the single bounded tail event.
	jBroker := NewBroker()
	jCh, jUnsub := jBroker.Subscribe("chg-jsonl-burst")
	defer jUnsub()
	bw := newBatchWriter(jBroker, "chg-jsonl-burst", 1, "pi-burst", time.Hour)
	filler := strings.Repeat("x", maxLogChunkBytes+4096)
	jsonlBurst := `{"type":"agent_start"}` + "\n" +
		`{"type":"tool_execution_start","toolCallId":"tb-1","toolName":"read","args":{"path":"a.go"}}` + "\n" +
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"` + filler + `"}}` + "\n" +
		`{"type":"agent_end"}` + "\n"
	if _, err := bw.Write([]byte(jsonlBurst)); err != nil {
		t.Fatal(err)
	}
	bw.Close()

	var events []LogChunk
	for {
		select {
		case ev := <-jCh:
			if ev.Type == EventLog {
				if c, ok := ev.Data.(LogChunk); ok {
					events = append(events, c)
				}
			}
		default:
			goto doneJSONL
		}
	}
doneJSONL:
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 EventLog for single JSONL burst flush, got %d", len(events))
	}
	ev := events[0]
	if len(ev.Text) > maxLogChunkBytes || !utf8.ValidString(ev.Text) {
		t.Fatalf("JSONL burst chunk out of bounds or invalid UTF-8: len=%d", len(ev.Text))
	}
	if ev.Offset <= 0 || ev.Offset+int64(len(ev.Text)) != ev.Size || ev.Size != int64(len(jsonlBurst)) {
		t.Fatalf("JSONL burst offset mismatch: offset=%d len=%d size=%d want=%d", ev.Offset, len(ev.Text), ev.Size, len(jsonlBurst))
	}
	if ev.Format != LogFormatJSONL || ev.CurrentActivity != "Completed" || len(ev.UpdatedSteps) < 2 {
		t.Fatalf("expected JSONL metadata and updated steps preserved on single tail event, got format=%q activity=%q steps=%d", ev.Format, ev.CurrentActivity, len(ev.UpdatedSteps))
	}
}
