package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"

	"github.com/lainniay/AgentBridge/internal/mcp"
)

func stdio(args []string, in io.Reader, out, stderr io.Writer) error {
	flags := flag.NewFlagSet("mcp-stdio", flag.ContinueOnError)
	flags.SetOutput(stderr)
	provider := flags.String("provider", "", "session provider")
	workspace := flags.String("workspace", "", "workspace path for fallback routing")
	session := flags.String("session-id", "", "native session ID")
	requireSession := flags.Bool("require-session", false, "require a native session ID from the host or URL")
	home := flags.String("home", "", "AgentBridge home directory override")
	codexHome := flags.String("codex-home", "", "Codex home directory override")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected mcp-stdio arguments")
	}
	absWorkspace := ""
	if *workspace != "" {
		abs, err := filepath.Abs(*workspace)
		if err != nil {
			return err
		}
		absWorkspace = abs
	}
	service, err := openLocalService(context.Background(), *home, *codexHome, absWorkspace)
	if err != nil {
		return err
	}
	srv := service.MCPServer()
	meta := mcp.CallContext{
		Provider:       *provider,
		SessionID:      *session,
		Workspace:      absWorkspace,
		RequireSession: *requireSession,
	}

	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 4096), 2<<20)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		data, hasReply, nextVersion := srv.HandleMessage(context.Background(), meta, line)
		meta.ProtocolVersion = nextVersion
		if !hasReply || len(data) == 0 {
			continue
		}
		if _, err := fmt.Fprintln(out, string(data)); err != nil {
			return err
		}
	}
	return scanner.Err()
}
