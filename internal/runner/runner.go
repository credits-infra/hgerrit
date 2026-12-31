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
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	defaultBatchWindow = 100 * time.Millisecond
	// Keep aligned with /logs/ and UI raw-tail caps (256 KiB) so ordinary
	// throughput stays contiguous while multi-MiB bursts stay bounded.
	maxLogChunkBytes = 256 * 1024
)

// RunSpec describes a subprocess invocation captured to disk and SSE.
type RunSpec struct {
	ChangeID    string
	PatchsetNum int
	Actor       string
	Workdir     string
	Cmd         []string
	LogPath     string
	Timeout     time.Duration
	MaxTimeout  time.Duration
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
	Text            string       `json:"text"`
	Offset          int64        `json:"offset"`
	Size            int64        `json:"size"`
	Format          string       `json:"format,omitempty"`
	CurrentActivity string       `json:"current_activity,omitempty"`
	StepCount       int          `json:"step_count,omitempty"`
	UpdatedSteps    []StreamStep `json:"updated_steps,omitempty"`
}

type notifyWriter struct {
	w       io.Writer
	onWrite func()
}

func (n notifyWriter) Write(p []byte) (int, error) {
	written, err := n.w.Write(p)
	if written > 0 && n.onWrite != nil {
		n.onWrite()
	}
	return written, err
}

// RunCommand executes spec.Cmd with NO_COLOR=1, TERM=dumb, and HGERRIT_AGENT=1,
// writing merged stdout+stderr to spec.LogPath and publishing 100ms-batched log events.
// spec.Timeout acts as an inactivity (idle) timeout reset whenever output is produced,
// while spec.MaxTimeout caps total execution duration.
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

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	var timedOut atomic.Bool
	var timeoutReason atomic.Int32 // 1 = idle, 2 = max
	activityCh := make(chan struct{}, 1)
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})

	if spec.Timeout > 0 || spec.MaxTimeout > 0 {
		go func() {
			defer close(watchDone)
			var idleTimer *time.Timer
			var idleC <-chan time.Time
			if spec.Timeout > 0 {
				idleTimer = time.NewTimer(spec.Timeout)
				defer idleTimer.Stop()
				idleC = idleTimer.C
			}
			var maxTimer *time.Timer
			var maxC <-chan time.Time
			if spec.MaxTimeout > 0 {
				maxTimer = time.NewTimer(spec.MaxTimeout)
				defer maxTimer.Stop()
				maxC = maxTimer.C
			}
			for {
				select {
				case <-stopWatch:
					return
				case <-runCtx.Done():
					return
				case <-activityCh:
					if idleTimer != nil {
						if !idleTimer.Stop() {
							select {
							case <-idleTimer.C:
							default:
							}
						}
						idleTimer.Reset(spec.Timeout)
					}
				case <-idleC:
					select {
					case <-activityCh:
						idleTimer.Reset(spec.Timeout)
						continue
					default:
					}
					timeoutReason.Store(1)
					timedOut.Store(true)
					cancelRun()
					return
				case <-maxC:
					timeoutReason.Store(2)
					timedOut.Store(true)
					cancelRun()
					return
				}
			}
		}()
	} else {
		close(watchDone)
	}

	cmd := exec.CommandContext(runCtx, spec.Cmd[0], spec.Cmd[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
	cmd.WaitDelay = 2 * time.Second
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
	mw := notifyWriter{
		w: io.MultiWriter(logFile, bw),
		onWrite: func() {
			select {
			case activityCh <- struct{}{}:
			default:
			}
		},
	}

	copyDone := make(chan error, 1)
	go func() {
		_, cpErr := io.Copy(mw, pr)
		copyDone <- cpErr
	}()

	start := time.Now()
	if err := cmd.Start(); err != nil {
		close(stopWatch)
		<-watchDone
		_ = pw.Close()
		<-copyDone
		bw.Close()
		return RunResult{ExitCode: -1, LogPath: spec.LogPath}, fmt.Errorf("start command %q: %w", spec.Cmd[0], err)
	}

	waitErr := cmd.Wait()
	close(stopWatch)
	<-watchDone
	_ = pw.Close()
	<-copyDone
	bw.Close()

	dur := time.Since(start)
	res := RunResult{
		ExitCode: 0,
		Duration: dur,
		LogPath:  spec.LogPath,
		TimedOut: timedOut.Load(),
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
		if res.TimedOut {
			if timeoutReason.Load() == 2 {
				return res, fmt.Errorf("command timed out (max duration %s exceeded): %w", spec.MaxTimeout, waitErr)
			}
			return res, fmt.Errorf("command timed out (idle after %s without output): %w", spec.Timeout, waitErr)
		}
		return res, waitErr
	}
	return res, nil
}

// LogPath returns the canonical log file path under <gitCommonDir>/hgerrit/logs.
func LogPath(gitCommonDir, changeID string, psNum int, actor string) string {
	return filepath.Join(gitCommonDir, "hgerrit", "logs", changeID, fmt.Sprintf("ps%d", psNum), actor+".log")
}

// LogSnapshot holds a bounded, sanitized UTF-8 tail of a log file alongside
// full-file sanitized byte size and parsed stream metadata.
type LogSnapshot struct {
	Log       string
	LogOffset int64
	Size      int64
	Truncated bool
	Parsed    ParsedLog
}

const logReadChunkBytes = 64 * 1024

// Keep in sync with trimUTF8TailString: both define the shared SSE/snapshot UTF-8 tail offset space.
func trimUTF8Tail(buf []byte, maxBytes int) []byte {
	if maxBytes <= 0 || len(buf) <= maxBytes {
		return buf
	}
	skip := len(buf) - maxBytes
	for skip < len(buf) && (buf[skip]&0xC0) == 0x80 {
		skip++
	}
	if skip >= len(buf) {
		return buf[:0]
	}
	n := copy(buf, buf[skip:])
	return buf[:n]
}

// ReadLogSnapshot streams path in fixed-size chunks, sanitizes UTF-8 across chunk
// boundaries, feeds sanitized UTF-8 into StreamParser (matching the /logs/ HTTP
// path), computes the full sanitized UTF-8 byte Size (matching SSE LogChunk
// offsets), and retains at most the last maxTailBytes bytes in Log on a UTF-8
// codepoint boundary. When maxTailBytes <= 0, the full sanitized log is retained.
// Callers exposing Log over HTTP alongside Size must also expose LogOffset so
// clients can align tail snapshots with SSE offsets.
func ReadLogSnapshot(path string, maxTailBytes int) (LogSnapshot, error) {
	f, err := os.Open(path)
	if err != nil {
		return LogSnapshot{}, err
	}
	defer f.Close()

	parser := NewStreamParser()
	readBuf := make([]byte, logReadChunkBytes)
	var scratch []byte
	var pending [3]byte
	pendLen := 0
	var tail []byte
	var totalSize int64

	trimThreshold := 0
	if maxTailBytes > 0 {
		// Hysteresis keeps tail compaction amortized O(n) for large maxTailBytes.
		extra := max(logReadChunkBytes, maxTailBytes)
		trimThreshold = maxTailBytes + extra
		if trimThreshold < maxTailBytes {
			trimThreshold = maxTailBytes
		}
	}

	appendSanitized := func(raw []byte) {
		if len(raw) == 0 {
			return
		}
		sanitized := SanitizeUTF8(raw)
		parser.Feed([]byte(sanitized))
		totalSize += int64(len(sanitized))
		tail = append(tail, sanitized...)
		if trimThreshold > 0 && len(tail) > trimThreshold {
			tail = trimUTF8Tail(tail, maxTailBytes)
		}
	}

	for {
		n, readErr := f.Read(readBuf)
		if n > 0 {
			var combined []byte
			if pendLen > 0 {
				scratch = append(scratch[:0], pending[:pendLen]...)
				scratch = append(scratch, readBuf[:n]...)
				combined = scratch
				pendLen = 0
			} else {
				combined = readBuf[:n]
			}
			hold := 0
			if readErr != io.EOF {
				hold = trailingIncompleteUTF8(combined)
			}
			emitLen := len(combined) - hold
			appendSanitized(combined[:emitLen])
			if hold > 0 {
				copy(pending[:hold], combined[emitLen:])
				pendLen = hold
			}
		}
		if readErr == io.EOF {
			if pendLen > 0 {
				appendSanitized(pending[:pendLen])
				pendLen = 0
			}
			break
		}
		if readErr != nil {
			return LogSnapshot{}, readErr
		}
	}

	if maxTailBytes > 0 {
		tail = trimUTF8Tail(tail, maxTailBytes)
	}
	parser.Flush()
	logOffset := totalSize - int64(len(tail))
	return LogSnapshot{
		Log:       string(tail),
		LogOffset: logOffset,
		Size:      totalSize,
		Truncated: logOffset > 0,
		Parsed:    parser.Snapshot(),
	}, nil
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
	parser   *StreamParser

	mu            sync.Mutex
	buf           bytes.Buffer
	emittedBytes  int64
	lastFormat    string
	lastActivity  string
	lastStepCount int
	closed        bool
	stopCh        chan struct{}
	doneCh        chan struct{}
}

func newBatchWriter(broker *Broker, changeID string, psNum int, actor string, window time.Duration) *batchWriter {
	bw := &batchWriter{
		broker:     broker,
		changeID:   changeID,
		psNum:      psNum,
		actor:      actor,
		window:     window,
		parser:     NewStreamParser(),
		lastFormat: LogFormatPlain,
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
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
	bw.parser.Feed(p)
	return bw.buf.Write(p)
}

// SanitizeUTF8 coerces invalid UTF-8 bytes into U+FFFD one invalid byte at a
// time, matching encoding/json string marshaling semantics.
func SanitizeUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	out.Grow(len(b))
	for i := 0; i < len(b); {
		r, size := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && size == 1 {
			out.WriteString("\uFFFD")
		} else {
			out.Write(b[i : i+size])
		}
		i += size
	}
	return out.String()
}

func isValidUTF8Prefix(p []byte) bool {
	if len(p) == 0 || len(p) > 3 {
		return false
	}
	var want int
	switch b0 := p[0]; {
	case b0 >= 0xC2 && b0 <= 0xDF:
		want = 2
	case b0 >= 0xE0 && b0 <= 0xEF:
		want = 3
	case b0 >= 0xF0 && b0 <= 0xF4:
		want = 4
	default:
		return false
	}
	if len(p) >= want {
		return false
	}
	var tmp [4]byte
	copy(tmp[:], p)
	for i := len(p); i < want; i++ {
		tmp[i] = 0x80
	}
	if len(p) == 1 && p[0] == 0xE0 {
		tmp[1] = 0xA0
	} else if len(p) == 1 && p[0] == 0xF0 {
		tmp[1] = 0x90
	}
	return utf8.Valid(tmp[:want])
}

func trailingIncompleteUTF8(b []byte) int {
	for n := 1; n <= 3 && n <= len(b); n++ {
		tail := b[len(b)-n:]
		if tail[0]&0xC0 == 0x80 {
			continue
		}
		if utf8.FullRune(tail) {
			return 0
		}
		if isValidUTF8Prefix(tail) {
			return n
		}
		return 0
	}
	return 0
}

func (bw *batchWriter) loop() {
	defer close(bw.doneCh)
	ticker := time.NewTicker(bw.window)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			bw.flush(false)
		case <-bw.stopCh:
			bw.flush(true)
			return
		}
	}
}

// Keep in sync with trimUTF8Tail: both define the shared SSE/snapshot UTF-8 tail offset space.
func trimUTF8TailString(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	skip := len(s) - maxBytes
	// Advance past UTF-8 continuation bytes so no rune is split at the leading edge.
	for skip < len(s) && (s[skip]&0xC0) == 0x80 {
		skip++
	}
	if skip >= len(s) {
		return ""
	}
	return s[skip:]
}

func (bw *batchWriter) flush(final bool) {
	bw.mu.Lock()
	raw := bw.buf.Bytes()
	hold := 0
	if !final {
		hold = trailingIncompleteUTF8(raw)
	}
	emitLen := len(raw) - hold
	chunk := SanitizeUTF8(raw[:emitLen])
	if hold > 0 {
		var tail [3]byte
		copy(tail[:hold], raw[emitLen:])
		bw.buf.Reset()
		bw.buf.Write(tail[:hold])
	} else {
		bw.buf.Reset()
	}
	format, activity, stepCount, updated := bw.parser.DrainUpdates()
	metaChanged := format != bw.lastFormat || activity != bw.lastActivity || stepCount != bw.lastStepCount
	if !metaChanged && len(chunk) == 0 && len(updated) == 0 {
		bw.mu.Unlock()
		return
	}
	bw.lastFormat = format
	bw.lastActivity = activity
	bw.lastStepCount = stepCount
	bw.emittedBytes += int64(len(chunk))
	endOffset := bw.emittedBytes
	bw.mu.Unlock()

	// Emit at most one EventLog per flush so multi-MiB bursts cannot overflow
	// drop-on-full Broker/Hub channels; clients repair gaps via bounded /logs/.
	tail := trimUTF8TailString(chunk, maxLogChunkBytes)
	chunkOffset := endOffset - int64(len(tail))
	bw.broker.Publish(Event{
		ChangeID: bw.changeID,
		Type:     EventLog,
		Actor:    bw.actor,
		Patchset: bw.psNum,
		Data: LogChunk{
			Text:            tail,
			Offset:          chunkOffset,
			Size:            endOffset,
			Format:          format,
			CurrentActivity: activity,
			StepCount:       stepCount,
			UpdatedSteps:    updated,
		},
	})
}

func (bw *batchWriter) Close() {
	bw.mu.Lock()
	if bw.closed {
		bw.mu.Unlock()
		return
	}
	bw.closed = true
	bw.parser.Flush()
	close(bw.stopCh)
	bw.mu.Unlock()
	<-bw.doneCh
}
