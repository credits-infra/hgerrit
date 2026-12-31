package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/daemon"
	"github.com/endcredits/hgerrit/internal/runner"
)

func TestEmbeddedOfflineAssetsAndNoExternalCDN(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pool := daemon.NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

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
	if !strings.Contains(html, "/assets/diff2html.min.js") || !strings.Contains(html, "/assets/diff2html.min.css") || !strings.Contains(html, "/assets/app.css") || !strings.Contains(html, "/assets/js/app.js") {
		t.Fatal("expected offline asset references in index.html")
	}
	assertAllowedExternalURLs(t, "index.html", html)
	jsModules := embeddedJSModulePaths(t)
	discovered := make(map[string]bool, len(jsModules))
	for _, p := range jsModules {
		discovered[p] = true
	}
	relativeImportRe := regexp.MustCompile(`(?m)(?:\bfrom\s+|\bimport\s+)['"](\.[^'"]+)['"]`)
	var allJS strings.Builder
	for _, asset := range append([]string{"/assets/app.css", "/assets/diff2html.min.css", "/assets/diff2html.min.js"}, jsModules...) {
		body, contentType := fetchAssetWithType(t, baseURL+asset)
		if asset == "/assets/app.css" || strings.HasPrefix(asset, "/assets/js/") {
			assertAllowedExternalURLs(t, asset, body)
		}
		if strings.HasPrefix(asset, "/assets/js/") {
			allJS.WriteString(body)
			allJS.WriteByte('\n')
			if !strings.Contains(contentType, "javascript") {
				t.Fatalf("expected javascript Content-Type for %s, got %q", asset, contentType)
			}
			for _, m := range relativeImportRe.FindAllStringSubmatch(body, -1) {
				target := path.Clean(path.Join(path.Dir(asset), m[1]))
				if !discovered[target] {
					t.Fatalf("%s imports missing embedded module %q (resolved %q)", asset, m[1], target)
				}
			}
		}
	}
	combinedHookText := html + "\n" + allJS.String()
	for _, needle := range []string{"/api/changes", "/api/events", "status:needs_human", "is:open", "matchesSearch", "credentials: 'same-origin'"} {
		if !strings.Contains(combinedHookText, needle) {
			t.Fatalf("embedded UI assets missing expected multi-repo UI hook %q", needle)
		}
	}
}

func embeddedJSModulePaths(t *testing.T) []string {
	t.Helper()
	var paths []string
	err := fs.WalkDir(embeddedAssets, "assets/js", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(p, ".js") {
			paths = append(paths, "/"+p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk embedded assets/js: %v", err)
	}
	if len(paths) == 0 {
		t.Fatal("expected at least one embedded JS module under assets/js")
	}
	return paths
}

func fetchAssetWithType(t *testing.T, url string) (string, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || len(body) == 0 {
		t.Fatalf("expected non-empty 200 for %s, got status=%d len=%d", url, resp.StatusCode, len(body))
	}
	return string(body), resp.Header.Get("Content-Type")
}

func fetchAssetText(t *testing.T, url string) string {
	t.Helper()
	body, _ := fetchAssetWithType(t, url)
	return body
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
	if resp.StatusCode != http.StatusOK || detailPayload["repo_id"] != reA.RepoID || detailPayload["mode"] != "daemon" || detailPayload["can_write"] != false {
		t.Fatalf("unexpected repo change detail: status=%d payload=%+v", resp.StatusCode, detailPayload)
	}
	authDetailReq, _ := http.NewRequest(http.MethodGet, baseURL+"/api/repos/"+reA.RepoID+"/changes/"+chA.ID, nil)
	authDetailReq.AddCookie(sessionCookie)
	authDetailResp, err := http.DefaultClient.Do(authDetailReq)
	if err != nil {
		t.Fatal(err)
	}
	var authDetailPayload map[string]any
	_ = json.NewDecoder(authDetailResp.Body).Decode(&authDetailPayload)
	authDetailResp.Body.Close()
	if authDetailResp.StatusCode != http.StatusOK || authDetailPayload["can_write"] != true {
		t.Fatalf("expected can_write=true with session cookie, got status=%d payload=%+v", authDetailResp.StatusCode, authDetailPayload)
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

	// 3b. /api/* rejects non-loopback Host and cross-origin/cross-port Origin, while allowing exact same-origin.
	badHostReq, _ := http.NewRequest(http.MethodGet, baseURL+"/api/changes", nil)
	badHostReq.Host = "evil.example:18080"
	badHostResp, err := http.DefaultClient.Do(badHostReq)
	if err != nil {
		t.Fatal(err)
	}
	badHostResp.Body.Close()
	if badHostResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback Host on /api/changes, got %d", badHostResp.StatusCode)
	}

	port := strings.TrimPrefix(baseURL, "http://127.0.0.1:")
	for _, badOrigin := range []string{
		"https://evil.example",
		"http://127.0.0.1:3000",
		"http://localhost:" + port,
		"https://127.0.0.1:" + port,
	} {
		badOriginReq, _ := http.NewRequest(http.MethodGet, baseURL+"/api/changes", nil)
		badOriginReq.Header.Set("Origin", badOrigin)
		badOriginResp, err := http.DefaultClient.Do(badOriginReq)
		if err != nil {
			t.Fatal(err)
		}
		badOriginResp.Body.Close()
		if badOriginResp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for cross-origin %q on /api/changes, got %d", badOrigin, badOriginResp.StatusCode)
		}
	}

	okOriginReq, _ := http.NewRequest(http.MethodGet, baseURL+"/api/changes", nil)
	okOriginReq.Header.Set("Origin", baseURL)
	okOriginResp, err := http.DefaultClient.Do(okOriginReq)
	if err != nil {
		t.Fatal(err)
	}
	okOriginResp.Body.Close()
	if okOriginResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for exact same-origin %q on /api/changes, got %d", baseURL, okOriginResp.StatusCode)
	}

	// 4. Embedded UI checks: hides subagent runs, uses stats_only + per-file diff, 2:1 grid, detail/diff seq, runStreams pruning.
	html := fetchAssetText(t, baseURL+"/")
	css := fetchAssetText(t, baseURL+"/assets/app.css")
	var allJS strings.Builder
	for _, p := range embeddedJSModulePaths(t) {
		allJS.WriteString(fetchAssetText(t, baseURL+p))
		allJS.WriteByte('\n')
	}
	combined := html + "\n" + css + "\n" + allJS.String()
	for _, want := range []string{`r.driver !== 'subagent'`, `stats_only=1`, `toggle-file-diff-btn`, `overflow-x: auto`, `min-width: 0`, `lastHeaderChangeKey`, `minmax(0, 2fr) minmax(0, 1fr)`, `votes-table`, `detailRequestSeq`, `diffRequestSeq`, `runStreams.clear()`} {
		if !strings.Contains(combined, want) {
			t.Fatalf("embedded UI assets missing expected UI behavior %q", want)
		}
	}
}

func TestServeChangeLogReturnsParsedJSONLStepsAndEmbeddedUIHasActivityBar(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	initTestRepoDir(t, repo)
	pool := daemon.NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

	ctx := context.Background()
	re, err := pool.GetOrLoad(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := re.Engine.CreateChange(ctx, "orch", "Streaming log UI test")
	if err != nil {
		t.Fatal(err)
	}

	logPath := runner.LogPath(re.GitCommonDir, ch.ID, 1, "pi-test")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	jsonlPayload := strings.Join([]string{
		`{"type":"agent_start"}`,
		`{"type":"tool_execution_start","toolCallId":"tc-1","toolName":"read","args":{"path":"internal/runner/runner.go"}}`,
		`{"type":"tool_execution_end","toolCallId":"tc-1","toolName":"read","isError":false,"durationMs":85,"result":"package runner"}`,
		`{"type":"agent_end"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(jsonlPayload), 0o644); err != nil {
		t.Fatal(err)
	}

	srv, err := NewDaemonServer(pool, DaemonOptions{
		ListenAddr: "127.0.0.1:0",
		TokenPath:  filepath.Join(t.TempDir(), "ui.token"),
	})
	if err != nil {
		t.Fatal(err)
	}
	srvCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	baseURL, err := srv.Start(srvCtx)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(baseURL + "/api/repos/" + re.RepoID + "/changes/" + ch.ID + "/logs/1/pi-test")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
	}

	var logResp struct {
		Log             string              `json:"log"`
		Size            int                 `json:"size"`
		Exists          bool                `json:"exists"`
		Format          string              `json:"format"`
		CurrentActivity string              `json:"current_activity"`
		StepCount       int                 `json:"step_count"`
		Steps           []runner.StreamStep `json:"steps"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&logResp); err != nil {
		t.Fatal(err)
	}
	if !logResp.Exists || logResp.Log != jsonlPayload || logResp.Size != len(jsonlPayload) {
		t.Fatalf("expected raw log preserved with matching byte size, got exists=%v size=%d want=%d log=%q", logResp.Exists, logResp.Size, len(jsonlPayload), logResp.Log)
	}
	if logResp.Format != runner.LogFormatJSONL || logResp.CurrentActivity != "Completed" || logResp.StepCount != 1 || len(logResp.Steps) != 1 {
		t.Fatalf("unexpected parsed log response: %+v", logResp)
	}
	if logResp.Steps[0].Title != "Tool: read internal/runner/runner.go" || logResp.Steps[0].DurationMs != 85 {
		t.Fatalf("unexpected parsed step: %+v", logResp.Steps[0])
	}

	html := fetchAssetText(t, baseURL+"/")
	css := fetchAssetText(t, baseURL+"/assets/app.css")
	smJS := fetchAssetText(t, baseURL+"/assets/js/stream-state.js")
	runsJS := fetchAssetText(t, baseURL+"/assets/js/runs.js")
	combined := html + "\n" + smJS + "\n" + runsJS
	for _, want := range []string{"Current running:", "run-toggle-btn", "run-activity-bar", "step-item", "updated_steps", "snapshotIsFresher", "rawStartBytes", "sliceUtf8Tail"} {
		if !strings.Contains(combined, want) {
			t.Fatalf("embedded UI assets missing expected streaming UI marker %q", want)
		}
	}
	for _, sel := range []string{".run-list", ".step-list"} {
		block := extractCSSRuleBlock(t, css, sel)
		for _, prop := range []string{"grid-template-columns: minmax(0, 1fr)", "min-width: 0"} {
			if !strings.Contains(block, prop) {
				t.Fatalf("CSS rule %s missing %q: %s", sel, prop, block)
			}
		}
	}
	for _, sel := range []string{".run-card", ".run-drawer", ".run-drawer-body", ".step-item"} {
		block := extractCSSRuleBlock(t, css, sel)
		for _, prop := range []string{"min-width: 0", "max-width: 100%"} {
			if !strings.Contains(block, prop) {
				t.Fatalf("CSS rule %s missing %q: %s", sel, prop, block)
			}
		}
		if strings.Contains(block, "overflow: hidden") {
			t.Fatalf("CSS rule %s should not clip focus outlines with overflow: hidden: %s", sel, block)
		}
	}
	for _, sel := range []string{".log-pre", ".step-body"} {
		block := extractCSSRuleBlock(t, css, sel)
		for _, prop := range []string{"max-width: 100%", "overflow-y: auto", "white-space: pre-wrap", "overflow-wrap: anywhere"} {
			if !strings.Contains(block, prop) {
				t.Fatalf("CSS rule %s missing %q: %s", sel, prop, block)
			}
		}
		if strings.Contains(block, "overflow-x: auto") {
			t.Fatalf("CSS rule %s should not carry inert overflow-x: auto: %s", sel, block)
		}
	}
	overrideForm := extractCSSRuleBlock(t, css, ".override-form")
	if !strings.Contains(overrideForm, "align-items: center") || strings.Contains(overrideForm, "align-items: flex-start") {
		t.Fatalf("CSS rule .override-form should vertically center items: %s", overrideForm)
	}
	overrideActions := extractCSSRuleBlock(t, css, ".override-actions")
	if !strings.Contains(overrideActions, "align-items: center") || strings.Contains(overrideActions, "padding-top: 2px") {
		t.Fatalf("CSS rule .override-actions should center actions without top padding offset: %s", overrideActions)
	}

	// In-progress JSONL log ending mid-JSON line must not produce a phantom raw step.
	liveLogPath := runner.LogPath(re.GitCommonDir, ch.ID, 1, "pi-live")
	livePayload := strings.Join([]string{
		`{"type":"agent_start"}`,
		`{"type":"tool_execution_start","toolCallId":"tc-live","toolName":"grep","args":{"pattern":"ServeHTTP"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta"`,
	}, "\n")
	if err := os.WriteFile(liveLogPath, []byte(livePayload), 0o644); err != nil {
		t.Fatal(err)
	}
	liveResp, err := http.Get(baseURL + "/api/repos/" + re.RepoID + "/changes/" + ch.ID + "/logs/1/pi-live")
	if err != nil {
		t.Fatal(err)
	}
	defer liveResp.Body.Close()
	var liveParsed struct {
		Format          string              `json:"format"`
		CurrentActivity string              `json:"current_activity"`
		StepCount       int                 `json:"step_count"`
		Steps           []runner.StreamStep `json:"steps"`
	}
	if err := json.NewDecoder(liveResp.Body).Decode(&liveParsed); err != nil {
		t.Fatal(err)
	}
	if liveParsed.Format != runner.LogFormatJSONL || liveParsed.StepCount != 1 || len(liveParsed.Steps) != 1 || liveParsed.Steps[0].Kind != runner.StepKindTool {
		t.Fatalf("expected no phantom raw step for in-progress partial JSON line, got %+v", liveParsed)
	}
	if liveParsed.CurrentActivity != "Tool: grep ServeHTTP" {
		t.Fatalf("expected CurrentActivity='Tool: grep ServeHTTP', got %q", liveParsed.CurrentActivity)
	}
}

var allowedExternalURLs = []string{
	"http://www.w3.org/2000/svg", // Inline SVG XML namespace (not a network request).
	"https://fonts.googleapis.com",
	"https://fonts.gstatic.com",
}

var httpURLPattern = regexp.MustCompile(`https?://[^\s"'<>)]+`)

func assertAllowedExternalURLs(t *testing.T, assetName, content string) {
	t.Helper()
	for _, rawURL := range httpURLPattern.FindAllString(content, -1) {
		allowed := false
		for _, entry := range allowedExternalURLs {
			if rawURL == entry || strings.HasPrefix(rawURL, entry+"/") {
				allowed = true
				break
			}
		}
		if !allowed {
			t.Fatalf("%s contains disallowed external URL %q (allowed: %v)", assetName, rawURL, allowedExternalURLs)
		}
	}
}

func extractCSSRuleBlock(t *testing.T, css, selector string) string {
	t.Helper()
	offset := 0
	for {
		idx := strings.Index(css[offset:], selector)
		if idx < 0 {
			t.Fatalf("CSS selector %q not found in app.css", selector)
		}
		abs := offset + idx
		if abs > 0 {
			prev := css[abs-1]
			if prev != '\n' && prev != '\r' && prev != ' ' && prev != '\t' && prev != '}' && prev != '{' && prev != ',' {
				offset = abs + len(selector)
				continue
			}
		}
		rest := css[abs+len(selector):]
		trimmed := strings.TrimLeft(rest, " \t\r\n")
		if !strings.HasPrefix(trimmed, "{") {
			offset = abs + len(selector)
			continue
		}
		closeIdx := strings.IndexByte(trimmed, '}')
		if closeIdx < 0 {
			t.Fatalf("unterminated CSS rule block for %q", selector)
		}
		return trimmed[1:closeIdx]
	}
}

func TestStreamStateMachineAndRerunLogTruncationBehavior(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	initTestRepoDir(t, repo)
	pool := daemon.NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

	ctx := context.Background()
	re, err := pool.GetOrLoad(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := re.Engine.CreateChange(ctx, "orch", "Rerun truncation and SSE state machine test")
	if err != nil {
		t.Fatal(err)
	}

	logPath := runner.LogPath(re.GitCommonDir, ch.ID, 1, "pi-rerun")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}

	srv, err := NewDaemonServer(pool, DaemonOptions{
		ListenAddr: "127.0.0.1:0",
		TokenPath:  filepath.Join(t.TempDir(), "ui.token"),
	})
	if err != nil {
		t.Fatal(err)
	}
	srvCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	baseURL, err := srv.Start(srvCtx)
	if err != nil {
		t.Fatal(err)
	}

	fetchLog := func() struct {
		Log             string              `json:"log"`
		Size            int                 `json:"size"`
		CurrentActivity string              `json:"current_activity"`
		Steps           []runner.StreamStep `json:"steps"`
	} {
		t.Helper()
		resp, err := http.Get(baseURL + "/api/repos/" + re.RepoID + "/changes/" + ch.ID + "/logs/1/pi-rerun")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			Log             string              `json:"log"`
			Size            int                 `json:"size"`
			CurrentActivity string              `json:"current_activity"`
			Steps           []runner.StreamStep `json:"steps"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	firstLog := `{"type":"agent_start"}` + "\n" +
		`{"type":"tool_execution_start","toolCallId":"old-1","toolName":"read","args":{"path":"old.go"}}` + "\n"
	if err := os.WriteFile(logPath, []byte(firstLog), 0o644); err != nil {
		t.Fatal(err)
	}
	snap1 := fetchLog()
	if snap1.Size != len(firstLog) || snap1.Log != firstLog || len(snap1.Steps) != 1 || snap1.Steps[0].ID != "tool:old-1" {
		t.Fatalf("unexpected initial log snapshot: %+v", snap1)
	}

	shorterRerun := `{"type":"agent_start"}` + "\n"
	if err := os.WriteFile(logPath, []byte(shorterRerun), 0o644); err != nil {
		t.Fatal(err)
	}
	snap2 := fetchLog()
	if snap2.Size != len(shorterRerun) || snap2.Log != shorterRerun || len(snap2.Steps) != 0 {
		t.Fatalf("expected truncated shorter rerun snapshot without stale steps, got %+v", snap2)
	}

	longerRerun := `{"type":"agent_start"}` + "\n" +
		`{"type":"tool_execution_start","toolCallId":"new-2","toolName":"grep","args":{"pattern":"ServeHTTP"}}` + "\n" +
		`{"type":"agent_end"}` + "\n"
	if err := os.WriteFile(logPath, []byte(longerRerun), 0o644); err != nil {
		t.Fatal(err)
	}
	snap3 := fetchLog()
	if snap3.Size != len(longerRerun) || snap3.Log != longerRerun || len(snap3.Steps) != 1 || snap3.Steps[0].ID != "tool:new-2" || snap3.CurrentActivity != "Completed" {
		t.Fatalf("expected longer rerun snapshot to replace old content cleanly, got %+v", snap3)
	}

	// Raw invalid UTF-8 bytes must yield a size matching the JSON-sanitized UTF-8 byte length (9, not 5).
	invalidBytes := []byte{0xff, 0xfe, 'o', 'k', '\n'}
	if err := os.WriteFile(logPath, invalidBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	snapInvalid := fetchLog()
	wantInvalid := "\ufffd\ufffdok\n"
	if snapInvalid.Log != wantInvalid || snapInvalid.Size != len(wantInvalid) {
		t.Fatalf("expected sanitized log=%q size=%d, got log=%q size=%d", wantInvalid, len(wantInvalid), snapInvalid.Log, snapInvalid.Size)
	}

	runsJS := fetchAssetText(t, baseURL+"/assets/js/runs.js")
	smJS := fetchAssetText(t, baseURL+"/assets/js/stream-state.js")
	const hyBeginMarker = "export async function hydrateRunStream("
	const hyEndMarker = "export async function loadRawLog("
	hbIdx := strings.Index(runsJS, hyBeginMarker)
	heIdx := strings.Index(runsJS, hyEndMarker)
	if hbIdx < 0 || heIdx <= hbIdx {
		t.Fatal("missing hydrateRunStream function in embedded runs.js")
	}
	hydrateBlock := strings.TrimPrefix(runsJS[hbIdx:heIdx], "export ")
	const durBeginMarker = "export function formatRunDuration("
	const durEndMarker = "export function stopRunDurationTimer("
	dbIdx := strings.Index(runsJS, durBeginMarker)
	deIdx := strings.Index(runsJS, durEndMarker)
	if dbIdx < 0 || deIdx <= dbIdx {
		t.Fatal("missing formatRunDuration function in embedded runs.js")
	}
	formatDurationBlock := strings.TrimPrefix(runsJS[dbIdx:deIdx], "export ")
	for _, want := range []string{"ignoreBOM: true", "rawOverlapMatches", "applyLogChunkToStream", "applyHydrateSnapshotToStream", "resetRunStreamEpisode"} {
		if !strings.Contains(smJS, want) {
			t.Fatalf("stream-state.js missing %q", want)
		}
	}
	for _, want := range []string{"reconcileRunCardAsRunning", "run-duration-tag", "stopRunDurationTimer"} {
		if !strings.Contains(runsJS, want) {
			t.Fatalf("embedded runs.js missing %q", want)
		}
	}

	if nodePath, err := exec.LookPath("node"); err == nil {
		smPath := filepath.Join(t.TempDir(), "stream-state.mjs")
		if err := os.WriteFile(smPath, []byte(smJS), 0o600); err != nil {
			t.Fatal(err)
		}
		// Normalize Windows drive paths to three-slash file:/// URLs for Node ESM import.
		smSlash := filepath.ToSlash(smPath)
		if !strings.HasPrefix(smSlash, "/") {
			smSlash = "/" + smSlash
		}
		smURL := (&url.URL{Scheme: "file", Path: smSlash}).String()
		smURLJSON, err := json.Marshal(smURL)
		if err != nil {
			t.Fatal(err)
		}
		jsTest := `
import assert from 'node:assert/strict';
import {
  HYDRATE_ERROR_RETRY_MS,
  MAX_HYDRATE_RETRIES,
  RAW_LOG_INCOMPLETE_NOTICE,
  RAW_LOG_TRIM_TRIGGER_BYTES,
  RAW_LOG_TRUNC_NOTICE,
  allocRawVersion,
  applyHydrateSnapshotToStream,
  applyLogChunkToStream as applyLogChunkEntry,
  clearHydrateRetryTimer,
  formatStreamRawDisplay,
  getOrCreateRunStream as getOrCreateStreamEntry,
  markStreamForTerminalCatchup,
  shouldScheduleHydrateRetry,
  utf8ByteLen
} from ` + string(smURLJSON) + `;
const runStreams = new Map();
const expandedSteps = new Set();
const getOrCreateRunStream = (key) => getOrCreateStreamEntry(runStreams, key);
const applyLogChunkToStream = (stream, data, key) => applyLogChunkEntry(stream, data, key, expandedSteps);
` + `

// 1. Hydrated-ahead snapshot followed by older overlapping SSE chunk -> ignored, no dup/reset
{
  const s = getOrCreateRunStream('k1');
  applyHydrateSnapshotToStream(s, {
    log: 'hello world\nsecond line\n',
    size: 24,
    format: 'plain',
    current_activity: 'second line',
    step_count: 1,
    steps: [{ id: 's1', kind: 'text', title: 'T', status: 'done' }]
  });
  const res = applyLogChunkToStream(s, { offset: 0, size: 12, text: 'hello world\n' }, 'k1');
  assert.equal(res.ignored, true);
  assert.equal(res.episodeReset, false);
  assert.equal(s.rawText, 'hello world\nsecond line\n');
  assert.equal(s.stepOrder.length, 1);
}

// 2. Rerun with smaller first chunk -> episodeReset, old steps cleared, new text kept
{
  const s = getOrCreateRunStream('k2');
  applyLogChunkToStream(s, { offset: 0, size: 20, text: 'old-episode-payload\n', updated_steps: [{ id: 'old', kind: 'tool', title: 'Old', status: 'done' }] }, 'k2');
  const res = applyLogChunkToStream(s, { offset: 0, size: 5, text: 'new!\n' }, 'k2');
  assert.equal(res.episodeReset, true);
  assert.equal(s.rawText, 'new!\n');
  assert.equal(s.rawBytes, 5);
  assert.equal(s.stepOrder.length, 0);
}

// 3. Rerun with larger first chunk (no size regression) -> overlap mismatch triggers reset
{
  const s = getOrCreateRunStream('k3');
  applyLogChunkToStream(s, { offset: 0, size: 10, text: 'short run\n', updated_steps: [{ id: 'old', kind: 'tool', title: 'Old', status: 'done' }] }, 'k3');
  const res = applyLogChunkToStream(s, { offset: 0, size: 28, text: 'brand new longer run output\n' }, 'k3');
  assert.equal(res.episodeReset, true);
  assert.equal(s.rawText, 'brand new longer run output\n');
  assert.equal(s.stepOrder.length, 0);
}

// 4. Gap (offset > rawBytes) -> triggers hydration without splicing hole, snapshot repairs
{
  const s = getOrCreateRunStream('k4');
  applyLogChunkToStream(s, { offset: 0, size: 5, text: 'aaaa\n' }, 'k4');
  const res = applyLogChunkToStream(s, { offset: 10, size: 15, text: 'cccc\n' }, 'k4');
  assert.equal(res.scheduleHydrate, true);
  assert.equal(s.needsHydrate, true);
  assert.equal(s.rawText, 'aaaa\n');
  assert.equal(s.rawBytes, 5);
  applyHydrateSnapshotToStream(s, { log: 'aaaa\nbbbb\ncccc\n', size: 15, format: 'plain' });
  assert.equal(s.rawText, 'aaaa\nbbbb\ncccc\n');
  assert.equal(s.needsHydrate, false);
}

// 5. U+FFFD and leading BOM -> conservative, no false episodeReset
{
  const s = getOrCreateRunStream('k5');
  applyHydrateSnapshotToStream(s, { log: '\uFEFFabc\uFFFDdef', size: 12, format: 'plain' });
  const r1 = applyLogChunkToStream(s, { offset: 0, size: 6, text: '\uFEFFab?' }, 'k5');
  assert.equal(r1.episodeReset, false);
  const s2 = getOrCreateRunStream('k6');
  applyHydrateSnapshotToStream(s2, { log: 'abc\uFFFDdef', size: 9, format: 'plain' });
  const r2 = applyLogChunkToStream(s2, { offset: 0, size: 5, text: 'xyz\uFFFD' }, 'k6');
  assert.equal(r2.episodeReset, false);
}

// 6. Continuous plain-text streaming beyond cap stays bounded on UTF-8 boundary and tracks rawVersion
{
  const s = getOrCreateRunStream('k7');
  const chunk = '中'.repeat(16 * 1024); // 48 KiB UTF-8 per chunk
  let off = 0;
  let lastVer = s.rawVersion;
  for (let i = 0; i < 12; i++) { // 576 KiB total
    const len = utf8ByteLen(chunk);
    const res = applyLogChunkToStream(s, { offset: off, size: off + len, text: chunk, format: 'plain' }, 'k7');
    off += len;
    assert.equal(res.rawChanged, true);
    assert.ok(s.rawVersion > lastVer);
    lastVer = s.rawVersion;
  }
  assert.equal(s.rawTruncated, true);
  assert.ok(s.rawStartBytes > 0);
  assert.equal(s.rawBytes, off);
  const keptBytes = utf8ByteLen(s.rawText);
  assert.ok(keptBytes <= RAW_LOG_TRIM_TRIGGER_BYTES, 'keptBytes=' + keptBytes);
  assert.equal(s.rawStartBytes + keptBytes, s.rawBytes);
  assert.equal(s.rawText.includes('\uFFFD'), false);
  assert.ok(formatStreamRawDisplay(s).startsWith(RAW_LOG_TRUNC_NOTICE));
  // Metadata-only event does not bump rawVersion
  const metaRes = applyLogChunkToStream(s, { offset: off, size: off, text: '', format: 'plain', current_activity: 'still running' }, 'k7');
  assert.equal(metaRes.rawChanged, false);
  assert.equal(s.rawVersion, lastVer);
}

// 7. Truncated backend hydrate snapshot (log_offset + truncated) aligns window, ignores older stale snapshot, and resets on rerun
{
  const s = getOrCreateRunStream('k8');
  const tail = 'tail-line\n';
  applyHydrateSnapshotToStream(s, { log: tail, log_offset: 500000, size: 500010, truncated: true, format: 'plain' });
  assert.equal(s.rawStartBytes, 500000);
  assert.equal(s.rawBytes, 500010);
  assert.equal(s.rawTruncated, true);
  assert.equal(s.rawText, tail);
  // Older stale snapshot must not replace or prepend onto truncated tail
  applyHydrateSnapshotToStream(s, { log: 'old-start\n', log_offset: 0, size: 1000, truncated: false, format: 'plain' });
  assert.equal(s.rawStartBytes, 500000);
  assert.equal(s.rawBytes, 500010);
  assert.equal(s.rawText, tail);
  // Immediate rerun at offset 0 (while lastSSEBytes is still 0) must reset episode instead of getting swallowed
  const immediateRerun = applyLogChunkToStream(s, { offset: 0, size: 4, text: 'new\n', format: 'plain' }, 'k8');
  assert.equal(immediateRerun.episodeReset, true);
  assert.equal(s.rawTruncated, false);
  assert.equal(s.rawStartBytes, 0);
  assert.equal(s.rawText, 'new\n');
  assert.equal(s.hydrateRetries, 0);
  // Re-hydrate truncated tail, then verify subsequent SSE chunk appends cleanly without gap hydrate
  applyHydrateSnapshotToStream(s, { log: tail, log_offset: 500000, size: 500010, truncated: true, format: 'plain' });
  const next = applyLogChunkToStream(s, { offset: 500010, size: 500015, text: 'next\n', format: 'plain' }, 'k8');
  assert.equal(next.scheduleHydrate, false);
  assert.equal(s.rawText, 'tail-line\nnext\n');
  // Rerun after SSE resets truncation state cleanly
  const rerun = applyLogChunkToStream(s, { offset: 0, size: 4, text: 'new\n', format: 'plain' }, 'k8');
  assert.equal(rerun.episodeReset, true);
  assert.equal(s.rawTruncated, false);
  assert.equal(s.rawStartBytes, 0);
  assert.equal(s.hydrateRetries, 0);
}

// 8. rawVersion stays strictly monotonic across stream delete/recreate (run_status race guard)
{
  const s1 = getOrCreateRunStream('k9');
  applyLogChunkToStream(s1, { offset: 0, size: 4, text: 'old\n', format: 'plain' }, 'k9');
  const prevVer = s1.rawVersion;
  runStreams.delete('k9');
  const s2 = getOrCreateRunStream('k9');
  assert.ok(s2.rawVersion > prevVer);
  applyLogChunkToStream(s2, { offset: 0, size: 4, text: 'new\n', format: 'plain' }, 'k9');
  assert.ok(s2.rawVersion > prevVer);
}

// 9. Terminal catch-up resets retry exhaustion and retries across hadError until caught up or exhausted
{
  const s = getOrCreateRunStream('k10');
  s.hydrated = true;
  s.hydrating = false;
  s.hydrateRetries = MAX_HYDRATE_RETRIES;
  applyHydrateSnapshotToStream(s, { log: 'part1\n', log_offset: 0, size: 6, format: 'plain' });
  applyLogChunkToStream(s, { offset: 100, size: 110, text: 'final\n', format: 'plain' }, 'k10');
  assert.equal(s.needsHydrate, true);
  assert.equal(markStreamForTerminalCatchup(s), true);
  assert.equal(s.pendingTerminalCatchup, true);
  assert.equal(s.hydrateRetries, 0);
  // Fresh terminal fetch fails -> still retries up to MAX_HYDRATE_RETRIES while keeping needsHydrate=true
  assert.equal(shouldScheduleHydrateRetry(s, true, 0), true);
  s.hydrateRetries += 1;
  assert.equal(s.needsHydrate, true);
  assert.equal(shouldScheduleHydrateRetry(s, true, 0), true);
  // Already-hydrating terminal catch-up defers and still retries if the in-flight request rejects
  s.hydrating = true;
  s.hydrateRetries = MAX_HYDRATE_RETRIES;
  assert.equal(markStreamForTerminalCatchup(s), false);
  assert.equal(s.needsHydrate, true);
  assert.equal(s.pendingTerminalCatchup, true);
  assert.equal(s.hydrateRetries, 0);
  s.hydrating = false;
  assert.equal(shouldScheduleHydrateRetry(s, true, 0), true);
  // Exhausting retries stops scheduling and surfaces the incomplete-tail notice
  s.hydrateRetries = MAX_HYDRATE_RETRIES;
  assert.equal(shouldScheduleHydrateRetry(s, true, 0), false);
  assert.ok(formatStreamRawDisplay(s).endsWith(RAW_LOG_INCOMPLETE_NOTICE));
  // Successful catch-up clears needsHydrate, pendingTerminalCatchup, retries, and incomplete notice
  applyHydrateSnapshotToStream(s, { log: 'full-final\n', log_offset: 99, size: 110, truncated: true, format: 'plain' });
  assert.equal(s.needsHydrate, false);
  assert.equal(s.pendingTerminalCatchup, false);
  assert.equal(s.hydrateRetries, 0);
  assert.equal(formatStreamRawDisplay(s).includes(RAW_LOG_INCOMPLETE_NOTICE), false);
}

// 10. End-to-end hydrateRunStream: stale-success -> reject -> backoff retry -> catch-up & exhaustion notice
(async () => {
  const savedSetTimeout = global.setTimeout;
  const savedClearTimeout = global.clearTimeout;
  const timers = [];
  let nextTimerId = 1;
  global.setTimeout = (fn) => { const id = nextTimerId++; timers.push({ id, fn }); return id; };
  global.clearTimeout = (id) => { const i = timers.findIndex((t) => t.id === id); if (i >= 0) timers.splice(i, 1); };
  const apiBase = () => '/api';
  const document = { querySelector: () => null };
  const state = { runStreams, expandedRuns: new Set() };
  const CSS = { escape: (x) => x };
  const renderRunDrawer = () => {};
  const updateRunCardFromStream = () => {};
  let fetchPlan = [];
  let fetchCalls = 0;
  const fetchJSON = async () => {
    fetchCalls += 1;
    const step = fetchPlan.shift();
    if (!step) throw new Error('unexpected fetch');
    if (step.err) throw step.err;
    return step.data;
  };
  const flushMicrotasks = async () => { for (let i = 0; i < 10; i++) await Promise.resolve(); };
  ` + hydrateBlock + `
  try {
    // (a) Deferred terminal catch-up -> stale snapshot -> reject -> timer retry -> recovers tail
    const s = getOrCreateRunStream('k11');
    applyLogChunkToStream(s, { offset: 0, size: 5, text: 'head\n', format: 'plain' }, 'k11');
    applyLogChunkToStream(s, { offset: 100, size: 110, text: 'tail\n', format: 'plain' }, 'k11');
    fetchPlan = [
      { data: { log: 'mid\n', log_offset: 0, size: 50, format: 'plain' } },
      { err: new Error('transient 500') },
      { data: { log: 'final-tail\n', log_offset: 99, size: 110, truncated: true, format: 'plain' } },
    ];
    hydrateRunStream(1, 'a', 'k11');
    assert.equal(markStreamForTerminalCatchup(s), false);
    await flushMicrotasks();
    // Stale success triggered immediate retry #2 which rejected -> needsHydrate stays true and timer is armed
    assert.equal(fetchCalls, 2);
    assert.equal(s.needsHydrate, true);
    assert.equal(timers.length, 1);
    timers.shift().fn();
    await flushMicrotasks();
    assert.equal(fetchCalls, 3);
    assert.equal(s.needsHydrate, false);
    assert.equal(s.pendingTerminalCatchup, false);
    assert.equal(s.rawBytes, 110);
    assert.equal(formatStreamRawDisplay(s).includes(RAW_LOG_INCOMPLETE_NOTICE), false);

    // (b) Stale success followed by repeated rejections exhausts retries and displays incomplete notice
    const s2 = getOrCreateRunStream('k12');
    fetchCalls = 0;
    applyLogChunkToStream(s2, { offset: 0, size: 5, text: 'head\n', format: 'plain' }, 'k12');
    applyLogChunkToStream(s2, { offset: 100, size: 110, text: 'tail\n', format: 'plain' }, 'k12');
    fetchPlan = [
      { data: { log: 'mid\n', log_offset: 0, size: 50, format: 'plain' } },
      { err: new Error('fail 1') },
      { err: new Error('fail 2') },
      { err: new Error('fail 3') },
    ];
    hydrateRunStream(1, 'a', 'k12');
    assert.equal(markStreamForTerminalCatchup(s2), false);
    await flushMicrotasks();
    while (timers.length > 0) {
      timers.shift().fn();
      await flushMicrotasks();
    }
    assert.equal(fetchCalls, 4);
    assert.equal(s2.needsHydrate, true);
    assert.equal(s2.hydrateRetries, MAX_HYDRATE_RETRIES);
    assert.ok(formatStreamRawDisplay(s2).endsWith(RAW_LOG_INCOMPLETE_NOTICE));
  } finally {
    global.setTimeout = savedSetTimeout;
    global.clearTimeout = savedClearTimeout;
  }
})().catch((err) => { console.error(err); process.exit(1); });

// 11. Running run cards display live elapsed seconds from started_at; finished runs keep duration_ms
{
  ` + formatDurationBlock + `
  const base = Date.parse('2026-12-31T02:00:00.000Z');
  assert.equal(formatRunDuration({ status: 'RUNNING', duration_ms: 0, started_at: '2026-12-31T02:00:00.000Z' }, base + 12900), '12s');
  assert.equal(formatRunDuration({ status: 'RUNNING', duration_ms: 0, started_at: '2026-12-31T02:00:05.000Z' }, base), '0s');
  assert.equal(formatRunDuration({ status: 'RUNNING', duration_ms: 0, started_at: '' }, base), '0.0s');
  assert.equal(formatRunDuration({ status: 'RUNNING', duration_ms: 0, started_at: 'not-a-date' }, base), '0.0s');
  assert.equal(formatRunDuration({ status: 'DONE', duration_ms: 42100, started_at: '2026-12-31T02:00:00.000Z' }, base + 99000), '42.1s');
  assert.equal(formatRunDuration({ status: 'FAILED', duration_ms: 3500, started_at: '2026-12-31T02:00:00.000Z' }, base + 99000), '3.5s');
}
`
		cmd := exec.Command(nodePath, "--input-type=module", "-e", jsTest)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("node stream state-machine test failed: %v\n%s", err, string(out))
		}
	}
}

func TestServeChangeLogCapsLargePlainLogTail(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	initTestRepoDir(t, repo)
	pool := daemon.NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

	ctx := context.Background()
	re, err := pool.GetOrLoad(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := re.Engine.CreateChange(ctx, "orch", "Large plain log tail cap test")
	if err != nil {
		t.Fatal(err)
	}

	srv, err := NewDaemonServer(pool, DaemonOptions{
		ListenAddr: "127.0.0.1:0",
		TokenPath:  filepath.Join(t.TempDir(), "ui.token"),
	})
	if err != nil {
		t.Fatal(err)
	}
	srvCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	baseURL, err := srv.Start(srvCtx)
	if err != nil {
		t.Fatal(err)
	}

	// Missing log returns log_offset=0 and truncated=false.
	missResp, err := http.Get(baseURL + "/api/repos/" + re.RepoID + "/changes/" + ch.ID + "/logs/1/no-such-actor")
	if err != nil {
		t.Fatal(err)
	}
	if missResp.StatusCode != http.StatusOK {
		missResp.Body.Close()
		t.Fatalf("expected 200 OK for missing log, got %d", missResp.StatusCode)
	}
	var missBody struct {
		Exists    bool  `json:"exists"`
		LogOffset int64 `json:"log_offset"`
		Size      int64 `json:"size"`
		Truncated bool  `json:"truncated"`
	}
	if err := json.NewDecoder(missResp.Body).Decode(&missBody); err != nil {
		missResp.Body.Close()
		t.Fatal(err)
	}
	missResp.Body.Close()
	if missBody.Exists || missBody.LogOffset != 0 || missBody.Size != 0 || missBody.Truncated {
		t.Fatalf("unexpected missing log payload: %+v", missBody)
	}

	// Large plain log (> maxLogResponseBytes) returns UTF-8-aligned tail with exact full size.
	logPath := runner.LogPath(re.GitCommonDir, ch.ID, 1, "plain-big")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	var big strings.Builder
	big.WriteString(strings.Repeat("中文日志行\n", 25*1024)) // > 375 KiB UTF-8
	big.WriteString("final-tail-marker\n")
	full := big.String()
	if err := os.WriteFile(logPath, []byte(full), 0o644); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(baseURL + "/api/repos/" + re.RepoID + "/changes/" + ch.ID + "/logs/1/plain-big")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
	}
	var got struct {
		Log             string `json:"log"`
		LogOffset       int64  `json:"log_offset"`
		Size            int64  `json:"size"`
		Truncated       bool   `json:"truncated"`
		Exists          bool   `json:"exists"`
		Format          string `json:"format"`
		CurrentActivity string `json:"current_activity"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if !got.Exists || !got.Truncated || got.LogOffset <= 0 {
		t.Fatalf("expected truncated existing log with positive offset, got exists=%v truncated=%v offset=%d", got.Exists, got.Truncated, got.LogOffset)
	}
	if got.Size != int64(len(full)) || len(got.Log) > maxLogResponseBytes || !utf8.ValidString(got.Log) {
		t.Fatalf("invalid bounded tail response: size=%d want=%d tailLen=%d validUTF8=%v", got.Size, len(full), len(got.Log), utf8.ValidString(got.Log))
	}
	if got.LogOffset+int64(len(got.Log)) != got.Size || full[got.LogOffset:] != got.Log {
		t.Fatalf("tail offset invariant mismatch: offset=%d tailLen=%d size=%d", got.LogOffset, len(got.Log), got.Size)
	}
	if got.Format != runner.LogFormatPlain || got.CurrentActivity != "final-tail-marker" {
		t.Fatalf("unexpected format/activity: format=%q activity=%q", got.Format, got.CurrentActivity)
	}
}
