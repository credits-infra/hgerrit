package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
