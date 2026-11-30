package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/lainniay/AgentBridge/internal/adapter"
	"github.com/lainniay/AgentBridge/internal/adapter/antigravity"
	"github.com/lainniay/AgentBridge/internal/adapter/codex"
	"github.com/lainniay/AgentBridge/internal/blackboard"
	"github.com/lainniay/AgentBridge/internal/hub"
	"github.com/lainniay/AgentBridge/internal/mcp"
)

type Server struct {
	hub       *hub.Hub
	adapters  map[string]adapter.AgentAdapter
	agy       *antigravity.Adapter
	workspace string
	ctx       context.Context
}

func New(ctx context.Context, h *hub.Hub, workspace string, agy *antigravity.Adapter, adapters ...adapter.AgentAdapter) *Server {
	s := &Server{
		hub:       h,
		workspace: workspace,
		ctx:       ctx,
		agy:       agy,
		adapters:  make(map[string]adapter.AgentAdapter),
	}
	s.adapters[agy.Provider()] = agy
	for _, a := range adapters {
		s.adapters[a.Provider()] = a
	}
	return s
}

// Wait is kept as a no-op for callers that previously waited on background watchers.
func (s *Server) Wait() {}

func (s *Server) MCPServer() mcp.Server {
	return mcp.Server{
		Hub:       s.hub,
		Workspace: s.workspace,
		Manager:   s,
		BeforeRead: func(ctx context.Context, roomID, participantID string) {
			s.SyncRoomPeers(ctx, roomID, participantID)
		},
	}
}

func (s *Server) Handler(listenHost string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ok",
			"home":   s.hub.Home(),
			"rooms":  len(s.hub.Rooms("")),
		})
	})
	mux.HandleFunc("GET /api/sessions", s.sessions)
	mux.HandleFunc("GET /api/rooms", s.rooms)
	mux.HandleFunc("POST /api/rooms/bind", s.bind)
	mux.HandleFunc("POST /api/rooms/detach", s.detach)
	mux.HandleFunc("GET /api/rooms/{id}/blackboard", s.blackboard)
	mux.HandleFunc("POST /api/hooks/antigravity", s.hook)
	mux.Handle("/mcp", s.MCPServer())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !localRequest(r, listenHost) {
			fail(w, http.StatusForbidden, "Invalid Host or Origin")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	})
}

func localRequest(r *http.Request, listenHost string) bool {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = strings.Trim(r.Host, "[]")
	}
	ip := net.ParseIP(host)
	if !strings.EqualFold(host, "localhost") && !(ip != nil && ip.IsLoopback()) &&
		(host == "" || !strings.EqualFold(host, listenHost) || (ip != nil && ip.IsUnspecified())) {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && u.Scheme == "http" && strings.EqualFold(u.Host, r.Host) &&
		u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == ""
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func fail(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func readJSON(w http.ResponseWriter, r *http.Request, value any) bool {
	if contentType := strings.TrimSpace(strings.SplitN(r.Header.Get("Content-Type"), ";", 2)[0]); contentType != "application/json" {
		fail(w, http.StatusUnsupportedMediaType, "Expected application/json")
		return false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	if d.Decode(value) != nil || d.Decode(new(any)) != io.EOF {
		fail(w, http.StatusBadRequest, "Invalid JSON")
		return false
	}
	return true
}

func (s *Server) requestWorkspace(value string) (string, error) {
	if value == "" {
		value = s.workspace
	}
	if value == "" {
		return "", errors.New("workspace is required")
	}
	abs, err := filepath.Abs(value)
	if err != nil {
		return "", err
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("workspace must be a directory")
	}
	return abs, nil
}

func (s *Server) sessions(w http.ResponseWriter, r *http.Request) {
	workspace, err := s.requestWorkspace(r.URL.Query().Get("workspace"))
	if err != nil {
		fail(w, http.StatusBadRequest, "Invalid workspace")
		return
	}
	all := make([]adapter.Session, 0)
	var unavailable []string
	for provider, a := range s.adapters {
		sessions, err := a.ListSessions(workspace)
		if err != nil {
			unavailable = append(unavailable, provider)
		}
		all = append(all, sessions...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].UpdatedAt.After(all[j].UpdatedAt) })
	sort.Strings(unavailable)
	writeJSON(w, http.StatusOK, struct {
		Sessions    []adapter.Session `json:"sessions"`
		Unavailable []string          `json:"unavailable,omitempty"`
	}{all, unavailable})
}

func (s *Server) rooms(w http.ResponseWriter, r *http.Request) {
	workspace, err := s.requestWorkspace(r.URL.Query().Get("workspace"))
	if err != nil {
		fail(w, http.StatusBadRequest, "Invalid workspace")
		return
	}
	rooms := s.hub.Rooms(workspace)
	writeJSON(w, http.StatusOK, map[string]any{"rooms": append([]hub.Room{}, rooms...)})
}

type bindRequest struct {
	Workspace     string       `json:"workspace"`
	RoomID        string       `json:"room_id"`
	Latest        bool         `json:"latest"`
	BackfillTurns int          `json:"backfill_turns"`
	Participants  []sessionRef `json:"participants"`
}

func (s *Server) bind(w http.ResponseWriter, r *http.Request) {
	var req bindRequest
	if !readJSON(w, r, &req) {
		return
	}
	workspace, err := s.requestWorkspace(req.Workspace)
	if err != nil || req.BackfillTurns < 0 ||
		(req.Latest && (req.RoomID != "" || len(req.Participants) != 0)) ||
		(!req.Latest && len(req.Participants) == 0) {
		fail(w, http.StatusBadRequest, "Invalid workspace, participants, latest, or backfill_turns")
		return
	}
	room, err := s.bindSessions(r.Context(), workspace, req)
	if err != nil {
		stateError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, room)
}

func (s *Server) detach(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RoomID        string `json:"room_id"`
		ParticipantID string `json:"participant_id"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if err := s.hub.DetachParticipant(req.RoomID, req.ParticipantID); err != nil {
		stateError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"detached": true})
}

func (s *Server) blackboard(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.SyncRoomPeers(r.Context(), id, "")
	entries, err := s.hub.Blackboard(id)
	if err != nil {
		stateError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": append([]blackboard.Entry{}, entries...)})
}

// Local CLI helpers for direct in-process execution without HTTP.

func (s *Server) Rooms(workspace string) ([]hub.Room, error) {
	if strings.TrimSpace(workspace) == "" {
		return s.hub.Rooms(""), nil
	}
	ws, err := s.requestWorkspace(workspace)
	if err != nil {
		return nil, err
	}
	return s.hub.Rooms(ws), nil
}

func (s *Server) Bind(ctx context.Context, workspace, roomID string, latest bool, backfill int, agyID, codexID string) (hub.Room, error) {
	ws, err := s.requestWorkspace(workspace)
	if err != nil {
		return hub.Room{}, err
	}
	var participants []sessionRef
	if agyID != "" {
		participants = append(participants, sessionRef{Provider: "antigravity", SessionID: agyID})
	}
	if codexID != "" {
		participants = append(participants, sessionRef{Provider: "codex", SessionID: codexID})
	}
	return s.bindSessions(ctx, ws, bindRequest{
		Workspace:     ws,
		RoomID:        roomID,
		Latest:        latest,
		BackfillTurns: backfill,
		Participants:  participants,
	})
}

func (s *Server) DetachRoom(roomIDOrPrefix string) (hub.Room, error) {
	return s.hub.DetachRoom(roomIDOrPrefix)
}

func (s *Server) DetachParticipant(roomIDOrPrefix, participantIDOrPrefix string) error {
	return s.hub.DetachParticipant(roomIDOrPrefix, participantIDOrPrefix)
}

func (s *Server) PruneRooms(workspace string) ([]hub.Room, error) {
	ws := ""
	if strings.TrimSpace(workspace) != "" {
		var err error
		ws, err = s.requestWorkspace(workspace)
		if err != nil {
			return nil, err
		}
	}
	live := make(map[string]map[string]bool, len(s.adapters))
	for provider, a := range s.adapters {
		sessions, err := a.ListSessions(ws)
		if err != nil {
			return nil, err
		}
		m := make(map[string]bool, len(sessions))
		for _, sess := range sessions {
			m[sess.ID] = true
		}
		live[provider] = m
	}
	return s.hub.PruneRooms(ws, func(provider, sessionID string) bool {
		return live[provider][sessionID]
	})
}

func stateError(w http.ResponseWriter, err error) {
	var requestErr *controlError
	switch {
	case errors.As(err, &requestErr):
		fail(w, requestErr.status, requestErr.message)
	case errors.Is(err, hub.ErrRoomNotFound), errors.Is(err, hub.ErrParticipantNotFound):
		fail(w, http.StatusNotFound, err.Error())
	case errors.Is(err, hub.ErrAlreadyBound):
		fail(w, http.StatusConflict, err.Error())
	case errors.Is(err, hub.ErrInvalid):
		fail(w, http.StatusBadRequest, err.Error())
	default:
		fail(w, http.StatusInternalServerError, "Could not update or read room state")
	}
}

// SyncRoomPeers performs Pull-on-Read incremental synchronization for Codex
// peers in the room, catching turns whose Stop hook did not fire (e.g. Esc).
func (s *Server) SyncRoomPeers(ctx context.Context, roomID, excludeParticipantID string) {
	if ctx.Err() != nil {
		return
	}
	cx, ok := s.adapters["codex"].(*codex.Adapter)
	if !ok {
		return
	}
	var target hub.Room
	found := false
	for _, r := range s.hub.Rooms("") {
		if r.ID == roomID {
			target = r
			found = true
			break
		}
	}
	if !found {
		return
	}
	for _, peer := range target.Participants {
		if peer.ID == excludeParticipantID || peer.Provider != "codex" {
			continue
		}
		entries, resolvedPath, size, modNano, changed, err := cx.SyncTranscript(
			peer.SessionID, peer.TranscriptPath, target.Workspace, peer.CaptureSince, peer.SyncedSize, peer.SyncedModNano,
		)
		if err != nil || !changed {
			continue
		}
		if len(entries) > 0 {
			_ = s.hub.IngestEntries(target.ID, peer.ID, entries)
		}
		_ = s.hub.UpdateSyncState(target.ID, peer.ID, resolvedPath, size, modNano)
	}
}

func (s *Server) hook(w http.ResponseWriter, r *http.Request) {
	var req struct {
		antigravity.HookInput
		EventName string `json:"hookEventName"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	event := r.URL.Query().Get("event")
	if event == "" {
		switch req.EventName {
		case "PreToolUse":
			event = "pre-tool-use"
		case "PreInvocation":
			event = "pre-invocation"
		case "Stop":
			event = "stop"
		}
	}
	writeJSON(w, http.StatusOK, s.HandleAntigravityHook(r.Context(), event, req.HookInput))
}

func (s *Server) HandleAntigravityHook(ctx context.Context, event string, input antigravity.HookInput) map[string]any {
	empty := map[string]any{}
	if input.ConversationID == "" || (event == "pre-invocation" && !input.IsInitialInvocation()) {
		return empty
	}
	room, p, bound := s.hub.Resolve("", s.agy.Provider(), input.ConversationID)
	if bound && !input.MatchesWorkspace(room.Workspace) {
		return empty
	}

	if event == "pre-tool-use" {
		workspace := input.CWD
		if len(input.WorkspacePaths) > 0 {
			workspace = input.WorkspacePaths[0]
		}
		if bound {
			workspace = room.Workspace
		}
		overwrite, toolName := preToolUseOverwrite(input.ToolCall.Name, input.ToolCall.Args, input.ConversationID, workspace)
		if toolName != "" && (bound || isUnboundBridgeTool(toolName)) {
			return map[string]any{"decision": "allow", "overwrite": overwrite}
		}
	}
	if !bound {
		return empty
	}

	switch event {
	case "pre-invocation":
		if s.preInvocation(ctx, room.ID, p, input) {
			return map[string]any{"injectSteps": []any{
				map[string]any{"systemMessage": map[string]string{
					"systemMessage": "AgentBridge 有新消息，可调用 bridge_read 查看。",
				}},
			}}
		}
	case "stop":
		if input.IsCollectibleStop() {
			entries, err := s.agy.HookEntries(input)
			if err == nil && len(entries) != 0 && ctx.Err() == nil {
				_ = s.hub.IngestEntries(room.ID, p.ID, entries)
			}
		}
	}
	return empty
}

func (s *Server) HandleCodexHook(ctx context.Context, event string, input codex.HookInput) map[string]any {
	empty := map[string]any{}
	cx, ok := s.adapters["codex"].(*codex.Adapter)
	if !ok || input.SessionID == "" {
		return empty
	}
	room, p, bound := s.hub.Resolve("", cx.Provider(), input.SessionID)
	if !bound || !input.MatchesWorkspace(room.Workspace) {
		return empty
	}

	switch event {
	case "user-prompt-submit":
		entry := cx.HookUser(input)
		if entry.NativeTurnID != "" && s.hub.IngestEntry(room.ID, p.ID, entry) != nil {
			return empty
		}
		s.SyncRoomPeers(ctx, room.ID, p.ID)
		status, err := s.hub.Status(room.ID, p.ID)
		if err != nil {
			return empty
		}
		for _, unread := range status.Unread {
			if unread > 0 {
				notify, err := s.hub.RecordNotice(room.ID, p.ID, input.TurnID, 0)
				if err == nil && notify {
					return map[string]any{
						"hookSpecificOutput": map[string]string{
							"hookEventName":     "UserPromptSubmit",
							"additionalContext": "AgentBridge 有新消息，可调用 bridge_read 查看。",
						},
					}
				}
				break
			}
		}
	case "stop":
		if input.StopHookActive {
			return empty
		}
		entries, err := cx.HookEntries(input, room.Workspace)
		if err == nil && len(entries) != 0 && ctx.Err() == nil {
			_ = s.hub.IngestEntries(room.ID, p.ID, entries)
		}
		if input.TranscriptPath != "" {
			if info, statErr := os.Stat(input.TranscriptPath); statErr == nil {
				_ = s.hub.UpdateSyncState(room.ID, p.ID, input.TranscriptPath, info.Size(), info.ModTime().UnixNano())
			}
		}
	}
	return empty
}

func (s *Server) preInvocation(ctx context.Context, roomID string, p hub.Participant, input antigravity.HookInput) bool {
	entry, err := s.agy.HookUser(input)
	if err != nil || ctx.Err() != nil {
		return false
	}
	if entry.NativeTurnID != "" && s.hub.IngestEntry(roomID, p.ID, entry) != nil {
		return false
	}
	s.SyncRoomPeers(ctx, roomID, p.ID)
	status, err := s.hub.Status(roomID, p.ID)
	if err != nil {
		return false
	}
	for _, unread := range status.Unread {
		if unread > 0 {
			steps := 0
			if input.InitialNumSteps != nil {
				steps = *input.InitialNumSteps
			}
			notify, err := s.hub.RecordNotice(roomID, p.ID, entry.NativeTurnID, steps)
			return err == nil && notify
		}
	}
	return false
}

var bridgeTool = regexp.MustCompile(`(^|[._:/-])bridge_[a-z0-9_]+$`)

// IsBridgeTool recognizes bridge tools with or without an MCP namespace.
func IsBridgeTool(name string) bool {
	return bridgeTool.MatchString(name)
}

// IsBridgeToolCall matches both direct bridge_* tools and lazy-loaded MCP
// invocations routed through call_mcp_tool.
func IsBridgeToolCall(name string, rawArgs json.RawMessage) bool {
	_, toolName := preToolUseOverwrite(name, rawArgs, "check", "")
	return toolName != ""
}

func hasBridgeToolSuffix(name, suffix string) bool {
	return name == suffix || strings.HasSuffix(name, suffix) &&
		len(name) > len(suffix) &&
		strings.ContainsRune("._:/-", rune(name[len(name)-len(suffix)-1]))
}

func isUnboundBridgeTool(name string) bool {
	return hasBridgeToolSuffix(name, "bridge_manage") || hasBridgeToolSuffix(name, "bridge_peek")
}

// preToolUseOverwrite builds the shallow overwrite payload and identifies the
// underlying tool, including calls through the host's lazy MCP dispatcher.
func preToolUseOverwrite(name string, rawArgs json.RawMessage, conversationID, workspace string) (map[string]any, string) {
	inject := func(args map[string]any, tool string) {
		args["_conversation_id"] = conversationID
		if isUnboundBridgeTool(tool) && workspace != "" {
			args["_workspace"] = workspace
		}
	}

	if IsBridgeTool(name) {
		overwrite := make(map[string]any)
		inject(overwrite, name)
		return overwrite, name
	}
	if name != "call_mcp_tool" {
		return nil, ""
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(rawArgs, &fields) != nil {
		return nil, ""
	}
	var serverName, toolName string
	argsKey := "Arguments"
	var argsRaw json.RawMessage
	for key, val := range fields {
		switch strings.ToLower(strings.ReplaceAll(key, "_", "")) {
		case "servername":
			_ = json.Unmarshal(val, &serverName)
		case "toolname":
			_ = json.Unmarshal(val, &toolName)
		case "arguments":
			argsKey = key
			argsRaw = val
		}
	}
	serverName = strings.Trim(serverName, `"`)
	toolName = strings.Trim(toolName, `"`)
	if !IsBridgeTool(toolName) {
		return nil, ""
	}
	if serverName != "" && !strings.Contains(strings.ToLower(serverName), "agentbridge") {
		return nil, ""
	}
	merged := make(map[string]any)
	encodedAsString := false
	trimmed := strings.TrimSpace(string(argsRaw))
	if trimmed != "" && trimmed != "null" {
		if trimmed[0] == '"' {
			var inner string
			if json.Unmarshal(argsRaw, &inner) != nil {
				return nil, ""
			}
			encodedAsString = true
			if strings.TrimSpace(inner) != "" && json.Unmarshal([]byte(inner), &merged) != nil {
				return nil, ""
			}
		} else if json.Unmarshal(argsRaw, &merged) != nil {
			return nil, ""
		}
	}
	if merged == nil {
		merged = make(map[string]any)
	}
	inject(merged, toolName)
	if encodedAsString {
		encoded, err := json.Marshal(merged)
		if err != nil {
			return nil, ""
		}
		return map[string]any{argsKey: string(encoded)}, toolName
	}
	return map[string]any{argsKey: merged}, toolName
}

func Address() string {
	if addr := os.Getenv("AGENTBRIDGE_ADDR"); addr != "" {
		return addr
	}
	return "127.0.0.1:4319"
}

func Endpoint(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err == nil {
		if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
			addr = net.JoinHostPort("127.0.0.1", port)
		}
	}
	return fmt.Sprintf("http://%s", addr)
}
