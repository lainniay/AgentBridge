package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lainniay/AgentBridge/internal/mcp"
)

func control(command string, args []string, out, stderr io.Writer) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	home := flags.String("home", "", "AgentBridge home directory override")
	codexHome := flags.String("codex-home", "", "Codex home directory override")

	var result any
	switch command {
	case "status":
		workspace := flags.String("workspace", cwd, "workspace path")
		if err := flags.Parse(args); err != nil {
			return err
		}
		if flags.NArg() > 0 {
			return fmt.Errorf("unexpected %s arguments", command)
		}
		ws := ""
		if strings.TrimSpace(*workspace) != "" {
			ws, err = filepath.Abs(*workspace)
			if err != nil {
				return err
			}
		}
		service, err := openLocalService(context.Background(), *home, *codexHome, ws)
		if err != nil {
			return err
		}
		rooms, err := service.Rooms(ws)
		if err != nil {
			return err
		}
		result = map[string]any{"rooms": rooms}

	case "link":
		workspace := flags.String("workspace", cwd, "workspace path")
		agyID := flags.String("antigravity", "", "Antigravity conversation ID")
		codexID := flags.String("codex", "", "Codex session ID")
		roomID := flags.String("room", "", "existing room ID for late join")
		backfill := flags.Int("backfill-turns", 0, "history turns to import per session")
		latest := flags.Bool("latest", false, "bind the latest available Antigravity and Codex sessions")
		if err := flags.Parse(args); err != nil {
			return err
		}
		if flags.NArg() > 0 {
			return fmt.Errorf("unexpected %s arguments", command)
		}
		if *backfill < 0 {
			return errors.New("--backfill-turns must be nonnegative")
		}
		if *latest && (*agyID != "" || *codexID != "" || *roomID != "") {
			return errors.New("--latest cannot be combined with --antigravity, --codex, or --room")
		}
		if !*latest && *agyID == "" && *codexID == "" {
			return errors.New("link requires --antigravity, --codex, or --latest")
		}
		abs, err := filepath.Abs(*workspace)
		if err != nil {
			return err
		}
		service, err := openLocalService(context.Background(), *home, *codexHome, abs)
		if err != nil {
			return err
		}
		room, err := service.Bind(context.Background(), abs, *roomID, *latest, *backfill, *agyID, *codexID)
		if err != nil {
			return err
		}
		result = room

	case "unlink":
		roomID := flags.String("room", "", "room ID or unique prefix")
		participantID := flags.String("participant", "", "optional participant ID or unique prefix")
		all := flags.Bool("all", false, "detach all rooms (filtered by --workspace if set)")
		workspace := flags.String("workspace", "", "optional workspace filter for --all")
		if err := flags.Parse(args); err != nil {
			return err
		}
		if flags.NArg() > 0 {
			return fmt.Errorf("unexpected %s arguments", command)
		}
		service, err := openLocalService(context.Background(), *home, *codexHome, "")
		if err != nil {
			return err
		}
		if *all {
			rooms, err := service.Rooms(*workspace)
			if err != nil {
				return err
			}
			detached := make([]string, 0, len(rooms))
			for _, r := range rooms {
				if _, err := service.DetachRoom(r.ID); err != nil {
					return err
				}
				detached = append(detached, r.ID)
			}
			result = map[string]any{"detached_rooms": detached}
			break
		}
		if *roomID == "" {
			return errors.New("unlink requires --room or --all")
		}
		if *participantID == "" {
			removed, err := service.DetachRoom(*roomID)
			if err != nil {
				return err
			}
			result = map[string]any{"detached_room": removed.ID}
		} else {
			if err := service.DetachParticipant(*roomID, *participantID); err != nil {
				return err
			}
			result = map[string]bool{"detached": true}
		}

	case "prune":
		workspace := flags.String("workspace", "", "optional workspace filter")
		if err := flags.Parse(args); err != nil {
			return err
		}
		if flags.NArg() > 0 {
			return fmt.Errorf("unexpected %s arguments", command)
		}
		service, err := openLocalService(context.Background(), *home, *codexHome, "")
		if err != nil {
			return err
		}
		pruned, err := service.PruneRooms(*workspace)
		if err != nil {
			return err
		}
		ids := make([]string, 0, len(pruned))
		for _, r := range pruned {
			ids = append(ids, r.ID)
		}
		result = map[string]any{"pruned": ids}

	case "peek":
		workspace := flags.String("workspace", cwd, "workspace path")
		provider := flags.String("provider", "", "target provider (codex or antigravity)")
		sessionID := flags.String("session", "list", "session ID, 'latest', or 'list'")
		turns := flags.Int("turns", 3, "recent turns to read")
		if err := flags.Parse(args); err != nil {
			return err
		}
		if flags.NArg() > 0 {
			return fmt.Errorf("unexpected %s arguments", command)
		}
		if *turns < 0 {
			return errors.New("--turns must be nonnegative")
		}
		abs, err := filepath.Abs(*workspace)
		if err != nil {
			return err
		}
		service, err := openLocalService(context.Background(), *home, *codexHome, abs)
		if err != nil {
			return err
		}
		peekRes, err := service.Peek(context.Background(), mcp.PeekRequest{
			Provider:  *provider,
			SessionID: *sessionID,
			Turns:     *turns,
			Workspace: abs,
		})
		if err != nil {
			return err
		}
		result = peekRes
	}

	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	var formatted bytes.Buffer
	if err := json.Indent(&formatted, data, "", "  "); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, formatted.String())
	return err
}
