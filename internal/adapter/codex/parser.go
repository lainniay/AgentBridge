package codex

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/lainniay/AgentBridge/internal/adapter"
	"github.com/lainniay/AgentBridge/internal/blackboard"
)

const maxPlanBytes = 16 << 10

type envelope struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
	Metadata  struct {
		Inherited       bool   `json:"inherited_user_message"`
		UserOrder       *int64 `json:"user_input_order"`
		HistorySequence *int64 `json:"history_sequence"`
	} `json:"metadata"`
}

type item struct {
	Type    string          `json:"type"`
	Phase   string          `json:"phase"`
	Status  string          `json:"status"`
	Tool    string          `json:"tool"`
	Text    string          `json:"text"`
	Content json.RawMessage `json:"content"`
	Changes json.RawMessage `json:"changes"`
}

type payload struct {
	item
	Role        string          `json:"role"`
	TurnID      string          `json:"turn_id"`
	Item        item            `json:"item"`
	Message     string          `json:"message"`
	LastAgent   string          `json:"last_agent_message"`
	Name        string          `json:"name"`
	Arguments   json.RawMessage `json:"arguments"`
	Input       json.RawMessage `json:"input"`
	Attribution struct {
		TurnID      string `json:"turn_id"`
		TurnTrigger string `json:"turn_trigger"`
	} `json:"turn_attribution"`
	Context struct {
		TurnID string `json:"turn_id"`
	} `json:"internal_chat_message_metadata_passthrough"`
}

type parsedEntry struct {
	entry     blackboard.Entry
	existing  bool
	published time.Time
}

type turn struct {
	id              string
	started         bool
	userEmitted     bool
	control         bool
	bridgeManage    bool
	finalEmitted    bool
	internal        bool
	files           map[string]struct{}
	plan            string
	questions       []adapter.QuestionPrompt
	final           parsedEntry
	legacyFinal     parsedEntry
	lastCommentary  parsedEntry
}

type parser struct {
	active       string
	workspace    string
	turns        map[string]*turn
	finished     map[string]struct{}
	manageTurns  map[string]struct{}
	fileID       string
	lastRole     string
	lastUserText string
}

func newParser(path, workspace string) *parser {
	pathHash := sha256.Sum256([]byte(path))
	return &parser{
		workspace:   workspace,
		turns:       make(map[string]*turn),
		finished:    make(map[string]struct{}),
		manageTurns: make(map[string]struct{}),
		fileID:      fmt.Sprintf("%x", pathHash[:8]),
	}
}

func (p *parser) line(line []byte, offset int64, existing bool) []parsedEntry {
	var env envelope
	if json.Unmarshal(line, &env) != nil {
		return nil
	}
	switch env.Type {
	case "event_msg", "response_item", "turn_context":
	default:
		return nil
	}
	var data payload
	if json.Unmarshal(env.Payload, &data) != nil || env.Metadata.Inherited {
		return nil
	}
	kind := data.Type
	if env.Type == "turn_context" {
		if data.TurnID != "" {
			p.active = data.TurnID
		}
		return nil
	}
	if !trackEvent(env.Type, data) {
		return nil
	}
	id := data.TurnID
	if id == "" {
		id = data.Context.TurnID
	}
	if id == "" {
		id = data.Attribution.TurnID
	}
	if id == "" {
		id = p.active
	}
	if id == "" {
		id = "offset:" + p.fileID + ":" + strconvFormatInt(offset)
	}
	if _, done := p.finished[id]; done {
		return nil
	}
	t := p.turns[id]
	if t == nil {
		t = &turn{id: id}
		p.turns[id] = t
	}
	p.active = id
	ts, _ := time.Parse(time.RFC3339Nano, env.Timestamp)

	if env.Type == "event_msg" {
		switch kind {
		case "task_started", "turn_started":
			t.started = true
			t.internal = data.Attribution.TurnTrigger == "guardian_review"
		case "turn_aborted", "task_aborted":
			p.finish(id)
			p.lastRole = ""
			p.lastUserText = ""
			return t.abort(p, ts, existing)
		case "user_message":
			return t.user(p, data.Message, ts, existing)
		case "agent_message":
			if data.Phase == "commentary" {
				if strings.TrimSpace(data.Message) != "" {
					t.lastCommentary = t.entry("assistant", data.Message, ts, existing)
				}
				break
			}
			if data.Phase == "final_answer" {
				return t.recordFinal(p, data.Message, ts, existing)
			} else if strings.TrimSpace(data.Message) != "" {
				t.legacyFinal = t.entry("assistant", data.Message, ts, existing)
			}
		case "item_completed":
			switch data.Item.Type {
			case "UserMessage", "userMessage", "user_message":
				return t.user(p, messageText(data.Item.Content), ts, existing)
			case "AgentMessage", "agentMessage", "agent_message":
				if data.Item.Phase == "final_answer" {
					return t.recordFinal(p, messageText(data.Item.Content), ts, existing)
				}
				if data.Item.Phase == "commentary" {
					if text := messageText(data.Item.Content); strings.TrimSpace(text) != "" {
						t.lastCommentary = t.entry("assistant", text, ts, existing)
					}
				}
			case "McpToolCall", "mcpToolCall", "mcp_tool_call":
				if adapter.IsBridgeManageTool(data.Item.Tool) {
					t.bridgeManage = true
				}
			case "FileChange", "fileChange", "file_change":
				if data.Item.Status == "" || data.Item.Status == "completed" {
					t.addChanges(data.Item.Changes)
				}
			case "Plan", "plan", "ProposedPlan", "proposed_plan":
				text := strings.TrimSpace(data.Item.Text)
				if text == "" {
					text = strings.TrimSpace(messageText(data.Item.Content))
				}
				if text != "" {
					t.plan = text
				}
			}
		case "patch_apply_end":
			t.addChanges(data.Changes)
		case "task_complete", "turn_complete", "turn_completed":
			p.finish(id)
			return t.complete(p, data.LastAgent, ts, existing)
		}
		return nil
	}

	switch kind {
	case "message":
		switch data.Role {
		case "user":
			body := messageText(data.Content)
			// Codex persists injected workspace/developer context as user-role
			// messages in some versions. Distinguish those from human inputs.
			if env.Metadata.UserOrder == nil && (env.Metadata.HistorySequence != nil || internalContext(body)) {
				return nil
			}
			return t.user(p, body, ts, existing)
		case "assistant":
			if data.Phase == "final_answer" {
				return t.recordFinal(p, messageText(data.Content), ts, existing)
			}
			if data.Phase == "commentary" {
				if text := messageText(data.Content); strings.TrimSpace(text) != "" {
					t.lastCommentary = t.entry("assistant", text, ts, existing)
				}
			}
		}
	case "custom_tool_call", "function_call":
		t.addToolCall(data)
	}
	return nil
}

func strconvFormatInt(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := v < 0
	if neg {
		v = -v
	}
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func trackEvent(kind string, data payload) bool {
	switch kind {
	case "event_msg":
		switch data.Type {
		case "task_started", "turn_started", "task_complete", "turn_complete", "turn_completed", "turn_aborted", "task_aborted", "user_message", "agent_message", "item_completed", "patch_apply_end":
			return true
		}
	case "response_item":
		switch data.Type {
		case "message":
			return data.Role == "user" || data.Role == "assistant"
		case "custom_tool_call", "function_call":
			return data.Name == "apply_patch" || data.Name == "request_user_input" ||
				adapter.IsBridgeManageTool(data.Name) || data.Name == "exec"
		}
	}
	return false
}

func (p *parser) finish(id string) {
	p.finished[id] = struct{}{}
	delete(p.turns, id)
	if p.active == id {
		p.active = ""
	}
}

func (t *turn) entry(role, content string, ts time.Time, existing bool) parsedEntry {
	return parsedEntry{entry: blackboard.Entry{
		Provider: "codex", Role: role, Content: content, NativeTurnID: t.id, TS: ts,
	}, existing: existing, published: ts}
}

func cleanUserText(content string) string {
	content = adapter.UnescapeInlineEntities(content)
	trimmed := strings.TrimSpace(content)
	const ideHeader = "# Context from my IDE setup:"
	const reqMarker = "## My request for Codex:"
	if strings.HasPrefix(trimmed, ideHeader) {
		if idx := strings.Index(trimmed, reqMarker); idx >= 0 {
			trimmed = strings.TrimSpace(trimmed[idx+len(reqMarker):])
		}
	}
	// Trim trailing horizontal spaces before an inline [image] placeholder line.
	if before, ok := strings.CutSuffix(trimmed, "[image]"); ok {
		before = strings.TrimRight(before, " \t\r\n")
		if before == "" {
			return "[image]"
		}
		return before + "\n[image]"
	}
	return trimmed
}

func sameUserPrompt(prev, cur string) bool {
	if prev == cur {
		return true
	}
	stripImg := func(s string) string {
		s = strings.TrimSuffix(s, "[image]")
		return strings.TrimSpace(s)
	}
	return stripImg(prev) == stripImg(cur)
}

func (t *turn) user(p *parser, content string, ts time.Time, existing bool) []parsedEntry {
	cleaned := cleanUserText(content)
	if t.userEmitted || t.internal || cleaned == "" {
		return nil
	}
	if adapter.IsBridgeControlPrompt(cleaned) {
		t.userEmitted = true
		t.control = true
		return nil
	}
	if p.lastRole == "user" && sameUserPrompt(p.lastUserText, cleaned) {
		t.userEmitted = true
		return nil
	}
	t.userEmitted = true
	p.lastRole = "user"
	p.lastUserText = cleaned
	return []parsedEntry{t.entry("user", cleaned, ts, existing)}
}

func (t *turn) recordFinal(p *parser, content string, ts time.Time, existing bool) []parsedEntry {
	if t.finalEmitted || strings.TrimSpace(content) == "" {
		return nil
	}
	t.final = t.entry("assistant", content, ts, existing)
	if t.started {
		return nil
	}
	// A legacy rollout without lifecycle events can still explicitly mark
	// its final response.
	return t.complete(p, "", ts, existing)
}

func (t *turn) isBridgeManageOnly() bool {
	return t.bridgeManage && len(t.files) == 0 && strings.TrimSpace(t.plan) == "" && len(t.questions) == 0
}

func (t *turn) complete(p *parser, lastAgent string, ts time.Time, existing bool) []parsedEntry {
	if t.finalEmitted || t.internal || t.control {
		return nil
	}
	if t.isBridgeManageOnly() {
		p.manageTurns[t.id] = struct{}{}
		t.finalEmitted = true
		return nil
	}
	result := t.final
	if strings.TrimSpace(result.entry.Content) == "" {
		result = t.entry("assistant", lastAgent, ts, existing)
	}
	if strings.TrimSpace(result.entry.Content) == "" {
		result = t.legacyFinal
	}
	return t.emitAssistant(p, result, ts, existing, false)
}

func (t *turn) abort(p *parser, ts time.Time, existing bool) []parsedEntry {
	if t.finalEmitted || t.internal || t.control {
		return nil
	}
	if t.isBridgeManageOnly() {
		p.manageTurns[t.id] = struct{}{}
		t.finalEmitted = true
		return nil
	}
	result := t.final
	if strings.TrimSpace(result.entry.Content) == "" {
		result = t.legacyFinal
	}
	if strings.TrimSpace(result.entry.Content) == "" {
		result = t.lastCommentary
	}
	return t.emitAssistant(p, result, ts, existing, true)
}

func (t *turn) emitAssistant(p *parser, result parsedEntry, ts time.Time, existing, aborted bool) []parsedEntry {
	cleanedBody, inlinePlan := cleanAssistantText(result.entry.Content)
	planBody := strings.TrimSpace(t.plan)
	if planBody == "" {
		planBody = inlinePlan
	}
	result.entry.Content = cleanedBody
	if planBody != "" && !strings.Contains(result.entry.Content, planBody) {
		planBlock := adapter.FormatArtifactBlock("plan", "", planBody, maxPlanBytes)
		if result.entry.Content == "" {
			if result.entry.Provider == "" {
				result = t.entry("assistant", planBlock, ts, existing)
			} else {
				result.entry.Content = planBlock
			}
		} else {
			result.entry.Content = result.entry.Content + "\n\n" + planBlock
		}
	}
	if strings.TrimSpace(result.entry.Content) == "" && len(t.questions) > 0 {
		if qText := adapter.FormatQuestionBlock(t.questions); qText != "" {
			if result.entry.Provider == "" {
				result = t.entry("assistant", qText, ts, existing)
			} else {
				result.entry.Content = qText
			}
		}
	}
	if strings.TrimSpace(result.entry.Content) == "" {
		return nil
	}
	// Prefer the final message time. With truncated older logs the
	// completion event can be the first record to carry a timestamp.
	if result.entry.TS.IsZero() {
		result.entry.TS = ts
	}
	if ts.After(result.published) {
		result.published = ts
	}
	result.existing = result.existing && existing
	result.entry.Aborted = aborted
	if len(t.files) > 0 {
		rawFiles := make([]string, 0, len(t.files))
		for path := range t.files {
			rawFiles = append(rawFiles, path)
		}
		result.entry.FilesTouched = adapter.NormalizeTouchedFiles(p.workspace, rawFiles)
	}
	t.finalEmitted = true
	p.lastRole = "assistant"
	p.lastUserText = ""
	return []parsedEntry{result}
}

func cleanAssistantText(text string) (string, string) {
	text = stripCiteTokens(text)
	text, inlinePlan := stripCodeCommentsAndExtractPlans(text)
	return strings.TrimSpace(text), strings.TrimSpace(inlinePlan)
}

func stripCiteTokens(s string) string {
	const openTok = "\ue200"
	const closeTok = "\ue201"
	if !strings.Contains(s, openTok) {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	rest := s
	for {
		start := strings.Index(rest, openTok)
		if start < 0 {
			out.WriteString(rest)
			break
		}
		end := strings.Index(rest[start+len(openTok):], closeTok)
		if end < 0 {
			out.WriteString(rest)
			break
		}
		before := rest[:start]
		after := rest[start+len(openTok)+end+len(closeTok):]
		// Collapse an orphan separating space left before end-of-line or another cite token.
		if strings.HasSuffix(before, " ") && (after == "" || strings.HasPrefix(after, "\n") || strings.HasPrefix(after, openTok)) {
			before = strings.TrimSuffix(before, " ")
		}
		out.WriteString(before)
		rest = after
	}
	return out.String()
}

func stripCodeCommentsAndExtractPlans(s string) (string, string) {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	kept := make([]string, 0, len(lines))
	var plans []string
	var curPlan []string
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0
	inPlan := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if marker, length, ok := parseFenceStart(trimmed); ok {
				inFence = true
				fenceChar = marker
				fenceLen = length
				if inPlan {
					curPlan = append(curPlan, line)
				} else {
					kept = append(kept, line)
				}
				continue
			}
			if !inPlan && strings.HasPrefix(trimmed, "::code-comment{") && strings.HasSuffix(trimmed, "}") {
				continue
			}
			if !inPlan && trimmed == "<proposed_plan>" {
				inPlan = true
				curPlan = curPlan[:0]
				continue
			}
			if inPlan && trimmed == "</proposed_plan>" {
				inPlan = false
				if body := strings.TrimSpace(strings.Join(curPlan, "\n")); body != "" {
					plans = append(plans, body)
				}
				continue
			}
		} else if isFenceEnd(trimmed, fenceChar, fenceLen) {
			inFence = false
		}

		if inPlan {
			curPlan = append(curPlan, line)
		} else {
			kept = append(kept, line)
		}
	}
	if inPlan {
		// Unclosed <proposed_plan>: restore lines as regular content to avoid dropping data.
		kept = append(kept, "<proposed_plan>")
		kept = append(kept, curPlan...)
	}
	// Trim blank lines collapsed when removing directives.
	return strings.Join(kept, "\n"), strings.Join(plans, "\n\n")
}

func parseFenceStart(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
		return 0, 0, false
	}
	ch := trimmed[0]
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	return ch, n, true
}

func isFenceEnd(trimmed string, ch byte, minLen int) bool {
	if len(trimmed) < minLen {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

func messageText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var pieces []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &pieces) != nil {
		return ""
	}
	var allowed []string
	for _, piece := range pieces {
		switch strings.ToLower(piece.Type) {
		case "text", "input_text", "output_text":
			if piece.Text != "" {
				allowed = append(allowed, piece.Text)
			}
		case "input_image", "image":
			allowed = append(allowed, "[image]")
		}
	}
	return strings.Join(allowed, "\n")
}

func internalContext(text string) bool {
	text = strings.TrimSpace(text)
	for _, prefix := range []string{"# AGENTS.md instructions", "<environment_context", "<permissions instructions", "<user_instructions>"} {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}

func (t *turn) addFile(path string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	if t.files == nil {
		t.files = make(map[string]struct{})
	}
	t.files[filepath.Clean(path)] = struct{}{}
}

func (t *turn) addChanges(raw json.RawMessage) {
	type change struct {
		Path     string `json:"path"`
		MovePath string `json:"move_path"`
	}
	var byPath map[string]change
	if json.Unmarshal(raw, &byPath) == nil {
		for path, value := range byPath {
			t.addFile(path)
			t.addFile(value.MovePath)
		}
		return
	}
	var list []change
	if json.Unmarshal(raw, &list) == nil {
		for _, value := range list {
			t.addFile(value.Path)
			t.addFile(value.MovePath)
		}
	}
}

func (t *turn) addToolCall(data payload) {
	if adapter.IsBridgeManageTool(data.Name) {
		t.bridgeManage = true
		return
	}
	if data.Name == "exec" {
		if strings.Contains(string(data.Input), "bridge_manage") || strings.Contains(string(data.Arguments), "bridge_manage") {
			t.bridgeManage = true
		}
		return
	}
	if data.Name == "request_user_input" {
		t.addQuestionToolCall(data)
		return
	}
	var patch string
	if len(data.Input) > 0 {
		_ = json.Unmarshal(data.Input, &patch)
	}
	if patch == "" && json.Unmarshal(data.Arguments, &patch) == nil {
		var args struct {
			Patch string `json:"patch"`
			Input string `json:"input"`
		}
		if json.Unmarshal([]byte(patch), &args) == nil {
			patch = args.Patch
			if patch == "" {
				patch = args.Input
			}
		}
	}
	const begin = "*** Begin Patch"
	if !strings.HasPrefix(strings.TrimSpace(patch), begin) {
		return
	}
	for _, line := range strings.Split(patch, "\n") {
		for _, prefix := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: ", "*** Move to: "} {
			if path, ok := strings.CutPrefix(line, prefix); ok {
				t.addFile(strings.TrimSuffix(path, "\r"))
			}
		}
	}
}

func (t *turn) addQuestionToolCall(data payload) {
	raw := data.Arguments
	if len(raw) == 0 {
		raw = data.Input
	}
	if len(raw) == 0 {
		return
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed != "" && trimmed[0] == '"' {
		var inner string
		if json.Unmarshal(raw, &inner) != nil {
			return
		}
		raw = []byte(inner)
	}
	var args struct {
		Questions []struct {
			Question string            `json:"question"`
			Options  []json.RawMessage `json:"options"`
		} `json:"questions"`
	}
	if json.Unmarshal(raw, &args) != nil || len(args.Questions) == 0 {
		return
	}
	prompts := make([]adapter.QuestionPrompt, 0, len(args.Questions))
	for _, q := range args.Questions {
		text := strings.TrimSpace(q.Question)
		if text == "" {
			continue
		}
		var opts []string
		for _, optRaw := range q.Options {
			var str string
			if json.Unmarshal(optRaw, &str) == nil && strings.TrimSpace(str) != "" {
				opts = append(opts, str)
				continue
			}
			var obj struct {
				Label string `json:"label"`
				Text  string `json:"text"`
			}
			if json.Unmarshal(optRaw, &obj) == nil {
				if lbl := strings.TrimSpace(obj.Label); lbl != "" {
					opts = append(opts, lbl)
				} else if txt := strings.TrimSpace(obj.Text); txt != "" {
					opts = append(opts, txt)
				}
			}
		}
		prompts = append(prompts, adapter.QuestionPrompt{Question: text, Options: opts})
	}
	if len(prompts) > 0 {
		t.questions = prompts
	}
}
