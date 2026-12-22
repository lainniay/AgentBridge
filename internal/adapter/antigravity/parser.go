package antigravity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lainniay/AgentBridge/internal/adapter"
	"github.com/lainniay/AgentBridge/internal/blackboard"
)

const maxArtifactBytes = 16 << 10

type step struct {
	Index     *int   `json:"step_index"`
	Type      string `json:"type"`
	Source    string `json:"source"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
	Content   string `json:"content"`
	ToolCalls []struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"tool_calls"`
}

func decodeStep(line []byte) (step, bool) {
	var s step
	if json.Unmarshal(line, &s) != nil {
		return step{}, false
	}
	switch s.Type {
	case "USER_INPUT", "PLANNER_RESPONSE":
		return s, true
	default:
		return step{}, false
	}
}

func (s step) user() bool {
	return s.Type == "USER_INPUT" && (s.Source == "" || s.Source == "USER_EXPLICIT")
}

func stepID(index int) string { return "step:" + strconv.Itoa(index) }

type turnArtifact struct {
	kind    string
	path    string
	content string
}

type turn struct {
	user                blackboard.Entry
	assistant           blackboard.Entry
	files               map[string]struct{}
	artifacts           []turnArtifact
	questions           []adapter.QuestionPrompt
	hasPlannerAfterUser bool
	bridgeManage        bool
	lastTS              time.Time
	lastIndex           *int
}

func (t *turn) isBridgeManageOnly() bool {
	return t.bridgeManage && len(t.files) == 0 && len(t.artifacts) == 0 && len(t.questions) == 0
}

func unwrapUserContent(content string) string {
	content = adapter.UnescapeInlineEntities(content)
	trimmed := strings.TrimSpace(content)
	const openTag = "<USER_REQUEST>"
	const closeTag = "</USER_REQUEST>"
	if !strings.HasPrefix(trimmed, openTag) {
		return content
	}
	rest := trimmed[len(openTag):]
	end := strings.LastIndex(rest, closeTag)
	if end < 0 {
		return content
	}
	return strings.TrimSpace(rest[:end])
}

func newTurn(s step, offset int64) turn {
	id := "offset:" + strconv.FormatInt(offset, 10)
	if s.Index != nil {
		id = stepID(*s.Index)
	}
	ts, _ := time.Parse(time.RFC3339Nano, s.CreatedAt)
	return turn{user: blackboard.Entry{
		NativeTurnID: id, Provider: "antigravity", Role: "user", TS: ts, Content: unwrapUserContent(s.Content),
	}}
}

func (t *turn) accept(s step) {
	if t.user.NativeTurnID == "" || s.Type != "PLANNER_RESPONSE" || (s.Source != "" && s.Source != "MODEL") {
		return
	}
	t.hasPlannerAfterUser = true
	// Only the last planner step can terminate the turn.
	t.assistant = blackboard.Entry{}
	if s.Status != "" && s.Status != "DONE" {
		return
	}
	if ts, err := time.Parse(time.RFC3339Nano, s.CreatedAt); err == nil {
		t.lastTS = ts
	}
	if len(s.ToolCalls) > 0 {
		for _, call := range s.ToolCalls {
			t.noteToolCall(call.Name, call.Args)
		}
		return
	}
	if strings.TrimSpace(s.Content) != "" {
		ts, _ := time.Parse(time.RFC3339Nano, s.CreatedAt)
		t.assistant = blackboard.Entry{
			NativeTurnID: t.user.NativeTurnID, Provider: "antigravity",
			Role: "assistant", TS: ts, Content: s.Content,
		}
	}
}

func (t *turn) final(workspace string) blackboard.Entry {
	result := t.assistant
	artifactText := t.renderArtifacts(result.Content)
	if artifactText != "" {
		if result.NativeTurnID == "" {
			result = blackboard.Entry{
				NativeTurnID: t.user.NativeTurnID,
				Provider:     "antigravity",
				Role:         "assistant",
				TS:           t.lastTS,
				Content:      artifactText,
			}
		} else {
			result.Content = strings.TrimSpace(result.Content) + "\n\n" + artifactText
		}
	}
	if strings.TrimSpace(result.Content) == "" && len(t.questions) > 0 {
		if qText := adapter.FormatQuestionBlock(t.questions); qText != "" {
			result = blackboard.Entry{
				NativeTurnID: t.user.NativeTurnID,
				Provider:     "antigravity",
				Role:         "assistant",
				TS:           t.lastTS,
				Content:      qText,
			}
		}
	}
	if result.NativeTurnID != "" && len(t.files) > 0 {
		rawFiles := make([]string, 0, len(t.files))
		for path := range t.files {
			rawFiles = append(rawFiles, path)
		}
		result.FilesTouched = adapter.NormalizeTouchedFiles(workspace, rawFiles)
	}
	return result
}

func (t *turn) renderArtifacts(existing string) string {
	if len(t.artifacts) == 0 {
		return ""
	}
	var sections []string
	seen := make(map[string]struct{}, len(t.artifacts))
	for _, a := range t.artifacts {
		if _, dup := seen[a.path]; dup {
			continue
		}
		seen[a.path] = struct{}{}
		body := a.content
		if data, err := os.ReadFile(a.path); err == nil {
			body = string(data)
		}
		body = strings.TrimSpace(body)
		if body == "" || strings.Contains(existing, body) {
			continue
		}
		if block := adapter.FormatArtifactBlock(a.kind, filepath.Base(a.path), body, maxArtifactBytes); block != "" {
			sections = append(sections, block)
		}
	}
	return strings.Join(sections, "\n\n")
}

func decodeArgString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	// Antigravity transcripts sometimes store stringified JSON literals inside args.
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var inner string
		if json.Unmarshal([]byte(s), &inner) == nil {
			return inner
		}
	}
	return s
}

func unwrapToolArgs(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if len(raw) > 0 && raw[0] == '"' {
		var encoded string
		if json.Unmarshal(raw, &encoded) != nil {
			return nil, false
		}
		raw = []byte(encoded)
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(raw, &args) != nil {
		return nil, false
	}
	return args, true
}

func isPlanFileName(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	return strings.HasSuffix(base, ".md") && strings.Contains(base, "plan")
}

func classifyArtifact(path string, metaRaw json.RawMessage) (string, bool) {
	hasMeta := false
	requestFeedback := false
	userFacing := false
	if len(metaRaw) > 0 && strings.TrimSpace(string(metaRaw)) != "null" {
		raw := metaRaw
		if raw[0] == '"' {
			var inner string
			if json.Unmarshal(raw, &inner) == nil {
				raw = []byte(inner)
			}
		}
		var meta struct {
			RequestFeedback bool `json:"RequestFeedback"`
			UserFacing      bool `json:"UserFacing"`
		}
		if json.Unmarshal(raw, &meta) == nil {
			hasMeta = true
			requestFeedback = meta.RequestFeedback
			userFacing = meta.UserFacing
		}
	}
	if requestFeedback {
		return "plan", true
	}
	if isPlanFileName(path) && (hasMeta || adapter.IsInternalAgentPath(path)) {
		return "plan", true
	}
	if userFacing {
		return "artifact", true
	}
	return "", false
}

func (t *turn) recordArtifact(kind, path, content string) {
	for i := range t.artifacts {
		if t.artifacts[i].path == path {
			if kind == "plan" {
				t.artifacts[i].kind = "plan"
			}
			if content != "" {
				t.artifacts[i].content = content
			}
			return
		}
	}
	t.artifacts = append(t.artifacts, turnArtifact{kind: kind, path: path, content: content})
}

func (t *turn) noteToolCall(name string, raw json.RawMessage) {
	if adapter.IsBridgeManageTool(name) {
		t.bridgeManage = true
		return
	}
	if strings.EqualFold(name, "call_mcp_tool") {
		if args, ok := unwrapToolArgs(raw); ok {
			for key, value := range args {
				if strings.ToLower(strings.ReplaceAll(key, "_", "")) == "toolname" &&
					adapter.IsBridgeManageTool(decodeArgString(value)) {
					t.bridgeManage = true
					return
				}
			}
		}
		return
	}
	if strings.EqualFold(name, "ask_question") {
		t.noteAskQuestion(raw)
		return
	}
	switch strings.ToLower(name) {
	case "write_file", "edit_file", "replace_content", "replace_file_content", "multi_replace_file_content", "create_file", "delete_file", "move_file", "rename_file", "apply_patch":
	default:
		return
	}
	args, ok := unwrapToolArgs(raw)
	if !ok {
		return
	}
	var paths []string
	var primaryPath, content string
	var artifactMeta json.RawMessage
	for key, value := range args {
		switch strings.ToLower(strings.ReplaceAll(key, "_", "")) {
		case "path", "filepath", "targetfile", "targetfilepath", "sourcepath", "destinationpath", "oldpath", "newpath":
			if path := strings.TrimSpace(decodeArgString(value)); path != "" {
				clean := filepath.Clean(path)
				paths = append(paths, clean)
				if primaryPath == "" {
					primaryPath = clean
				}
			}
		case "content":
			content = decodeArgString(value)
		case "artifactmetadata":
			artifactMeta = value
		}
	}
	if primaryPath != "" {
		if kind, isArt := classifyArtifact(primaryPath, artifactMeta); isArt {
			t.recordArtifact(kind, primaryPath, content)
			// Skip recording user-facing artifacts as modified project files.
			filtered := paths[:0]
			for _, p := range paths {
				if p != primaryPath {
					filtered = append(filtered, p)
				}
			}
			paths = filtered
		}
	}
	for _, p := range paths {
		if t.files == nil {
			t.files = make(map[string]struct{})
		}
		t.files[p] = struct{}{}
	}
}

func (t *turn) noteAskQuestion(raw json.RawMessage) {
	args, ok := unwrapToolArgs(raw)
	if !ok {
		return
	}
	var questionsRaw json.RawMessage
	for key, value := range args {
		if strings.EqualFold(key, "questions") {
			questionsRaw = value
			break
		}
	}
	if len(questionsRaw) == 0 {
		return
	}
	if questionsRaw[0] == '"' {
		var inner string
		if json.Unmarshal(questionsRaw, &inner) == nil {
			questionsRaw = []byte(inner)
		}
	}
	var items []struct {
		Question string            `json:"question"`
		Options  []json.RawMessage `json:"options"`
	}
	if json.Unmarshal(questionsRaw, &items) != nil || len(items) == 0 {
		return
	}
	prompts := make([]adapter.QuestionPrompt, 0, len(items))
	for _, item := range items {
		qText := strings.TrimSpace(item.Question)
		if qText == "" {
			continue
		}
		var opts []string
		for _, optRaw := range item.Options {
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
		prompts = append(prompts, adapter.QuestionPrompt{Question: qText, Options: opts})
	}
	if len(prompts) > 0 {
		t.questions = prompts
	}
}
