package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"time"

	"github.com/lainniay/AgentBridge/internal/adapter/antigravity"
	"github.com/lainniay/AgentBridge/internal/adapter/codex"
	"github.com/lainniay/AgentBridge/internal/api"
)

func runHook(in io.Reader, out io.Writer, provider, event string, args []string) {
	_, _ = out.Write(append(hookResponse(in, provider, event, args), '\n'))
}

func hookResponse(in io.Reader, provider, event string, args []string) []byte {
	empty := []byte("{}")
	switch provider {
	case "antigravity":
		switch event {
		case "pre-tool-use", "pre-invocation", "stop":
		default:
			return empty
		}
	case "codex":
		switch event {
		case "user-prompt-submit", "stop":
		default:
			return empty
		}
	default:
		return empty
	}

	flags := flag.NewFlagSet("hook", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	home := flags.String("home", "", "AgentBridge home directory override")
	codexHome := flags.String("codex-home", "", "Codex home directory override")
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return empty
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	type bodyResult struct {
		raw []byte
		err error
	}
	body := make(chan bodyResult, 1)
	go func() {
		raw, err := io.ReadAll(io.LimitReader(in, (4<<20)+1))
		body <- bodyResult{raw, err}
	}()
	var raw []byte
	select {
	case <-ctx.Done():
		return empty
	case result := <-body:
		if result.err != nil || len(result.raw) > 4<<20 {
			return empty
		}
		raw = result.raw
	}

	switch provider {
	case "antigravity":
		var input antigravity.HookInput
		if json.Unmarshal(raw, &input) != nil || input.ConversationID == "" {
			return empty
		}
		if (event == "pre-tool-use" && !api.IsBridgeToolCall(input.ToolCall.Name, input.ToolCall.Args)) ||
			(event == "pre-invocation" && !input.IsInitialInvocation()) ||
			(event == "stop" && !input.IsCollectibleStop()) {
			return empty
		}
		service, err := openLocalService(ctx, *home, *codexHome, "")
		if err != nil {
			return empty
		}
		reply := service.HandleAntigravityHook(ctx, event, input)
		encoded, err := json.Marshal(reply)
		if err != nil {
			return empty
		}
		return encoded

	case "codex":
		var input codex.HookInput
		if json.Unmarshal(raw, &input) != nil || input.SessionID == "" {
			return empty
		}
		if event == "stop" && input.StopHookActive {
			return empty
		}
		service, err := openLocalService(ctx, *home, *codexHome, "")
		if err != nil {
			return empty
		}
		reply := service.HandleCodexHook(ctx, event, input)
		encoded, err := json.Marshal(reply)
		if err != nil {
			return empty
		}
		return encoded
	}
	return empty
}
