package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/endcredits/hgerrit/internal/cli"
	"github.com/endcredits/hgerrit/internal/core"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	args := os.Args[1:]
	sub := firstSubcommand(args)
	isHelp := sub == "" || sub == "--help" || sub == "-h" || sub == "help"

	if isHelp || sub == "daemon" || !hasStandaloneFlag(args) {
		app := cli.NewClientApp("", os.Stdin, os.Stdout, os.Stderr)
		if err := app.Run(ctx, args); err != nil {
			fmt.Fprintf(os.Stderr, "hgerrit: %v\n", err)
			os.Exit(1)
		}
		return
	}

	eng, err := core.OpenEngine(".")
	if err != nil {
		fmt.Fprintf(os.Stderr, "hgerrit: %v\n", err)
		os.Exit(1)
	}
	defer eng.Close()

	app := cli.NewApp(eng, os.Stdin, os.Stdout, os.Stderr)
	if err := app.Run(ctx, args); err != nil {
		fmt.Fprintf(os.Stderr, "hgerrit: %v\n", err)
		os.Exit(1)
	}
}

func hasStandaloneFlag(args []string) bool {
	for _, arg := range args {
		if arg == "--standalone" {
			return true
		}
	}
	return false
}

func firstSubcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--json" || arg == "--standalone":
			continue
		case arg == "--role" || arg == "--actor" || arg == "--repo" || arg == "--socket":
			i++
			continue
		case strings.HasPrefix(arg, "--role=") ||
			strings.HasPrefix(arg, "--actor=") ||
			strings.HasPrefix(arg, "--repo=") ||
			strings.HasPrefix(arg, "--socket="):
			continue
		default:
			return arg
		}
	}
	return ""
}
