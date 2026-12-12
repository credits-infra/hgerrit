package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// HumanGuard protects HumanOnly actions against non-interactive or agent invocation.
type HumanGuard struct {
	IsTTY  func(fd int) bool
	Getenv func(key string) string
}

// DefaultHumanGuard returns a HumanGuard backed by os.Getenv and golang.org/x/term.
func DefaultHumanGuard() *HumanGuard {
	return &HumanGuard{
		IsTTY:  term.IsTerminal,
		Getenv: os.Getenv,
	}
}

// Verify rejects agent environments and non-TTY stdin, then requires explicit confirmation.
func (g *HumanGuard) Verify(in io.Reader, promptOut io.Writer, actionName string) error {
	getenv := os.Getenv
	if g != nil && g.Getenv != nil {
		getenv = g.Getenv
	}
	if getenv("HGERRIT_AGENT") != "" {
		return fmt.Errorf("HumanOnly action %q blocked: HGERRIT_AGENT environment variable is set", actionName)
	}

	isTTY := term.IsTerminal
	if g != nil && g.IsTTY != nil {
		isTTY = g.IsTTY
	}
	fd := -1
	if f, ok := in.(*os.File); ok {
		fd = int(f.Fd())
	}
	if !isTTY(fd) {
		return fmt.Errorf("HumanOnly action %q requires an interactive terminal (isatty)", actionName)
	}

	if promptOut == nil {
		promptOut = io.Discard
	}
	fmt.Fprintf(promptOut, "Confirm HumanOnly action %q? [y/N]: ", actionName)
	reader := bufio.NewReader(in)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read confirmation: %w", err)
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans != "y" && ans != "yes" {
		return fmt.Errorf("HumanOnly action %q cancelled by user", actionName)
	}
	return nil
}
