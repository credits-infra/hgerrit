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
	"github.com/endcredits/hgerrit/internal/daemon"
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
	for _, needle := range []string{"/api/changes", "/api/events", "status:needs_human", "is:open", "matchesSearch", "credentials: 'same-origin'"} {
		if !strings.Contains(html, needle) {
			t.Fatalf("index.html missing expected V1.2 multi-repo UI hook %q", needle)
		}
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

func initTestRepoDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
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
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "main.go")
	runGit("commit", "-m", "init")
}

func TestDaemonServerTokenFileCookieExchangeAndMultiRepoAPI(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repo-alpha")
	repoB := filepath.Join(tmp, "repo-beta")
	initTestRepoDir(t, repoA)
	initTestRepoDir(t, repoB)

	pool := daemon.NewPool(filepath.Join(tmp, "cfg", "repos.json"), time.Minute)
	defer func() { _ = pool.Close() }()

	reA, err := pool.GetOrLoad(ctx, repoA)
	if err != nil {
		t.Fatal(err)
	}
	reB, err := pool.GetOrLoad(ctx, repoB)
	if err != nil {
		t.Fatal(err)
	}

	chA, err := reA.Engine.CreateChange(ctx, "orch", "Alpha needs human")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(repoA, "main.go"), []byte("package main\nfunc main(){ println(\"alpha\") }\n"), 0o644)
	if _, err := reA.Engine.UploadPatchset(ctx, "exec", chA.ID); err != nil {
		t.Fatal(err)
	}
	if err := reA.Engine.Store.UpdateChangeState(ctx, chA.ID, core.StateNeedsHuman, 1, 1); err != nil {
		t.Fatal(err)
	}

	chB, err := reB.Engine.CreateChange(ctx, "orch", "Beta active review")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(repoB, "main.go"), []byte("package main\nfunc main(){ println(\"beta\") }\n"), 0o644)
	if _, err := reB.Engine.UploadPatchset(ctx, "exec", chB.ID); err != nil {
		t.Fatal(err)
	}

	tokenPath := filepath.Join(tmp, "cfg", "ui.token")
	srv, err := NewDaemonServer(pool, DaemonOptions{
		ListenAddr: "127.0.0.1:0",
		TokenPath:  tokenPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if srv.Addr() != "127.0.0.1:0" {
		t.Fatalf("expected configured listenAddr before Start, got %q", srv.Addr())
	}

	baseURL, err := srv.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(baseURL, "http://127.0.0.1:") || strings.Contains(baseURL, "token=") {
		t.Fatalf("expected clean http://127.0.0.1:<port> URL from daemon Start, got %q", baseURL)
	}

	// 1. Verify ui.token file exists after Start binds with 0600 permissions and matches srv.Token().
	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatalf("stat ui.token: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected ui.token mode 0600, got %#o", info.Mode().Perm())
	}
	tokenBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(tokenBytes) != srv.Token() || len(srv.Token()) != 64 {
		t.Fatalf("token mismatch or unexpected length: file=%q srv=%q", string(tokenBytes), srv.Token())
	}

	// 2. GET /?token=<valid> sets HttpOnly hgerrit_session cookie and redirects 302 without token in Location.
	noRedirectClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := noRedirectClient.Get(baseURL + "/?repo=" + reA.RepoID + "&token=" + srv.Token())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 redirect on GET /?token=..., got %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if strings.Contains(loc, "token=") || loc != "/?repo="+reA.RepoID {
		t.Fatalf("expected Location without token query param, got %q", loc)
	}
	var sessionCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "hgerrit_session" {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil {
		t.Fatal("expected hgerrit_session cookie to be set")
	}
	if !sessionCookie.HttpOnly || sessionCookie.Value != srv.Token() || sessionCookie.Path != "/" || sessionCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected hgerrit_session cookie attributes: %+v", sessionCookie)
	}

	// 3. GET /api/changes returns multi-repo AggregatedChange list with NEEDS_HUMAN pinned first.
	resp, err = http.Get(baseURL + "/api/changes")
	if err != nil {
		t.Fatal(err)
	}
	var listPayload struct {
		Mode    string                    `json:"mode"`
		Changes []daemon.AggregatedChange `json:"changes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&listPayload); err != nil {
		resp.Body.Close()
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || listPayload.Mode != "daemon" {
		t.Fatalf("unexpected /api/changes response: status=%d mode=%q", resp.StatusCode, listPayload.Mode)
	}
	if len(listPayload.Changes) != 2 {
		t.Fatalf("expected 2 aggregated changes, got %d", len(listPayload.Changes))
	}
	if listPayload.Changes[0].RepoID != reA.RepoID || listPayload.Changes[0].ChangeID != chA.ID || listPayload.Changes[0].State != core.StateNeedsHuman {
		t.Fatalf("expected NEEDS_HUMAN change pinned first, got %+v", listPayload.Changes[0])
	}

	// 4. Repo-scoped read routes: detail, diff, log.
	resp, err = http.Get(baseURL + "/api/repos/" + reA.RepoID + "/changes/" + chA.ID)
	if err != nil {
		t.Fatal(err)
	}
	var detailPayload map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&detailPayload)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || detailPayload["repo_id"] != reA.RepoID || detailPayload["mode"] != "daemon" {
		t.Fatalf("unexpected repo change detail: status=%d payload=%+v", resp.StatusCode, detailPayload)
	}

	resp, err = http.Get(baseURL + "/api/repos/" + reA.RepoID + "/changes/" + chA.ID + "/diff?from=0&to=1")
	if err != nil {
		t.Fatal(err)
	}
	var diffPayload map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&diffPayload)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(diffPayload["diff"].(string), "alpha") {
		t.Fatalf("unexpected repo diff payload: status=%d payload=%+v", resp.StatusCode, diffPayload)
	}

	resp, err = http.Get(baseURL + "/api/repos/" + reA.RepoID + "/changes/" + chA.ID + "/logs/1/r1")
	if err != nil {
		t.Fatal(err)
	}
	var logPayload map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&logPayload)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || logPayload["exists"] != false {
		t.Fatalf("unexpected repo log payload: status=%d payload=%+v", resp.StatusCode, logPayload)
	}

	// 5. POST override returns 401 without auth, 200 with ONLY hgerrit_session cookie, and daemon stays alive.
	resp, err = http.Post(baseURL+"/api/repos/"+reA.RepoID+"/changes/"+chA.ID+"/override", "application/json", strings.NewReader(`{"score":1,"description":"missing auth"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without auth, got %d", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/repos/"+reA.RepoID+"/changes/"+chA.ID+"/override", bytes.NewBufferString(`{"score":1,"description":"cookie approved"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(sessionCookie)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var overridePayload map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&overridePayload)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || overridePayload["auto_close"] != false {
		t.Fatalf("expected 200 with cookie and auto_close=false, got status=%d payload=%+v", resp.StatusCode, overridePayload)
	}

	select {
	case <-srv.Done():
		t.Fatal("daemon server must stay alive after override")
	case <-time.After(100 * time.Millisecond):
	}

	// 6. POST reviewer-skip also requires auth and accepts cookie.
	resp, err = http.Post(baseURL+"/api/repos/"+reB.RepoID+"/changes/"+chB.ID+"/reviewer-skip", "application/json", strings.NewReader(`{"actor":"r1"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on reviewer-skip without auth, got %d", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodPost, baseURL+"/api/repos/"+reB.RepoID+"/changes/"+chB.ID+"/reviewer-skip", bytes.NewBufferString(`{"actor":"r1"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(sessionCookie)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on reviewer-skip with cookie, got %d", resp.StatusCode)
	}

	// 7. GET /api/events streams GlobalEvent with repo_id and change_id.
	sseResp, err := http.Get(baseURL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()

	go func() {
		time.Sleep(50 * time.Millisecond)
		reB.Engine.Broker.Publish(runner.Event{
			ChangeID: chB.ID,
			Type:     runner.EventState,
			Data:     map[string]string{"state": core.StateNeedsHuman},
		})
	}()

	scanner := bufio.NewScanner(sseResp.Body)
	var eventName, dataLine string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event: ") {
			eventName = strings.TrimPrefix(line, "event: ")
		}
		if strings.HasPrefix(line, "data: ") {
			dataLine = strings.TrimPrefix(line, "data: ")
			if strings.Contains(dataLine, chB.ID) {
				break
			}
		}
	}
	if eventName != runner.EventState || dataLine == "" {
		t.Fatalf("expected GlobalEvent SSE frame for state event, got event=%q data=%q", eventName, dataLine)
	}
	var gotEvent daemon.GlobalEvent
	if err := json.Unmarshal([]byte(dataLine), &gotEvent); err != nil {
		t.Fatalf("unmarshal GlobalEvent SSE payload: %v", err)
	}
	if gotEvent.RepoID != reB.RepoID || gotEvent.Event.ChangeID != chB.ID {
		t.Fatalf("unexpected GlobalEvent fields: %+v", gotEvent)
	}
}

func TestDaemonServerFailedBindPreservesExistingToken(t *testing.T) {
	pool := daemon.NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

	tokenPath := filepath.Join(t.TempDir(), "ui.token")
	srv1, err := NewDaemonServer(pool, DaemonOptions{
		ListenAddr: "127.0.0.1:0",
		TokenPath:  tokenPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := srv1.Start(ctx); err != nil {
		t.Fatal(err)
	}
	origToken, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}

	// Second daemon trying to bind the already-bound address must fail WITHOUT overwriting ui.token.
	srv2, err := NewDaemonServer(pool, DaemonOptions{
		ListenAddr: srv1.Addr(),
		TokenPath:  tokenPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv2.Start(ctx); err == nil {
		t.Fatal("expected duplicate listen on bound port to fail")
	}
	afterToken, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterToken) != string(origToken) {
		t.Fatalf("failed bind overwrote existing ui.token: before=%q after=%q", origToken, afterToken)
	}
}

func TestDaemonServerRejectsNonLoopbackListenAddr(t *testing.T) {
	pool := daemon.NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

	tokenPath := filepath.Join(t.TempDir(), "ui.token")
	for _, bad := range []string{"0.0.0.0:18080", "192.168.1.10:18080", "example.com:18080"} {
		if _, err := NewDaemonServer(pool, DaemonOptions{ListenAddr: bad, TokenPath: tokenPath}); err == nil {
			t.Fatalf("expected non-loopback listen addr %q to be rejected", bad)
		}
	}
	for _, okAddr := range []string{"127.0.0.1:0", "[::1]:0", "localhost:0"} {
		if _, err := NewDaemonServer(pool, DaemonOptions{ListenAddr: okAddr, TokenPath: tokenPath}); err != nil {
			t.Fatalf("expected loopback listen addr %q to succeed, got %v", okAddr, err)
		}
	}
}

func TestDaemonServerOnDemandDiffMCPMountAndAssetChecks(t *testing.T) {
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
	_ = os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\nfunc A() int { return 1 }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "b.go"), []byte("package a\nfunc B() int { return 2 }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, ".hgerrit.yaml"), []byte("quorum: 1\nverified:\n  - \"echo ok\"\nreviewers:\n  - actor: r1\n    driver: subagent\n"), 0o644)
	runGit("add", "a.go", "b.go", ".hgerrit.yaml")
	runGit("commit", "-m", "init")

	pool := daemon.NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	re, err := pool.GetOrLoad(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := re.Engine.CreateChange(ctx, "orch", "On-Demand Diff")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\nfunc A() int { return 10 }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "b.go"), []byte("package a\nfunc B() int { return 20 }\n"), 0o644)
	if _, err := re.Engine.UploadPatchset(ctx, "exec", ch.ID); err != nil {
		t.Fatal(err)
	}

	srv, err := NewDaemonServer(pool, DaemonOptions{
		ListenAddr: "127.0.0.1:0",
		TokenPath:  filepath.Join(t.TempDir(), "ui.token"),
	})
	if err != nil {
		t.Fatal(err)
	}
	baseURL, err := srv.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// 1. stats_only=1 returns stats without full diff payload.
	statsResp, err := http.Get(baseURL + "/api/repos/" + re.RepoID + "/changes/" + ch.ID + "/diff?from=0&to=1&stats_only=1")
	if err != nil {
		t.Fatal(err)
	}
	statsBody, _ := io.ReadAll(statsResp.Body)
	statsResp.Body.Close()
	if statsResp.StatusCode != http.StatusOK || !strings.Contains(string(statsBody), `"diff":""`) || !strings.Contains(string(statsBody), `"a.go"`) {
		t.Fatalf("unexpected stats_only response: %d %s", statsResp.StatusCode, string(statsBody))
	}

	// 2. file=a.go returns only a.go diff.
	fileResp, err := http.Get(baseURL + "/api/repos/" + re.RepoID + "/changes/" + ch.ID + "/diff?from=0&to=1&file=a.go")
	if err != nil {
		t.Fatal(err)
	}
	fileBody, _ := io.ReadAll(fileResp.Body)
	fileResp.Body.Close()
	if fileResp.StatusCode != http.StatusOK || !strings.Contains(string(fileBody), "return 10") || strings.Contains(string(fileBody), "return 20") {
		t.Fatalf("unexpected single-file diff response: %d %s", fileResp.StatusCode, string(fileBody))
	}

	// 3. Daemon HTTP mounts /mcp/{role}/{actor}.
	mcpResp, err := http.Post(baseURL+"/mcp/reviewer/pi", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	mcpBody, _ := io.ReadAll(mcpResp.Body)
	mcpResp.Body.Close()
	if mcpResp.StatusCode != http.StatusOK || !strings.Contains(string(mcpBody), `"vote"`) || !strings.Contains(string(mcpBody), `"cwd"`) {
		t.Fatalf("unexpected /mcp/reviewer/pi response: %d %s", mcpResp.StatusCode, string(mcpBody))
	}

	// 4. Embedded UI checks: hides subagent runs, uses stats_only + per-file diff, responsive CSS.
	rootResp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatal(err)
	}
	htmlBytes, _ := io.ReadAll(rootResp.Body)
	rootResp.Body.Close()
	html := string(htmlBytes)
	for _, want := range []string{`r.driver !== 'subagent'`, `stats_only=1`, `toggle-file-diff-btn`, `overflow-x: auto`, `min-width: 0`} {
		if !strings.Contains(html, want) {
			t.Fatalf("embedded index.html missing expected UI behavior %q", want)
		}
	}
}
