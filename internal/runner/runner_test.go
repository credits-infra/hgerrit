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
