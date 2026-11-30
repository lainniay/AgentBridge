package codex

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lainniay/AgentBridge/internal/adapter"
	"github.com/lainniay/AgentBridge/internal/blackboard"
)

type HookInput struct {
	SessionID            string `json:"session_id"`
	TurnID               string `json:"turn_id"`
	TranscriptPath       string `json:"transcript_path"`
	CWD                  string `json:"cwd"`
	HookEventName        string `json:"hook_event_name"`
	Model                string `json:"model"`
	PermissionMode       string `json:"permission_mode"`
	Prompt               string `json:"prompt"`
	StopHookActive       bool   `json:"stop_hook_active"`
	LastAssistantMessage string `json:"last_assistant_message"`
}

func (input HookInput) MatchesWorkspace(workspace string) bool {
	if input.CWD == "" || workspace == "" {
		return true
	}
	if adapter.SameWorkspace(input.CWD, workspace) {
		return true
	}
	cwd, err := filepath.EvalSymlinks(input.CWD)
	if err != nil {
		cwd = input.CWD
	}
	ws, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		ws = workspace
	}
	rel, err := filepath.Rel(ws, cwd)
	return err == nil && filepath.IsLocal(rel)
}

func (a *Adapter) HookUser(input HookInput) blackboard.Entry {
	cleaned := cleanUserText(input.Prompt)
	if cleaned == "" || input.TurnID == "" || adapter.IsBridgeControlPrompt(cleaned) {
		return blackboard.Entry{}
	}
	return blackboard.Entry{
		Provider:     a.Provider(),
		Role:         "user",
		NativeTurnID: input.TurnID,
		TS:           time.Now().UTC(),
		Content:      cleaned,
	}
}

func (a *Adapter) HookEntries(input HookInput, workspace string) ([]blackboard.Entry, error) {
	if input.TurnID == "" {
		return nil, nil
	}
	ws := workspace
	if ws == "" {
		ws = input.CWD
	}
	var turnEntries []blackboard.Entry
	hasUser := false
	hasAssistant := false
	if input.TranscriptPath != "" {
		parsed, err := a.readTranscript(input.TranscriptPath, ws)
		if err == nil {
			for _, next := range parsed {
				if next.entry.NativeTurnID == input.TurnID {
					turnEntries = append(turnEntries, next.entry)
					if next.entry.Role == "user" {
						hasUser = true
					}
					if next.entry.Role == "assistant" {
						hasAssistant = true
					}
				}
			}
			if hasAssistant {
				return turnEntries, nil
			}
		}
	}

	if !hasUser {
		if user := a.HookUser(input); user.NativeTurnID != "" {
			turnEntries = append(turnEntries, user)
		} else if adapter.IsBridgeControlPrompt(cleanUserText(input.Prompt)) {
			return nil, nil
		}
	}
	if cleaned, inlinePlan := cleanAssistantText(input.LastAssistantMessage); cleaned != "" || inlinePlan != "" {
		content := cleaned
		if inlinePlan != "" && !strings.Contains(content, inlinePlan) {
			planBlock := adapter.FormatArtifactBlock("plan", "", inlinePlan, maxPlanBytes)
			if content == "" {
				content = planBlock
			} else {
				content += "\n\n" + planBlock
			}
		}
		if content != "" {
			turnEntries = append(turnEntries, blackboard.Entry{
				Provider:     a.Provider(),
				Role:         "assistant",
				NativeTurnID: input.TurnID,
				TS:           time.Now().UTC(),
				Content:      content,
			})
		}
	}
	return turnEntries, nil
}

func (a *Adapter) readTranscript(path, workspace string) ([]parsedEntry, error) {
	p := newParser(path, workspace)
	var out []parsedEntry
	err := adapter.ReadJSONL(path, func(line []byte, offset int64) error {
		out = append(out, p.line(line, offset, true)...)
		return nil
	})
	return out, err
}

// SyncTranscript performs a lightweight Pull-on-Read check. When transcriptPath
// is known and its size/mtime are unchanged, it returns changed=false without
// scanning or parsing the file.
func (a *Adapter) SyncTranscript(sessionID, transcriptPath, workspace string, since time.Time, prevSize, prevModNano int64) (entries []blackboard.Entry, resolvedPath string, size, modNano int64, changed bool, err error) {
	if transcriptPath != "" {
		if info, statErr := os.Stat(transcriptPath); statErr == nil && info.Mode().IsRegular() {
			curSize := info.Size()
			curMod := info.ModTime().UnixNano()
			if curSize == prevSize && curMod == prevModNano {
				return nil, transcriptPath, curSize, curMod, false, nil
			}
			parsed, parseErr := a.readTranscript(transcriptPath, workspace)
			if parseErr != nil {
				return nil, transcriptPath, prevSize, prevModNano, false, parseErr
			}
			for _, next := range parsed {
				if next.afterBinding(since) {
					entries = append(entries, next.entry)
				}
			}
			return entries, transcriptPath, curSize, curMod, true, nil
		}
	}

	files, err := a.sessionFiles(sessionID, true)
	if err != nil || len(files) == 0 {
		return nil, transcriptPath, prevSize, prevModNano, false, nil
	}
	latest := files[len(files)-1]
	resolvedPath = latest.path
	curSize := latest.info.Size()
	curMod := latest.info.ModTime().UnixNano()
	if resolvedPath == transcriptPath && curSize == prevSize && curMod == prevModNano {
		return nil, resolvedPath, curSize, curMod, false, nil
	}
	for _, file := range files {
		ws := workspace
		if ws == "" {
			ws = file.session.Workspace
		}
		parsed, parseErr := a.readTranscript(file.path, ws)
		if parseErr != nil {
			continue
		}
		for _, next := range parsed {
			if next.afterBinding(since) {
				entries = append(entries, next.entry)
			}
		}
	}
	return entries, resolvedPath, curSize, curMod, true, nil
}
