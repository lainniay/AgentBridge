package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lainniay/AgentBridge/internal/adapter/antigravity"
	"github.com/lainniay/AgentBridge/internal/adapter/codex"
	"github.com/lainniay/AgentBridge/internal/api"
	"github.com/lainniay/AgentBridge/internal/hub"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, in io.Reader, out, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(out, "agentbridge install | uninstall | doctor | hook <antigravity|codex> <event> | mcp-stdio | status | link | unlink | prune | peek")
		return nil
	}
	switch args[0] {
	case "hook":
		provider, event, rest := parseHookArgs(args[1:])
		runHook(in, out, provider, event, rest)
		return nil
	case "install":
		return installCmd(args[1:], out, stderr)
	case "uninstall":
		return uninstallCmd(args[1:], out, stderr)
	case "doctor":
		return doctorCmd(args[1:], out, stderr)
	case "mcp-stdio":
		return stdio(args[1:], in, out, stderr)
	case "status", "link", "unlink", "prune", "peek":
		return control(args[0], args[1:], out, stderr)
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func parseHookArgs(args []string) (provider, event string, rest []string) {
	if len(args) == 0 {
		return "", "", nil
	}
	switch args[0] {
	case "antigravity", "codex":
		provider = args[0]
		if len(args) > 1 {
			event = args[1]
			rest = args[2:]
		}
		return provider, event, rest
	default:
		return "antigravity", args[0], args[1:]
	}
}

func openLocalService(ctx context.Context, home, codexHome, workspace string) (*api.Server, error) {
	if strings.TrimSpace(workspace) != "" {
		abs, err := filepath.Abs(workspace)
		if err != nil {
			return nil, err
		}
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			workspace = resolved
		} else {
			workspace = abs
		}
	}
	h, err := hub.Open(home)
	if err != nil {
		return nil, err
	}
	codexRoot := os.Getenv("AGENTBRIDGE_CODEX_ROOT")
	if strings.TrimSpace(codexHome) != "" {
		absCodex, err := filepath.Abs(codexHome)
		if err != nil {
			return nil, err
		}
		codexRoot = filepath.Join(absCodex, "sessions")
	}
	return api.New(ctx, h, workspace,
		antigravity.New(os.Getenv("AGENTBRIDGE_ANTIGRAVITY_ROOT")),
		codex.New(codexRoot)), nil
}
