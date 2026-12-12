package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/endcredits/hgerrit/internal/cli"
	"github.com/endcredits/hgerrit/internal/core"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if len(os.Args) <= 1 || os.Args[1] == "--help" || os.Args[1] == "-h" || os.Args[1] == "help" {
		app := cli.NewApp(core.NewEngine(nil, nil, nil, nil), os.Stdin, os.Stdout, os.Stderr)
		_ = app.Run(ctx, []string{"--help"})
		return
	}

	eng, err := core.OpenEngine(".")
	if err != nil {
		fmt.Fprintf(os.Stderr, "hgerrit: %v\n", err)
		os.Exit(1)
	}
	defer eng.Close()

	app := cli.NewApp(eng, os.Stdin, os.Stdout, os.Stderr)
	if err := app.Run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "hgerrit: %v\n", err)
		os.Exit(1)
	}
}
