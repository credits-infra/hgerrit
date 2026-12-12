package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/endcredits/hgerrit/internal/actions"
	"github.com/endcredits/hgerrit/internal/core"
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
	In         io.Reader
	Out        io.Writer
	ErrOut     io.Writer
	Guard      *HumanGuard
	UILauncher UILauncher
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
	jsonMode := false
	role := core.RoleHuman
	actor := "human"

	rest, gJson, gRole, gActor, err := parseGlobalFlags(args)
	if err != nil {
		return err
	}
	jsonMode = gJson
	if gRole != "" {
		role = gRole
	}
	if gActor != "" {
		actor = gActor
	} else if gRole != "" {
		actor = gRole
	}

	if len(rest) == 0 || rest[0] == "--help" || rest[0] == "-h" || rest[0] == "help" {
		a.printHelp()
		return nil
	}

	sub := rest[0]
	subArgs := rest[1:]

	// Allow --json after subcommand as well.
	filtered := make([]string, 0, len(subArgs))
	for _, arg := range subArgs {
		if arg == "--json" {
			jsonMode = true
			continue
		}
		filtered = append(filtered, arg)
	}
	subArgs = filtered

	switch sub {
	case "mcp":
		return a.runMCP(ctx, role, actor)
	case "logs":
		return a.runLogs(ctx, subArgs)
	case "ui":
		return a.runUI(ctx, subArgs)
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

	def, ok := a.Registry.GetByCLI(sub)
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

	inv := actions.Invocation{
		Channel: actions.ChannelCLI,
		Role:    role,
		Actor:   actor,
	}
	res, err := a.Registry.Invoke(ctx, inv, def.Name, input)
	if err != nil {
		return err
	}

	if !jsonMode && def.Name == "export_md" {
		if m, ok := res.(map[string]any); ok {
			if md, ok := m["markdown"].(string); ok {
				_, err := io.WriteString(a.Out, md)
				return err
			}
		}
	}

	return a.printOutput(res, jsonMode)
}

func (a *App) runMCP(ctx context.Context, role, actor string) error {
	logWriter := a.ErrOut
	debugPath := filepath.Join(a.Engine.Git.GitCommonDir, "hgerrit", "debug.log")
	if err := os.MkdirAll(filepath.Dir(debugPath), 0o755); err == nil {
		if f, err := os.OpenFile(debugPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			defer f.Close()
			logWriter = io.MultiWriter(a.ErrOut, f)
		}
	}
	srv := mcp.NewServer(a.Registry, role, actor, a.In, a.Out, logWriter)
	return srv.Serve(ctx)
}

func (a *App) runLogs(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	psNum := fs.Int("patchset", 0, "patchset number (defaults to current patchset)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) < 2 {
		return errors.New("usage: hgerrit logs <change-id> <actor> [--patchset N]")
	}
	changeID, actor := pos[0], pos[1]
	ps := *psNum
	if ps <= 0 {
		ch, err := a.Engine.Store.GetChange(ctx, changeID)
		if err != nil {
			return err
		}
		ps = ch.CurrentPS
	}
	if ps <= 0 {
		return fmt.Errorf("change %s has no patchsets", changeID)
	}
	path := runner.LogPath(a.Engine.Git.GitCommonDir, changeID, ps, actor)
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read log %s: %w", path, err)
	}
	_, err = a.Out.Write(data)
	return err
}

func (a *App) runUI(ctx context.Context, args []string) error {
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
	if *changeID == "" {
		changes, err := a.Engine.ListChanges(ctx)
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
	return a.UILauncher(ctx, a.Engine, *changeID, *watch, *port)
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
	fmt.Fprintln(a.Out, "\nBuilt-in commands:")
	fmt.Fprintln(a.Out, "  mcp                              Start STDIO MCP JSON-RPC server")
	fmt.Fprintln(a.Out, "  logs <change-id> <actor>         Print raw execution log")
	fmt.Fprintln(a.Out, "  reviewer skip                    Alias for reviewer-skip")
	fmt.Fprintln(a.Out, "  export --md --change-id <id>     Alias for export-md")
	fmt.Fprintln(a.Out, "  ui [--change <id>] [--watch]     Launch on-demand local Web UI")
	fmt.Fprintln(a.Out, "\nAction commands:")
	for _, def := range a.Registry.List() {
		tag := ""
		if def.HumanOnly {
			tag = " [HumanOnly]"
		}
		fmt.Fprintf(a.Out, "  %-18s %s%s\n", def.CLIName, def.Description, tag)
	}
}

func parseGlobalFlags(args []string) (rest []string, jsonMode bool, role string, actor string, err error) {
	i := 0
	for i < len(args) {
		arg := args[i]
		switch {
		case arg == "--json":
			jsonMode = true
			i++
		case arg == "--role":
			if i+1 >= len(args) {
				return nil, false, "", "", errors.New("--role requires a value")
			}
			role = args[i+1]
			i += 2
		case strings.HasPrefix(arg, "--role="):
			role = strings.TrimPrefix(arg, "--role=")
			i++
		case arg == "--actor":
			if i+1 >= len(args) {
				return nil, false, "", "", errors.New("--actor requires a value")
			}
			actor = args[i+1]
			i += 2
		case strings.HasPrefix(arg, "--actor="):
			actor = strings.TrimPrefix(arg, "--actor=")
			i++
		default:
			rest = args[i:]
			return rest, jsonMode, role, actor, nil
		}
	}
	return nil, jsonMode, role, actor, nil
}

// ParseIntDefault parses s or returns def.
func ParseIntDefault(s string, def int) int {
	v, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return v
}
