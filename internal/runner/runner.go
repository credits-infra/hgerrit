package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const defaultBatchWindow = 100 * time.Millisecond

// RunSpec describes a subprocess invocation captured to disk and SSE.
type RunSpec struct {
	ChangeID    string
	PatchsetNum int
	Actor       string
	Workdir     string
	Cmd         []string
	LogPath     string
	Timeout     time.Duration
}

// RunResult summarizes a completed subprocess execution.
type RunResult struct {
	ExitCode int           `json:"exit_code"`
	Duration time.Duration `json:"duration"`
	LogPath  string        `json:"log_path"`
	TimedOut bool          `json:"timed_out"`
}

// LogChunk is emitted inside EventLog payloads.
type LogChunk struct {
	Text string `json:"text"`
}

// RunCommand executes spec.Cmd with NO_COLOR=1, TERM=dumb, and HGERRIT_AGENT=1,
// writing merged stdout+stderr to spec.LogPath and publishing 100ms-batched log events.
func RunCommand(ctx context.Context, broker *Broker, spec RunSpec) (RunResult, error) {
	if len(spec.Cmd) == 0 {
		return RunResult{}, errors.New("empty command")
	}
	if spec.LogPath == "" {
		return RunResult{}, errors.New("log path must not be empty")
	}
	if err := os.MkdirAll(filepath.Dir(spec.LogPath), 0o755); err != nil {
		return RunResult{}, fmt.Errorf("create log dir: %w", err)
	}

	logFile, err := os.OpenFile(spec.LogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return RunResult{}, fmt.Errorf("open log file %s: %w", spec.LogPath, err)
	}
	defer logFile.Close()

	runCtx := ctx
	var cancel context.CancelFunc
	if spec.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, spec.Timeout)
		defer cancel()
	}

	cmd := exec.CommandContext(runCtx, spec.Cmd[0], spec.Cmd[1:]...)
	if spec.Workdir != "" {
		cmd.Dir = spec.Workdir
	}
	cmd.Env = append(os.Environ(),
		"NO_COLOR=1",
		"TERM=dumb",
		"HGERRIT_AGENT=1",
	)

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	bw := newBatchWriter(broker, spec.ChangeID, spec.PatchsetNum, spec.Actor, defaultBatchWindow)
	mw := io.MultiWriter(logFile, bw)

	copyDone := make(chan error, 1)
	go func() {
		_, cpErr := io.Copy(mw, pr)
		copyDone <- cpErr
	}()

	start := time.Now()
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		<-copyDone
		bw.Close()
		return RunResult{ExitCode: -1, LogPath: spec.LogPath}, fmt.Errorf("start command %q: %w", spec.Cmd[0], err)
	}

	waitErr := cmd.Wait()
	_ = pw.Close()
	<-copyDone
	bw.Close()

	dur := time.Since(start)
	res := RunResult{
		ExitCode: 0,
		Duration: dur,
		LogPath:  spec.LogPath,
		TimedOut: errors.Is(runCtx.Err(), context.DeadlineExceeded),
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
		if res.TimedOut {
			return res, fmt.Errorf("command timed out after %s: %w", spec.Timeout, waitErr)
		}
		return res, waitErr
	}
	return res, nil
}

// LogPath returns the canonical log file path under <gitCommonDir>/hgerrit/logs.
func LogPath(gitCommonDir, changeID string, psNum int, actor string) string {
	return filepath.Join(gitCommonDir, "hgerrit", "logs", changeID, fmt.Sprintf("ps%d", psNum), actor+".log")
}

// ReadLogTail reads up to the last maxLines lines from a log file.
func ReadLogTail(path string, maxLines int) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	text := strings.TrimRight(string(data), "\n")
	if text == "" || maxLines <= 0 {
		return text, nil
	}
	lines := strings.Split(text, "\n")
	if len(lines) <= maxLines {
		return text, nil
	}
	return strings.Join(lines[len(lines)-maxLines:], "\n"), nil
}

type batchWriter struct {
	broker   *Broker
	changeID string
	psNum    int
	actor    string
	window   time.Duration

	mu     sync.Mutex
	buf    bytes.Buffer
	closed bool
	stopCh chan struct{}
	doneCh chan struct{}
}

func newBatchWriter(broker *Broker, changeID string, psNum int, actor string, window time.Duration) *batchWriter {
	bw := &batchWriter{
		broker:   broker,
		changeID: changeID,
		psNum:    psNum,
		actor:    actor,
		window:   window,
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
	go bw.loop()
	return bw
}

func (bw *batchWriter) Write(p []byte) (int, error) {
	bw.mu.Lock()
	defer bw.mu.Unlock()
	if bw.closed {
		return len(p), nil
	}
	return bw.buf.Write(p)
}

func (bw *batchWriter) loop() {
	defer close(bw.doneCh)
	ticker := time.NewTicker(bw.window)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			bw.flush()
		case <-bw.stopCh:
			bw.flush()
			return
		}
	}
}

func (bw *batchWriter) flush() {
	bw.mu.Lock()
	if bw.buf.Len() == 0 {
		bw.mu.Unlock()
		return
	}
	chunk := bw.buf.String()
	bw.buf.Reset()
	bw.mu.Unlock()

	bw.broker.Publish(Event{
		ChangeID: bw.changeID,
		Type:     EventLog,
		Actor:    bw.actor,
		Patchset: bw.psNum,
		Data:     LogChunk{Text: chunk},
	})
}

func (bw *batchWriter) Close() {
	bw.mu.Lock()
	if bw.closed {
		bw.mu.Unlock()
		return
	}
	bw.closed = true
	close(bw.stopCh)
	bw.mu.Unlock()
	<-bw.doneCh
}
