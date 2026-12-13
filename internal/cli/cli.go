package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/endcredits/hgerrit/internal/actions"
	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/daemon"
	"github.com/endcredits/hgerrit/internal/mcp"
	"github.com/endcredits/hgerrit/internal/runner"
	"github.com/endcredits/hgerrit/internal/web"
)

// UILauncher starts the local arbitration or watch Web UI.
type UILauncher func(ctx context.Context, eng *core.Engine, changeID string, watch bool, port int) error

// App implements the hgerrit CLI connector over the shared Action Registry.
type App struct {
	Engine     *core.Engine
	Registry   *actions.Registry
	SocketPath string
	In         io.Reader
	Out        io.Writer
	ErrOut     io.Writer
	Guard      *HumanGuard
	UILauncher UILauncher
}

type globalFlags struct {
	jsonMode   bool
	role       string
	actor      string
	standalone bool
	repo       string
	socket     string
	socketSet  bool
}

// NewApp constructs a CLI App from an initialized Engine.
func NewApp(eng *core.Engine, in io.Reader, out, errOut io.Writer) *App {
	app := &App{
		Engine:   eng,
		Registry: actions.NewRegistry(eng),
		In:       in,
		Out:      out,
		ErrOut:   errOut,
		Guard:    DefaultHumanGuard(),
	}
	app.UILauncher = app.defaultLaunchUI
	return app
}

// NewClientApp constructs a thin-client CLI App that routes commands to the daemon UDS
// without opening a local repository upfront.
func NewClientApp(socketPath string, in io.Reader, out, errOut io.Writer) *App {
	app := &App{
		Registry:   actions.NewRegistry(nil),
		SocketPath: socketPath,
		In:         in,
		Out:        out,
		ErrOut:     errOut,
		Guard:      DefaultHumanGuard(),
	}
	app.UILauncher = app.defaultLaunchUI
	return app
}

func (a *App) registry() *actions.Registry {
	if a.Registry != nil {
		return a.Registry
	}
	return actions.NewRegistry(a.Engine)
}

func (a *App) resolveSocket(flagSocket string) string {
	if flagSocket != "" {
		return flagSocket
	}
	if a.SocketPath != "" {
		return a.SocketPath
	}
	return daemon.DefaultSocketPath()
}

func (a *App) useStandalone(gf globalFlags) bool {
	if gf.standalone {
		return true
	}
	if gf.socketSet {
		return false
	}
	return a.Engine != nil
}

func (a *App) ensureEngine(gf globalFlags) (*core.Engine, *actions.Registry, func(), error) {
	if a.Engine != nil {
		return a.Engine, a.registry(), func() {}, nil
	}
	dir := gf.repo
	if dir == "" {
		dir = "."
	}
	eng, err := core.OpenEngine(dir)
	if err != nil {
		return nil, nil, nil, err
	}
	return eng, actions.NewRegistry(eng), func() { _ = eng.Close() }, nil
}

func wrapDaemonErr(err error) error {
	if errors.Is(err, daemon.ErrDaemonUnavailable) {
		return fmt.Errorf("hgerrit daemon is not running; start it with 'hgerrit daemon' or pass --standalone: %w", err)
	}
	return err
}

func currentWorkingDir() string {
	cwd, err := os.Getwd()
	if err != nil || cwd == "" {
		return "."
	}
	return cwd
}

func (a *App) defaultLaunchUI(ctx context.Context, eng *core.Engine, changeID string, watch bool, port int) error {
	srv, err := web.NewServer(eng, web.Options{
		ChangeID: changeID,
		Watch:    watch,
		Port:     port,
	})
	if err != nil {
		return err
	}
	url, err := srv.Start(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.Out, "hgerrit UI listening at: %s\n", url)

	if os.Getenv("HGERRIT_NO_BROWSER") != "1" {
		openBrowser(url)
	}

	select {
	case <-srv.Done():
		return nil
	case <-ctx.Done():
		_ = srv.Shutdown(context.Background())
		<-srv.Done()
		return nil
	}
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

// Run parses global flags and dispatches subcommands or auto-mounted registry actions.
func (a *App) Run(ctx context.Context, args []string) error {
	role := core.RoleHuman
	actor := "human"

	rest, gf, err := parseGlobalFlags(args)
	if err != nil {
		return err
	}
	if gf.role != "" {
		role = gf.role
	}
	if gf.actor != "" {
		actor = gf.actor
	} else if gf.role != "" {
		actor = gf.role
	}

	if len(rest) == 0 || rest[0] == "--help" || rest[0] == "-h" || rest[0] == "help" {
		a.printHelp()
		return nil
	}

	sub := rest[0]
	subArgs := rest[1:]

	// Allow --json anywhere after subcommand as well.
	filtered := make([]string, 0, len(subArgs))
	for _, arg := range subArgs {
		if arg == "--json" {
			gf.jsonMode = true
			continue
		}
		filtered = append(filtered, arg)
	}
	subArgs = filtered

	switch sub {
	case "daemon":
		return a.runDaemon(ctx, gf, subArgs)
	case "mcp":
		if len(subArgs) > 0 && subArgs[0] == "serve" {
			subArgs = subArgs[1:]
		}
		if len(subArgs) > 0 {
			mcpRest, mcpGF, err := parseGlobalFlags(subArgs)
			if err != nil {
				return err
			}
			if len(mcpRest) > 0 {
				return fmt.Errorf("unexpected mcp arguments: %v", mcpRest)
			}
			mergeGlobalFlags(&gf, mcpGF)
			if gf.role != "" {
				role = gf.role
			}
			if gf.actor != "" {
				actor = gf.actor
			} else if mcpGF.role != "" && gf.actor == "" {
				actor = mcpGF.role
			}
		}
		return a.runMCP(ctx, gf, role, actor)
	case "logs":
		return a.runLogs(ctx, gf, subArgs)
	case "ui":
		return a.runUI(ctx, gf, subArgs)
	case "reviewer":
		if len(subArgs) > 0 && subArgs[0] == "skip" {
			sub = "reviewer-skip"
			subArgs = subArgs[1:]
		} else {
			return errors.New("usage: hgerrit reviewer skip --change-id <id> --actor <name>")
		}
	case "export":
		sub = "export-md"
		var exportArgs []string
		for _, arg := range subArgs {
			if arg == "--md" {
				continue
			}
			exportArgs = append(exportArgs, arg)
		}
		subArgs = exportArgs
	}

	reg := a.registry()
	def, ok := reg.GetByCLI(sub)
	if !ok {
		return fmt.Errorf("unknown command %q (run 'hgerrit --help' for usage)", sub)
	}

	if def.HumanOnly {
		if err := a.Guard.Verify(a.In, a.ErrOut, def.CLIName); err != nil {
			return err
		}
	}

	input, err := actions.BindFlags(def.InputType, subArgs)
	if err != nil {
		return err
	}

	if a.useStandalone(gf) {
		_, engReg, cleanup, err := a.ensureEngine(gf)
		if err != nil {
			return err
		}
		defer cleanup()

		inv := actions.Invocation{
			Channel: actions.ChannelCLI,
			Role:    role,
			Actor:   actor,
		}
		res, err := engReg.Invoke(ctx, inv, def.Name, input)
		if err != nil {
			return err
		}

		if !gf.jsonMode && def.Name == "export_md" {
			if m, ok := res.(map[string]any); ok {
				if md, ok := m["markdown"].(string); ok {
					_, err := io.WriteString(a.Out, md)
					return err
				}
			}
		}

		return a.printOutput(res, gf.jsonMode)
	}

	var argBytes json.RawMessage
	if input != nil {
		argBytes, err = json.Marshal(input)
		if err != nil {
			return err
		}
	}

	client := daemon.NewClient(a.resolveSocket(gf.socket))
	raw, err := client.CallAction(ctx, daemon.RPCRequest{
		Cwd:       currentWorkingDir(),
		Repo:      gf.repo,
		Channel:   actions.ChannelCLI,
		Role:      role,
		Actor:     actor,
		Action:    def.Name,
		Arguments: argBytes,
	}, nil)
	if err != nil {
		return wrapDaemonErr(err)
	}

	if !gf.jsonMode && def.Name == "export_md" {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err == nil {
			if md, ok := m["markdown"].(string); ok {
				_, err := io.WriteString(a.Out, md)
				return err
			}
		}
	}

	return a.printRawJSON(raw, gf.jsonMode)
}

func (a *App) runDaemon(ctx context.Context, gf globalFlags, args []string) error {
	statusCmd := false
	if len(args) > 0 && args[0] == "status" {
		statusCmd = true
		args = args[1:]
	}

	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	foreground := fs.Bool("foreground", false, "run daemon in foreground")
	listenAddr := fs.String("listen", "127.0.0.1:18080", "HTTP listen address")
	socketFlag := fs.String("socket", a.resolveSocket(gf.socket), "daemon UDS socket path")
	idleTimeout := fs.Duration("idle-timeout", daemon.DefaultIdleTimeout, "idle repository unmount timeout")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if !statusCmd && fs.NArg() > 0 && fs.Arg(0) == "status" {
		statusCmd = true
	}

	socketPath := *socketFlag
	if socketPath == "" {
		socketPath = daemon.DefaultSocketPath()
	}

	if statusCmd {
		client := daemon.NewClient(socketPath)
		info, err := client.Status(ctx)
		if err != nil {
			return wrapDaemonErr(err)
		}
		if gf.jsonMode {
			return a.printOutput(info, true)
		}
		return a.printDaemonStatus(info)
	}

	if *foreground {
		return a.runDaemonForeground(ctx, gf.jsonMode, *listenAddr, socketPath, *idleTimeout)
	}

	return a.startDetachedDaemon(ctx, gf.jsonMode, *listenAddr, socketPath, *idleTimeout)
}

func (a *App) runDaemonForeground(ctx context.Context, jsonMode bool, listenAddr, socketPath string, idleTimeout time.Duration) error {
	daemonCtx, cancelDaemon := context.WithCancel(ctx)
	defer cancelDaemon()

	pool := daemon.NewPool("", idleTimeout)
	pool.StartReaper(daemonCtx, 1*time.Minute)

	tokenPath := daemon.DefaultTokenPath()
	var webMu sync.RWMutex
	var webSrv *web.Server
	statusFn := func() daemon.StatusInfo {
		webMu.RLock()
		ws := webSrv
		webMu.RUnlock()
		addr := listenAddr
		if ws != nil {
			addr = ws.Addr()
		}
		return daemon.StatusInfo{
			PID:          os.Getpid(),
			SocketPath:   socketPath,
			HTTPAddr:     addr,
			TokenPath:    tokenPath,
			MountedRepos: pool.MountedRepoNames(),
		}
	}

	// Bind UDS before starting Web server so duplicate daemons never overwrite ui.token,
	// and defer accepting UDS RPCs until HTTP is bound and ui.token is written.
	udsSrv := daemon.NewUDSServer(pool, socketPath, statusFn)
	if err := udsSrv.Listen(); err != nil {
		_ = pool.Close()
		return err
	}

	ws, err := web.NewDaemonServer(pool, web.DaemonOptions{
		ListenAddr: listenAddr,
		TokenPath:  tokenPath,
	})
	if err != nil {
		_ = udsSrv.Shutdown()
		_ = pool.Close()
		return err
	}
	webURL, err := ws.Start(daemonCtx)
	if err != nil {
		_ = udsSrv.Shutdown()
		_ = pool.Close()
		return err
	}
	webMu.Lock()
	webSrv = ws
	webMu.Unlock()

	if err := udsSrv.Serve(daemonCtx); err != nil {
		_ = udsSrv.Shutdown()
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
		_ = ws.Shutdown(shutdownCtx)
		cancelShutdown()
		_ = pool.Close()
		return err
	}

	if jsonMode {
		_ = a.printOutput(statusFn(), true)
	} else {
		fmt.Fprintf(a.Out, "hgerrit daemon listening\n  PID:    %d\n  Socket: %s\n  Web UI: %s\n  Token:  %s\n",
			os.Getpid(), socketPath, webURL, tokenPath)
	}

	select {
	case <-daemonCtx.Done():
	case <-ws.Done():
	case <-udsSrv.Done():
	}

	cancelDaemon()
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelShutdown()
	_ = udsSrv.Shutdown()
	_ = ws.Shutdown(shutdownCtx)
	_ = pool.Close()
	return nil
}

func (a *App) startDetachedDaemon(ctx context.Context, jsonMode bool, listenAddr, socketPath string, idleTimeout time.Duration) error {
	client := daemon.NewClient(socketPath)
	pingCtx, cancelPing := context.WithTimeout(ctx, 200*time.Millisecond)
	err := client.Ping(pingCtx)
	cancelPing()
	if err == nil {
		info, statusErr := client.Status(ctx)
		if statusErr == nil {
			if jsonMode {
				return a.printOutput(info, true)
			}
			return a.printDaemonStatus(info)
		}
		fmt.Fprintf(a.Out, "hgerrit daemon ready (socket: %s)\n", socketPath)
		return nil
	}

	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable: %w", err)
	}

	childArgs := []string{
		"daemon",
		"--foreground",
		"--listen", listenAddr,
		"--socket", socketPath,
		"--idle-timeout", idleTimeout.String(),
	}

	logFile, logPath := openDaemonLogFile()
	if logFile != nil {
		defer logFile.Close()
	}

	cmd := exec.Command(exe, childArgs...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if logFile != nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start background daemon: %w", err)
	}

	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case waitErr := <-exitCh:
			if logPath != "" {
				return fmt.Errorf("hgerrit daemon exited unexpectedly (%v); see %s", waitErr, logPath)
			}
			return fmt.Errorf("hgerrit daemon exited unexpectedly (%v)", waitErr)
		default:
		}

		attemptCtx, cancelAttempt := context.WithTimeout(ctx, 200*time.Millisecond)
		pingErr := client.Ping(attemptCtx)
		cancelAttempt()
		if pingErr == nil {
			info, statusErr := client.Status(ctx)
			if statusErr == nil {
				if jsonMode {
					return a.printOutput(info, true)
				}
				return a.printDaemonStatus(info)
			}
			fmt.Fprintf(a.Out, "hgerrit daemon ready (socket: %s)\n", socketPath)
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}

	return fmt.Errorf("timed out waiting for hgerrit daemon at %s", socketPath)
}

func openDaemonLogFile() (*os.File, string) {
	cfgDir := daemon.DefaultConfigDir()
	if err := os.MkdirAll(cfgDir, 0o700); err == nil {
		logPath := filepath.Join(cfgDir, "daemon.log")
		if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			return f, logPath
		}
	}
	if f, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
		return f, ""
	}
	return nil, ""
}

func (a *App) printDaemonStatus(info daemon.StatusInfo) error {
	repos := "none"
	if len(info.MountedRepos) > 0 {
		repos = strings.Join(info.MountedRepos, ", ")
	}
	_, err := fmt.Fprintf(a.Out, "PID:          %d\nSocketPath:   %s\nHTTPAddr:     %s\nTokenPath:    %s\nMountedRepos: %s\n",
		info.PID, info.SocketPath, info.HTTPAddr, info.TokenPath, repos)
	return err
}

func (a *App) runMCP(ctx context.Context, gf globalFlags, role, actor string) error {
	if a.useStandalone(gf) {
		eng, reg, cleanup, err := a.ensureEngine(gf)
		if err != nil {
			return err
		}
		defer cleanup()

		logWriter := a.ErrOut
		debugPath := filepath.Join(eng.Git.GitCommonDir, "hgerrit", "debug.log")
		if err := os.MkdirAll(filepath.Dir(debugPath), 0o755); err == nil {
			if f, err := os.OpenFile(debugPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
				defer f.Close()
				logWriter = io.MultiWriter(a.ErrOut, f)
			}
		}
		srv := mcp.NewServer(reg, role, actor, a.In, a.Out, logWriter)
		return srv.Serve(ctx)
	}

	client := daemon.NewClient(a.resolveSocket(gf.socket))
	if err := client.Ping(ctx); err != nil {
		return wrapDaemonErr(err)
	}
	return mcp.NewDaemonProxy(client, currentWorkingDir(), gf.repo, role, actor, a.In, a.Out, a.ErrOut).Serve(ctx)
}

func (a *App) runLogs(ctx context.Context, gf globalFlags, args []string) error {
	var ps int
	var pos []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--patchset":
			if i+1 >= len(args) {
				return errors.New("--patchset requires a value")
			}
			v, err := strconv.Atoi(args[i+1])
			if err != nil {
				return fmt.Errorf("invalid --patchset %q: %w", args[i+1], err)
			}
			ps = v
			i++
		case strings.HasPrefix(arg, "--patchset="):
			raw := strings.TrimPrefix(arg, "--patchset=")
			v, err := strconv.Atoi(raw)
			if err != nil {
				return fmt.Errorf("invalid --patchset %q: %w", raw, err)
			}
			ps = v
		case strings.HasPrefix(arg, "-"):
			return fmt.Errorf("unknown flag %q for logs", arg)
		default:
			pos = append(pos, arg)
		}
	}
	if len(pos) < 2 {
		return errors.New("usage: hgerrit logs <change-id> <actor> [--patchset N]")
	}
	changeID, logActor := pos[0], pos[1]

	if a.useStandalone(gf) {
		eng, _, cleanup, err := a.ensureEngine(gf)
		if err != nil {
			return err
		}
		defer cleanup()

		if ps <= 0 {
			ch, err := eng.Store.GetChange(ctx, changeID)
			if err != nil {
				return err
			}
			ps = ch.CurrentPS
		}
		if ps <= 0 {
			return fmt.Errorf("change %s has no patchsets", changeID)
		}
		path := runner.LogPath(eng.Git.GitCommonDir, changeID, ps, logActor)
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read log %s: %w", path, err)
		}
		_, err = a.Out.Write(data)
		return err
	}

	dir := gf.repo
	if dir == "" {
		dir = currentWorkingDir()
	}
	client := daemon.NewClient(a.resolveSocket(gf.socket))
	logText, err := client.GetLogs(ctx, dir, changeID, logActor, ps)
	if err != nil {
		return wrapDaemonErr(err)
	}
	_, err = io.WriteString(a.Out, logText)
	return err
}

func (a *App) runUI(ctx context.Context, gf globalFlags, args []string) error {
	fs := flag.NewFlagSet("ui", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	changeID := fs.String("change", "", "target change ID")
	watch := fs.Bool("watch", false, "stay alive streaming live SSE events")
	port := fs.Int("port", 0, "HTTP listen port (0 for ephemeral)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *changeID == "" && fs.NArg() > 0 {
		*changeID = fs.Arg(0)
	}

	if a.useStandalone(gf) {
		eng, _, cleanup, err := a.ensureEngine(gf)
		if err != nil {
			return err
		}
		defer cleanup()

		if *changeID == "" {
			changes, err := eng.ListChanges(ctx)
			if err != nil {
				return err
			}
			if len(changes) == 0 {
				return errors.New("no changes found; specify --change <id>")
			}
			*changeID = changes[len(changes)-1].ID
		}
		if a.UILauncher == nil {
			return errors.New("web UI launcher is not configured")
		}
		return a.UILauncher(ctx, eng, *changeID, *watch, *port)
	}

	client := daemon.NewClient(a.resolveSocket(gf.socket))
	status, err := client.Status(ctx)
	if err != nil {
		return wrapDaemonErr(err)
	}
	tokenBytes, err := os.ReadFile(status.TokenPath)
	if err != nil {
		return fmt.Errorf("read daemon UI token %s: %w", status.TokenPath, err)
	}
	token := strings.TrimSpace(string(tokenBytes))
	baseAddr := strings.TrimPrefix(status.HTTPAddr, "http://")
	uiURL := fmt.Sprintf("http://%s/?token=%s", baseAddr, url.QueryEscape(token))

	if *changeID != "" {
		dir := gf.repo
		if dir == "" {
			dir = currentWorkingDir()
		}
		repoID, _, err := client.ResolveRepoID(ctx, dir)
		if err != nil {
			return wrapDaemonErr(err)
		}
		if repoID != "" {
			uiURL += fmt.Sprintf("#/repo/%s/change/%s", repoID, *changeID)
		}
	}

	fmt.Fprintf(a.Out, "hgerrit UI listening at: %s\n", uiURL)
	if os.Getenv("HGERRIT_NO_BROWSER") != "1" {
		openBrowser(uiURL)
	}
	return nil
}

func (a *App) printRawJSON(raw json.RawMessage, compact bool) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return a.printOutput(nil, compact)
	}
	var buf bytes.Buffer
	var err error
	if compact {
		err = json.Compact(&buf, trimmed)
	} else {
		err = json.Indent(&buf, trimmed, "", "  ")
	}
	if err != nil {
		return a.printOutput(raw, compact)
	}
	_, err = fmt.Fprintf(a.Out, "%s\n", buf.Bytes())
	return err
}

func (a *App) printOutput(res any, compact bool) error {
	var data []byte
	var err error
	if compact {
		data, err = json.Marshal(res)
	} else {
		data, err = json.MarshalIndent(res, "", "  ")
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(a.Out, "%s\n", data)
	return err
}

func (a *App) printHelp() {
	fmt.Fprintln(a.Out, "hgerrit - Headless Gerrit local code review engine")
	fmt.Fprintln(a.Out, "\nGlobal flags:")
	fmt.Fprintln(a.Out, "  --json           Emit compact JSON output")
	fmt.Fprintln(a.Out, "  --role <role>    Caller role (orchestrator|executor|reviewer|human)")
	fmt.Fprintln(a.Out, "  --actor <name>   Caller actor identity")
	fmt.Fprintln(a.Out, "  --standalone     Run locally without connecting to hgerrit daemon")
	fmt.Fprintln(a.Out, "  --repo <path>    Target repository path")
	fmt.Fprintln(a.Out, "  --socket <path>  Override daemon UDS socket path")
	fmt.Fprintln(a.Out, "\nBuilt-in commands:")
	fmt.Fprintln(a.Out, "  daemon [--foreground]            Start or query the user-level hgerrit daemon")
	fmt.Fprintln(a.Out, "  daemon status                    Show running daemon status")
	fmt.Fprintln(a.Out, "  mcp serve                        Start STDIO MCP JSON-RPC server")
	fmt.Fprintln(a.Out, "  logs <change-id> <actor>         Print raw execution log")
	fmt.Fprintln(a.Out, "  reviewer skip                    Alias for reviewer-skip")
	fmt.Fprintln(a.Out, "  export --md --change-id <id>     Alias for export-md")
	fmt.Fprintln(a.Out, "  ui [--change <id>] [--watch]     Open daemon Web UI or launch standalone UI")
	fmt.Fprintln(a.Out, "\nAction commands:")
	for _, def := range a.registry().List() {
		tag := ""
		if def.HumanOnly {
			tag = " [HumanOnly]"
		}
		fmt.Fprintf(a.Out, "  %-18s %s%s\n", def.CLIName, def.Description, tag)
	}
}

func parseGlobalFlags(args []string) (rest []string, gf globalFlags, err error) {
	i := 0
	for i < len(args) {
		arg := args[i]
		switch {
		case arg == "--json":
			gf.jsonMode = true
			i++
		case arg == "--standalone":
			gf.standalone = true
			i++
		case arg == "--role":
			if i+1 >= len(args) {
				return nil, gf, errors.New("--role requires a value")
			}
			gf.role = args[i+1]
			i += 2
		case strings.HasPrefix(arg, "--role="):
			gf.role = strings.TrimPrefix(arg, "--role=")
			i++
		case arg == "--actor":
			if i+1 >= len(args) {
				return nil, gf, errors.New("--actor requires a value")
			}
			gf.actor = args[i+1]
			i += 2
		case strings.HasPrefix(arg, "--actor="):
			gf.actor = strings.TrimPrefix(arg, "--actor=")
			i++
		case arg == "--repo":
			if i+1 >= len(args) {
				return nil, gf, errors.New("--repo requires a value")
			}
			gf.repo = args[i+1]
			i += 2
		case strings.HasPrefix(arg, "--repo="):
			gf.repo = strings.TrimPrefix(arg, "--repo=")
			i++
		case arg == "--socket":
			if i+1 >= len(args) {
				return nil, gf, errors.New("--socket requires a value")
			}
			gf.socket = args[i+1]
			gf.socketSet = true
			i += 2
		case strings.HasPrefix(arg, "--socket="):
			gf.socket = strings.TrimPrefix(arg, "--socket=")
			gf.socketSet = true
			i++
		default:
			rest = args[i:]
			return rest, gf, nil
		}
	}
	return nil, gf, nil
}

func mergeGlobalFlags(dst *globalFlags, src globalFlags) {
	if src.jsonMode {
		dst.jsonMode = true
	}
	if src.standalone {
		dst.standalone = true
	}
	if src.role != "" {
		dst.role = src.role
	}
	if src.actor != "" {
		dst.actor = src.actor
	}
	if src.repo != "" {
		dst.repo = src.repo
	}
	if src.socketSet {
		dst.socket = src.socket
		dst.socketSet = true
	}
}

// ParseIntDefault parses s or returns def.
func ParseIntDefault(s string, def int) int {
	v, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return v
}
