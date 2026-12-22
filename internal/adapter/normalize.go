package adapter

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// QuestionPrompt represents a multiple-choice or freeform question presented
// by an agent to the user via ask_question / request_user_input.
type QuestionPrompt struct {
	Question string
	Options  []string
}

// FormatArtifactBlock renders a plan or user-facing artifact inside a
// consistent XML-like block and truncates safely at UTF-8 rune boundaries.
func FormatArtifactBlock(kind, title, body string, maxBytes int) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	if maxBytes > 0 && len(body) > maxBytes {
		body = strings.TrimSpace(truncateUTF8(body, maxBytes)) + "\n...(truncated)"
	}
	tag := "artifact"
	if strings.EqualFold(strings.TrimSpace(kind), "plan") {
		tag = "plan"
	}
	title = strings.TrimSpace(title)
	if title != "" {
		return fmt.Sprintf("<%s title=%q>\n%s\n</%s>", tag, title, body, tag)
	}
	return fmt.Sprintf("<%s>\n%s\n</%s>", tag, body, tag)
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// FormatQuestionBlock renders structured clarification prompts so the peer
// agent can understand subsequent numeric or option-based user replies.
func FormatQuestionBlock(questions []QuestionPrompt) string {
	if len(questions) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("[Question]")
	count := 0
	for _, q := range questions {
		text := strings.TrimSpace(q.Question)
		if text == "" {
			continue
		}
		count++
		fmt.Fprintf(&b, "\n%d. %s", count, text)
		for _, opt := range q.Options {
			opt = strings.TrimSpace(opt)
			if opt != "" {
				fmt.Fprintf(&b, "\n   - %s", opt)
			}
		}
	}
	if count == 0 {
		return ""
	}
	return b.String()
}

// IsBridgeControlPrompt reports whether a user message is solely a standalone
// AgentBridge room management command (/codex, $agy, and latest/unlink).
func IsBridgeControlPrompt(text string) bool {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 || len(fields) > 2 {
		return false
	}
	cmd := strings.ToLower(fields[0])
	if cmd != "/codex" && cmd != "$agy" {
		return false
	}
	if len(fields) == 1 {
		return true
	}
	arg := strings.ToLower(fields[1])
	return arg == "latest" || arg == "unlink"
}

// IsBridgeManageTool reports whether name identifies the AgentBridge
// bridge_manage MCP tool (with or without a host namespace prefix).
func IsBridgeManageTool(name string) bool {
	name = strings.TrimSpace(name)
	const suffix = "bridge_manage"
	if name == suffix {
		return true
	}
	return strings.HasSuffix(name, suffix) &&
		len(name) > len(suffix) &&
		strings.ContainsRune("._:/-", rune(name[len(name)-len(suffix)-1]))
}

// IsInternalAgentPath reports whether path points into Antigravity or Codex
// internal session/artifact metadata rather than project workspace files.
func IsInternalAgentPath(path string) bool {
	slash := filepath.ToSlash(filepath.Clean(path))
	if strings.Contains(slash, "/.gemini/antigravity") &&
		(strings.Contains(slash, "/brain/") || strings.Contains(slash, "/scratch/")) {
		return true
	}
	if strings.Contains(slash, "/.codex/sessions/") {
		return true
	}
	return false
}

// NormalizeTouchedFiles deduplicates, filters internal agent metadata paths,
// and converts workspace-local paths to slash-separated relative paths.
func NormalizeTouchedFiles(workspace string, paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	normWS := ""
	if strings.TrimSpace(workspace) != "" {
		normWS = normalizedPath(workspace)
	}
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		clean := filepath.Clean(raw)
		if IsInternalAgentPath(clean) {
			continue
		}
		display := clean
		if !filepath.IsAbs(clean) {
			display = filepath.ToSlash(clean)
		} else if normWS != "" {
			resolved := normalizedPath(clean)
			if rel, err := filepath.Rel(normWS, resolved); err == nil && filepath.IsLocal(rel) && rel != "." {
				display = filepath.ToSlash(rel)
			}
		}
		if _, dup := seen[display]; dup {
			continue
		}
		seen[display] = struct{}{}
		out = append(out, display)
	}
	slices.Sort(out)
	return out
}

// UnescapeInlineEntities cleans common HTML whitespace entities injected by
// IDE chat composers (such as &#x20;).
func UnescapeInlineEntities(text string) string {
	if !strings.Contains(text, "&#") {
		return text
	}
	text = strings.ReplaceAll(text, "&#x20;", " ")
	text = strings.ReplaceAll(text, "&#X20;", " ")
	return strings.ReplaceAll(text, "&#32;", " ")
}
