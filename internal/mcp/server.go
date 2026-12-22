package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lainniay/AgentBridge/internal/blackboard"
	"github.com/lainniay/AgentBridge/internal/hub"
)

const ProtocolVersion = "2025-11-25"
const DefaultReadMaxChars = 24000
const indexPreviewRunes = 120
const requestIDPattern = `^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`

var requestID = regexp.MustCompile(requestIDPattern)

type Server struct {
	Hub        *hub.Hub
	Workspace  string
	Manager    Manager
	BeforeRead func(ctx context.Context, roomID, participantID string)
}

type CallContext struct {
	ProtocolVersion string
	Provider        string
	SessionID       string
	Workspace       string
	RequireSession  bool
}

type Manager interface {
	Manage(context.Context, ManageRequest) (any, error)
}

type Peeker interface {
	Peek(context.Context, PeekRequest) (any, error)
}

type PeekRequest struct {
	Provider       string `json:"provider"`
	SessionID      string `json:"session_id"`
	Turns          int    `json:"turns"`
	Workspace      string `json:"workspace"`
	HostWorkspace  string `json:"_workspace"`
	ConversationID string `json:"_conversation_id"`
	SessionIDHint  string `json:"_session_id"`
	ThreadID       string `json:"_thread_id"`
	QueryProvider  string `json:"-"`
	QuerySession   string `json:"-"`
	QueryWorkspace string `json:"-"`
}

type ManageRequest struct {
	Action         string `json:"action"`
	TargetProvider string `json:"target_provider"`
	TargetSession  string `json:"target_session_id"`
	BackfillTurns  int    `json:"backfill_turns"`
	Workspace      string `json:"workspace"`
	CallerSession  string `json:"caller_session_id"`
	RequestID      string `json:"request_id"`
	HostWorkspace  string `json:"_workspace"`
	ConversationID string `json:"_conversation_id"`
	SessionID      string `json:"_session_id"`
	ThreadID       string `json:"_thread_id"`
	QueryProvider  string `json:"-"`
	QuerySession   string `json:"-"`
	QueryWorkspace string `json:"-"`
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (s Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if version := r.Header.Get("MCP-Protocol-Version"); version != "" && !supported(version) {
		reply(w, http.StatusBadRequest, nil, nil, &rpcError{-32600, "Unsupported MCP protocol version"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	if err != nil || !json.Valid(body) {
		reply(w, http.StatusBadRequest, nil, nil, &rpcError{-32700, "Invalid JSON"})
		return
	}
	meta := callContextFromQuery(r.URL.Query(), r.Header.Get("MCP-Protocol-Version"))
	resp, hasResp, status := s.process(r.Context(), meta, body)
	if status == http.StatusBadRequest {
		reply(w, http.StatusBadRequest, resp.ID, nil, resp.Error)
		return
	}
	if !hasResp {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	reply(w, http.StatusOK, resp.ID, resp.Result, resp.Error)
}

func callContextFromQuery(q url.Values, version string) CallContext {
	return CallContext{
		ProtocolVersion: version,
		Provider:        q.Get("provider"),
		SessionID:       q.Get("session_id"),
		Workspace:       q.Get("workspace"),
		RequireSession:  q.Get("require_session") == "true",
	}
}

// HandleMessage processes a single JSON-RPC 2.0 request/notification in-process
// without HTTP overhead (used by mcp-stdio).
func (s Server) HandleMessage(ctx context.Context, meta CallContext, body []byte) ([]byte, bool, string) {
	if !json.Valid(body) {
		raw, _ := json.Marshal(response{JSONRPC: "2.0", Error: &rpcError{-32700, "Invalid JSON"}})
		return raw, true, meta.ProtocolVersion
	}
	resp, hasResp, _ := s.process(ctx, meta, body)
	if !hasResp {
		return nil, false, meta.ProtocolVersion
	}
	version := meta.ProtocolVersion
	if m, ok := resp.Result.(map[string]any); ok {
		if pv, ok := m["protocolVersion"].(string); ok && pv != "" {
			version = pv
		}
	}
	raw, _ := json.Marshal(resp)
	return raw, true, version
}

func (s Server) process(ctx context.Context, meta CallContext, body []byte) (response, bool, int) {
	var req request
	if json.Unmarshal(body, &req) != nil || req.JSONRPC != "2.0" || !validID(req.ID) ||
		(req.Method == "" && (len(req.ID) == 0 || (len(req.Result) == 0) == (len(req.Error) == 0))) ||
		(req.Method != "" && (len(req.Result) != 0 || len(req.Error) != 0)) {
		return response{JSONRPC: "2.0", Error: &rpcError{-32600, "Invalid Request"}}, true, http.StatusBadRequest
	}
	if len(req.ID) == 0 || req.Method == "" {
		return response{}, false, http.StatusAccepted
	}
	result, rpcErr := s.dispatch(ctx, meta, req)
	return response{JSONRPC: "2.0", ID: req.ID, Result: result, Error: rpcErr}, true, http.StatusOK
}

func validID(id json.RawMessage) bool {
	id = bytes.TrimSpace(id)
	if len(id) == 0 {
		return true
	}
	return id[0] == '"' || id[0] == '-' || id[0] >= '0' && id[0] <= '9'
}

func supported(version string) bool {
	switch version {
	case ProtocolVersion, "2025-06-18", "2025-03-26":
		return true
	}
	return false
}

func reply(w http.ResponseWriter, status int, id json.RawMessage, result any, err *rpcError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(response{JSONRPC: "2.0", ID: id, Result: result, Error: err})
}

func (s Server) dispatch(ctx context.Context, meta CallContext, req request) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if !objectParams(req.Params, &params) {
			return nil, &rpcError{-32602, "Invalid initialize parameters"}
		}
		if !supported(params.ProtocolVersion) {
			params.ProtocolVersion = ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": params.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]string{"name": "AgentBridge", "version": "0.2.0"},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": s.tools()}, nil
	case "tools/call":
		return s.call(ctx, meta, req.Params)
	default:
		return nil, &rpcError{-32601, "Method not found"}
	}
}

func objectParams(raw json.RawMessage, target any) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || raw[0] == '{' && json.Unmarshal(raw, target) == nil
}

func (s Server) tools() []map[string]any {
	schema := func(properties map[string]any) map[string]any {
		// Hidden routing parameters may be added by the host after the tool call.
		return map[string]any{"type": "object", "properties": properties}
	}
	readOnlyAnnotations := func(idempotent bool) map[string]any {
		return map[string]any{
			"readOnlyHint":    true,
			"destructiveHint": false,
			"idempotentHint":  idempotent,
			"openWorldHint":   false,
		}
	}
	result := []map[string]any{
		{
			"name":        "bridge_status",
			"description": "Check room binding status, connected peers, and unread peer message counts.",
			"inputSchema": schema(map[string]any{}),
			"annotations": readOnlyAnnotations(true),
		},
		{
			"name":        "bridge_read",
			"description": "Read shared blackboard messages. Default mode='diff' returns unread peer messages and advances your read cursor. Use mode='index' for a compact table of contents, mode='full' with limit/after_seq/before_seq to browse history, or mode='path' for the Markdown file path.",
			"inputSchema": schema(map[string]any{
				"mode":       map[string]any{"type": "string", "enum": []string{"diff", "full", "index", "path"}, "default": "diff", "description": "diff (default: unread peer messages), full (room history), index (compact metadata & preview), or path (Markdown file path)"},
				"limit":      map[string]any{"type": "integer", "minimum": 1, "description": "Maximum number of entries to return"},
				"max_chars":  map[string]any{"type": "integer", "minimum": 1, "description": "Character budget for diff/full responses (default 24000; always returns at least one entry)"},
				"peek":       map[string]any{"type": "boolean", "default": false, "description": "When true in diff mode, do not advance your read cursor"},
				"after_seq":  map[string]any{"type": "integer", "minimum": 1, "description": "In full/index mode, return entries with seq > after_seq"},
				"before_seq": map[string]any{"type": "integer", "minimum": 1, "description": "In full/index mode, return entries with seq < before_seq"},
			}),
			"annotations": readOnlyAnnotations(false),
		},
	}
	if s.Manager != nil {
		input := schema(map[string]any{
			"action":            map[string]any{"type": "string", "enum": []string{"list", "bind", "unbind"}, "description": "list: show peers; bind: connect to target_session_id; unbind: leave current room"},
			"target_provider":   map[string]any{"type": "string", "description": "Peer provider name, e.g. codex or antigravity"},
			"target_session_id": map[string]any{"type": "string", "description": "Peer session ID to bind, or 'latest' for the most recently active unbound peer"},
			"backfill_turns":    map[string]any{"type": "integer", "minimum": 0, "default": 0, "description": "Recent turns per session to backfill on bind (default 0)"},
			"workspace":         map[string]any{"type": "string", "description": "Optional workspace path override"},
			"caller_session_id": map[string]any{"type": "string", "description": "Calling session's own native ID from host env (never the peer ID)"},
			"request_id":        map[string]any{"type": "string", "description": "Fresh UUID for Codex caller matching when caller_session_id is unavailable", "pattern": requestIDPattern},
		})
		input["required"] = []string{"action"}
		result = append(result, map[string]any{
			"name":        "bridge_manage",
			"description": "Manage room bindings in the current workspace: list peers, bind this session to a peer, or unbind.",
			"inputSchema": input,
			"annotations": map[string]any{
				"readOnlyHint":    false,
				"destructiveHint": false,
				"idempotentHint":  true,
				"openWorldHint":   false,
			},
		})
		if _, ok := s.Manager.(Peeker); ok {
			result = append(result, map[string]any{
				"name":        "bridge_peek",
				"description": "Statelessly list or read recent turns from another session in the current workspace without binding a room. Omit session_id (or pass 'list') to list candidates, or pass 'latest' or a session ID to read.",
				"inputSchema": schema(map[string]any{
					"provider":   map[string]any{"type": "string", "description": "Optional target provider ('codex' or 'antigravity'); defaults to peer provider"},
					"session_id": map[string]any{"type": "string", "description": "Session ID to read, 'latest' for most recently active, or omit/'list' to list workspace sessions"},
					"turns":      map[string]any{"type": "integer", "minimum": 1, "maximum": 20, "default": 3, "description": "Recent turns to read (default 3, max 20)"},
					"workspace":  map[string]any{"type": "string", "description": "Optional workspace path override"},
				}),
				"annotations": readOnlyAnnotations(true),
			})
		}
	}
	return result
}

type readEntry struct {
	Seq          uint64              `json:"seq"`
	TS           time.Time           `json:"ts"`
	Provider     string              `json:"provider"`
	Role         string              `json:"role"`
	Content      string              `json:"content"`
	FilesTouched []string            `json:"files_touched,omitempty"`
	Handoff      *blackboard.Handoff `json:"handoff,omitempty"`
	Aborted      bool                `json:"aborted,omitempty"`
}

func compactEntries(entries []blackboard.Entry) []readEntry {
	out := make([]readEntry, len(entries))
	for i, e := range entries {
		out[i] = readEntry{
			Seq:          e.Seq,
			TS:           e.TS,
			Provider:     e.Provider,
			Role:         e.Role,
			Content:      e.Content,
			FilesTouched: e.FilesTouched,
			Handoff:      e.Handoff,
			Aborted:      e.Aborted,
		}
	}
	return out
}

type indexEntry struct {
	Seq          uint64    `json:"seq"`
	TS           time.Time `json:"ts"`
	Provider     string    `json:"provider"`
	Role         string    `json:"role"`
	Chars        int       `json:"chars"`
	Preview      string    `json:"preview"`
	FilesTouched []string  `json:"files_touched,omitempty"`
	Aborted      bool      `json:"aborted,omitempty"`
}

func compactIndexEntries(entries []blackboard.Entry) []indexEntry {
	out := make([]indexEntry, len(entries))
	for i, e := range entries {
		out[i] = indexEntry{
			Seq:          e.Seq,
			TS:           e.TS,
			Provider:     e.Provider,
			Role:         e.Role,
			Chars:        utf8.RuneCountInString(e.Content),
			Preview:      previewText(e.Content, indexPreviewRunes),
			FilesTouched: e.FilesTouched,
			Aborted:      e.Aborted,
		}
	}
	return out
}

func previewText(content string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(content), " ")
	runes := []rune(collapsed)
	if len(runes) <= maxRunes {
		return collapsed
	}
	return string(runes[:maxRunes]) + "..."
}

func (s Server) call(ctx context.Context, meta CallContext, raw json.RawMessage) (any, *rpcError) {
	var call struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if !objectParams(raw, &call) {
		return nil, &rpcError{-32602, "Invalid parameters"}
	}
	if call.Name == "bridge_manage" && s.Manager != nil {
		return s.manage(ctx, meta, call.Arguments)
	}
	if call.Name == "bridge_peek" && s.Manager != nil {
		if peeker, ok := s.Manager.(Peeker); ok {
			return s.peek(ctx, meta, peeker, call.Arguments)
		}
	}
	if call.Name != "bridge_status" && call.Name != "bridge_read" {
		return nil, &rpcError{-32602, "Unknown tool or invalid parameters"}
	}
	var args struct {
		ConversationID string `json:"_conversation_id"`
		SessionID      string `json:"_session_id"`
		ThreadID       string `json:"_thread_id"`
		Mode           string `json:"mode"`
		Limit          *int   `json:"limit"`
		MaxChars       *int   `json:"max_chars"`
		Peek           bool   `json:"peek"`
		AfterSeq       *int64 `json:"after_seq"`
		BeforeSeq      *int64 `json:"before_seq"`
	}
	if !objectParams(call.Arguments, &args) {
		return nil, &rpcError{-32602, "Invalid tool arguments"}
	}
	opts := hub.ReadOptions{Mode: args.Mode, Peek: args.Peek}
	if call.Name == "bridge_read" {
		if args.Limit != nil {
			if *args.Limit < 1 {
				return nil, &rpcError{-32602, "limit must be positive"}
			}
			opts.Limit = *args.Limit
		}
		if args.MaxChars != nil {
			if *args.MaxChars < 1 {
				return nil, &rpcError{-32602, "max_chars must be positive"}
			}
			opts.MaxChars = *args.MaxChars
		} else if args.Mode == "" || args.Mode == "diff" || args.Mode == "full" {
			opts.MaxChars = DefaultReadMaxChars
		}
		if args.AfterSeq != nil {
			if *args.AfterSeq < 1 {
				return nil, &rpcError{-32602, "after_seq must be positive"}
			}
			opts.AfterSeq = uint64(*args.AfterSeq)
		}
		if args.BeforeSeq != nil {
			if *args.BeforeSeq < 1 {
				return nil, &rpcError{-32602, "before_seq must be positive"}
			}
			opts.BeforeSeq = uint64(*args.BeforeSeq)
		}
		switch args.Mode {
		case "", "diff", "full", "index", "path":
		default:
			return nil, &rpcError{-32602, "Invalid read mode"}
		}
	}
	provider, session, workspace := meta.Provider, meta.SessionID, meta.Workspace
	switch {
	case args.ConversationID != "":
		provider, session, workspace = "antigravity", args.ConversationID, ""
	case args.ThreadID != "":
		provider, session, workspace = "codex", args.ThreadID, ""
	case args.SessionID != "":
		provider, session, workspace = "", args.SessionID, ""
	case session == "" && workspace == "":
		workspace = s.Workspace
	}
	// Workspace-less fallback is allowed only for a concrete session identity.
	if session == "" && (workspace == "" || meta.RequireSession) {
		return toolResult(hub.Status{}, nil), nil
	}
	room, participant, ok := s.Hub.Resolve(workspace, provider, session)
	if !ok {
		return toolResult(hub.Status{}, nil), nil
	}
	if s.BeforeRead != nil {
		s.BeforeRead(ctx, room.ID, participant.ID)
	}
	if call.Name == "bridge_status" {
		status, err := s.Hub.Status(room.ID, participant.ID)
		return toolResult(status, err), nil
	}
	result, err := s.Hub.Read(room.ID, participant.ID, opts)
	if err != nil || !result.Bound {
		return toolResult(result, err), nil
	}
	if opts.Mode == "path" {
		return toolResult(map[string]any{
			"bound":      true,
			"room_id":    result.RoomID,
			"path":       result.Path,
			"latest_seq": result.LatestSeq,
		}, nil), nil
	}
	if opts.Mode == "index" {
		return toolResult(map[string]any{
			"bound":      true,
			"room_id":    result.RoomID,
			"cursor":     result.Cursor,
			"latest_seq": result.LatestSeq,
			"has_more":   result.HasMore,
			"entries":    compactIndexEntries(result.Entries),
		}, nil), nil
	}
	return toolResult(map[string]any{
		"bound":      true,
		"room_id":    result.RoomID,
		"cursor":     result.Cursor,
		"latest_seq": result.LatestSeq,
		"has_more":   result.HasMore,
		"entries":    compactEntries(result.Entries),
	}, nil), nil
}

func (s Server) peek(ctx context.Context, meta CallContext, peeker Peeker, raw json.RawMessage) (any, *rpcError) {
	var args PeekRequest
	if !objectParams(raw, &args) || args.Turns < 0 {
		return nil, &rpcError{-32602, "Invalid peek arguments"}
	}
	args.QueryWorkspace, args.QueryProvider, args.QuerySession = meta.Workspace, meta.Provider, meta.SessionID
	value, err := peeker.Peek(ctx, args)
	if err != nil {
		return map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": err.Error()}}}, nil
	}
	return toolResult(value, nil), nil
}

func (s Server) manage(ctx context.Context, meta CallContext, raw json.RawMessage) (any, *rpcError) {
	var args ManageRequest
	if !objectParams(raw, &args) || args.BackfillTurns < 0 ||
		(args.RequestID != "" && !requestID.MatchString(args.RequestID)) {
		return nil, &rpcError{-32602, "Invalid management arguments"}
	}
	switch args.Action {
	case "list", "unbind":
	case "bind":
		if args.TargetSession == "" {
			return nil, &rpcError{-32602, "target_session_id is required for bind"}
		}
	default:
		return nil, &rpcError{-32602, "action must be list, bind, or unbind"}
	}
	args.QueryWorkspace, args.QueryProvider, args.QuerySession = meta.Workspace, meta.Provider, meta.SessionID
	value, err := s.Manager.Manage(ctx, args)
	if err != nil {
		return map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": err.Error()}}}, nil
	}
	return toolResult(value, nil), nil
}

func toolResult(value any, err error) map[string]any {
	if errors.Is(err, hub.ErrRoomNotFound) || errors.Is(err, hub.ErrParticipantNotFound) {
		value, err = hub.Status{}, nil
	}
	if err != nil {
		return map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": "Could not access the blackboard."}}}
	}
	payload, _ := json.Marshal(value)
	return map[string]any{
		"content":           []map[string]string{{"type": "text", "text": string(payload)}},
		"structuredContent": value,
	}
}
