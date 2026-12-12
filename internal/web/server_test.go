package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/endcredits/hgerrit/internal/config"
	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/gitx"
	"github.com/endcredits/hgerrit/internal/runner"
	"github.com/endcredits/hgerrit/internal/store"
)

func setupTestWebEngine(t *testing.T) (*core.Engine, string) {
	t.Helper()
	repo := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.name", "Tester")
	runGit("config", "user.email", "tester@example.com")
	_ = os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc main(){}\n"), 0o644)
	runGit("add", "main.go")
	runGit("commit", "-m", "init")

	g, err := gitx.Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(g.GitCommonDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Quorum:    1,
		MaxRounds: 3,
		Reviewers: []config.ReviewerConfig{
			{Actor: "r1", Driver: config.DriverSubagent},
		},
	}
	eng := core.NewEngine(cfg, g, s, runner.NewBroker())
	t.Cleanup(func() { _ = eng.Close() })
	return eng, repo
}

func TestTokenAuthAndArbitrationShutdown(t *testing.T) {
	eng, repo := setupTestWebEngine(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch, err := eng.CreateChange(ctx, "orch", "Web arbitration test")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc main(){ println(1) }\n"), 0o644)
	if _, err := eng.UploadPatchset(ctx, "exec", ch.ID); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(eng, Options{ChangeID: ch.ID, Watch: false})
	if err != nil {
		t.Fatal(err)
	}
	if len(srv.Token()) != 64 {
		t.Fatalf("expected 64-hex-char 32-byte token, got %d", len(srv.Token()))
	}
	url, err := srv.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	baseURL := strings.Split(url, "/?")[0]

	// 1. Missing token -> 401
	resp, err := http.Post(baseURL+"/api/changes/"+ch.ID+"/override", "application/json", strings.NewReader(`{"score":1,"description":"no token"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}

	// 2. Wrong token -> 401
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/changes/"+ch.ID+"/reviewer-skip", strings.NewReader(`{"actor":"r1"}`))
	req.Header.Set("X-HGerrit-Token", "bad-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 with bad token, got %d", resp.StatusCode)
	}

	// 3. Read endpoints work
	resp, err = http.Get(baseURL + "/api/changes/" + ch.ID + "/diff?from=0&to=1")
	if err != nil {
		t.Fatal(err)
	}
	var diffPayload map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&diffPayload)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(diffPayload["diff"].(string), "println(1)") {
		t.Fatalf("unexpected diff response: status=%d payload=%+v", resp.StatusCode, diffPayload)
	}

	// 4. Valid token on override succeeds and triggers auto-shutdown in arbitration mode.
	req, _ = http.NewRequest(http.MethodPost, baseURL+"/api/changes/"+ch.ID+"/override", bytes.NewBufferString(`{"score":1,"description":"ship it"}`))
	req.Header.Set("X-HGerrit-Token", srv.Token())
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on valid override, got %d", resp.StatusCode)
	}

	select {
	case <-srv.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("expected arbitration server to auto-shutdown after override")
	}
}

func TestWatchModeStaysAliveAndStreamsSSE(t *testing.T) {
	eng, repo := setupTestWebEngine(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch, err := eng.CreateChange(ctx, "orch", "Watch SSE test")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc main(){ println(2) }\n"), 0o644)
	if _, err := eng.UploadPatchset(ctx, "exec", ch.ID); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(eng, Options{ChangeID: ch.ID, Watch: true})
	if err != nil {
		t.Fatal(err)
	}
	url, err := srv.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	baseURL := strings.Split(url, "/?")[0]

	// Connect SSE client.
	sseResp, err := http.Get(baseURL + "/api/changes/" + ch.ID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()

	// Publish a log event after connecting and verify SSE stream receives it.
	go func() {
		time.Sleep(50 * time.Millisecond)
		eng.Broker.Publish(runner.Event{
			ChangeID: ch.ID,
			Type:     runner.EventLog,
			Actor:    "r1",
			Patchset: 1,
			Data:     runner.LogChunk{Text: "sse-hello\n"},
		})
	}()

	scanner := bufio.NewScanner(sseResp.Body)
	sawLog := false
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, "sse-hello") {
			sawLog = true
			break
		}
	}
	if !sawLog {
		t.Fatal("did not receive SSE log event")
	}

	// Override in watch mode does NOT shut down the server.
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/changes/"+ch.ID+"/override", bytes.NewBufferString(`{"score":1,"description":"watch override"}`))
	req.Header.Set("X-HGerrit-Token", srv.Token())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	select {
	case <-srv.Done():
		t.Fatal("watch mode server should stay alive after override")
	case <-time.After(150 * time.Millisecond):
	}
}

func TestEmbeddedOfflineAssetsAndNoExternalCDN(t *testing.T) {
	eng, _ := setupTestWebEngine(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := NewServer(eng, Options{ChangeID: "chg-demo", Watch: true})
	if err != nil {
		t.Fatal(err)
	}
	url, err := srv.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	baseURL := strings.Split(url, "/?")[0]

	// Verify GET / serves offline HTML with no external http:// or https:// script/link refs.
	resp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatal(err)
	}
	htmlBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /, got %d", resp.StatusCode)
	}
	html := string(htmlBytes)
	if !strings.Contains(html, "/assets/diff2html.min.js") || !strings.Contains(html, "/assets/diff2html.min.css") {
		t.Fatal("expected offline diff2html asset references in index.html")
	}
	if strings.Contains(html, "http://") || strings.Contains(html, "https://") {
		t.Fatal("index.html must not contain external http:// or https:// URLs")
	}

	for _, asset := range []string{"/assets/diff2html.min.css", "/assets/diff2html.min.js"} {
		aResp, err := http.Get(baseURL + asset)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(aResp.Body)
		aResp.Body.Close()
		if aResp.StatusCode != http.StatusOK || len(body) == 0 {
			t.Fatalf("expected non-empty 200 for %s, got status=%d len=%d", asset, aResp.StatusCode, len(body))
		}
	}
}
