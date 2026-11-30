package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lainniay/AgentBridge/internal/hub"
)

func TestLinkLatestSkipsBoundSessionsAndBackfills(t *testing.T) {
	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("optional Antigravity workspace index client unavailable")
	}
	workspace, agyBase, codexRoot, home := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	agyRoot := filepath.Join(agyBase, "brain")
	t.Setenv("AGENTBRIDGE_HOME", home)
	t.Setenv("AGENTBRIDGE_ANTIGRAVITY_ROOT", agyRoot)
	t.Setenv("AGENTBRIDGE_CODEX_ROOT", codexRoot)

	h, err := hub.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	workspaceURI := url.URL{Scheme: "file", Path: workspace}
	workspaceURIs, err := json.Marshal([]string{workspaceURI.String()})
	if err != nil {
		t.Fatal(err)
	}
	var query strings.Builder
	query.WriteString("CREATE TABLE conversation_summaries (conversation_id TEXT, title TEXT, workspace_uris TEXT);")
	for i, id := range []string{"oldest", "expected", "bound"} {
		fmt.Fprintf(&query, "INSERT INTO conversation_summaries VALUES ('%s','%[1]s','%s');", id, strings.ReplaceAll(string(workspaceURIs), "'", "''"))
		ts := now.Add(time.Duration(i-4) * time.Minute)
		agyLog := filepath.Join(agyRoot, id, ".system_generated", "logs", "transcript.jsonl")
		if err := os.MkdirAll(filepath.Dir(agyLog), 0700); err != nil {
			t.Fatal(err)
		}
		agyEntry := fmt.Sprintf(`{"step_index":0,"type":"USER_INPUT","created_at":%q,"content":"Antigravity question"}`+"\n", ts.Format(time.RFC3339Nano))
		codexLog := filepath.Join(codexRoot, id+".jsonl")
		codexEntries := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q}}`+"\n"+
			`{"timestamp":%q,"type":"event_msg","payload":{"type":"user_message","turn_id":"turn","message":"Codex question"}}`+"\n", id, workspace, ts.Format(time.RFC3339Nano))
		for path, contents := range map[string]string{agyLog: agyEntry, codexLog: codexEntries} {
			if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, ts, ts); err != nil {
				t.Fatal(err)
			}
		}
	}
	if out, err := exec.Command(sqlite, filepath.Join(agyBase, "conversation_summaries.db"), query.String()).CombinedOutput(); err != nil {
		t.Fatalf("create summary fixture: %v %s", err, out)
	}
	if _, err := h.BindRoom(workspace, []hub.Binding{
		{Provider: "antigravity", SessionID: "bound"}, {Provider: "codex", SessionID: "bound"},
	}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := control("link", []string{"--workspace", workspace, "--latest", "--backfill-turns", "1"}, &out, &out); err != nil {
		t.Fatal(err)
	}
	var room hub.Room
	if err := json.Unmarshal(out.Bytes(), &room); err != nil || len(room.Participants) != 2 {
		t.Fatalf("unexpected room: %s (%v)", &out, err)
	}
	providers := make(map[string]bool)
	for _, p := range room.Participants {
		if p.SessionID != "expected" {
			t.Fatalf("selected non-latest available session: %+v", p)
		}
		providers[p.Provider] = true
	}
	if !providers["antigravity"] || !providers["codex"] {
		t.Fatalf("missing provider: %+v", room.Participants)
	}
	entries, err := h.Blackboard(room.ID)
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected one backfilled entry from each peer: %+v (%v)", entries, err)
	}

	// Prefix unlink and prune work directly on local state.
	out.Reset()
	if err := control("unlink", []string{"--room", room.ID[:8]}, &out, &out); err != nil {
		t.Fatalf("prefix unlink failed: %v", err)
	}
	if rooms := h.Rooms(""); len(rooms) != 1 {
		t.Fatalf("expected 1 remaining room, got %+v", rooms)
	}
	out.Reset()
	if err := control("prune", []string{"--workspace", workspace}, &out, &out); err != nil {
		t.Fatalf("prune failed: %v", err)
	}

	// CLI peek reads latest session without creating any room binding.
	out.Reset()
	if err := control("peek", []string{"--workspace", workspace, "--provider", "codex", "--session", "latest", "--turns", "1"}, &out, &out); err != nil {
		t.Fatalf("peek failed: %v", err)
	}
	if !strings.Contains(out.String(), "Codex question") {
		t.Fatalf("unexpected peek output: %s", out.String())
	}
}

func TestHookFailOpenAndFastPaths(t *testing.T) {
	home := filepath.Join(t.TempDir(), "ab-home")
	t.Setenv("AGENTBRIDGE_HOME", home)
	cases := []struct{ provider, event, stdin string }{
		{"antigravity", "pre-tool-use", `{"conversationId":"conversation","toolCall":{"name":"read_file"}}`},
		{"antigravity", "pre-tool-use", `{"conversationId":"conversation","toolCall":{"name":"call_mcp_tool","args":{"ServerName":"other","ToolName":"list_items","Arguments":{}}}}`},
		{"antigravity", "pre-invocation", `{"conversationId":"conversation","invocationNum":2,"lastUserInput":"already sent"}`},
		{"antigravity", "stop", `{"conversationId":"conversation","terminationReason":"USER_CANCELED"}`},
		{"antigravity", "pre-invocation", `{"conversationId":`},
		{"antigravity", "pre-invocation", `{"lastUserInput":"absent identity"}`},
		{"codex", "user-prompt-submit", `{"session_id":"unknown","turn_id":"t1","prompt":"hi"}`},
		{"codex", "stop", `{"session_id":"unknown","turn_id":"t1","stop_hook_active":true}`},
	}
	for _, tc := range cases {
		var out bytes.Buffer
		runHook(strings.NewReader(tc.stdin), &out, tc.provider, tc.event, nil)
		if out.String() != "{}\n" {
			t.Fatalf("%s/%s should fail open: %q", tc.provider, tc.event, &out)
		}
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("unbound/fast-path hooks created state dir %s: %v", home, err)
	}
}

func TestDaemonlessDualHooksAndPullOnRead(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	agyRoot := t.TempDir()
	codexHome := t.TempDir()
	codexSessions := filepath.Join(codexHome, "sessions", "2026", "11", "30")
	if err := os.MkdirAll(codexSessions, 0o700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("AGENTBRIDGE_HOME", home)
	t.Setenv("AGENTBRIDGE_ANTIGRAVITY_ROOT", agyRoot)
	t.Setenv("AGENTBRIDGE_CODEX_ROOT", filepath.Join(codexHome, "sessions"))

	h, err := hub.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	conversation := "11111111-1111-4111-8111-111111111111"
	agyPath := filepath.Join(agyRoot, conversation, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(agyPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agyPath, []byte(
		`{"step_index":4,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-11-20T16:31:00Z","content":"Question"}`+"\n"+
			`{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-20T16:31:01Z","thinking":"private","tool_calls":[{"name":"write_file","args":{"Path":"file.go","Content":"private"}}]}`+"\n"+
			`{"step_index":6,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-20T16:31:02Z","thinking":"private","content":"Answer"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	codexSession := "01a22c21-9a3c-7562-8c25-fba9126dd118"
	codexPath := filepath.Join(codexSessions, "rollout-codex.jsonl")

	room, err := h.BindRoom(workspace, []hub.Binding{
		{Provider: "antigravity", SessionID: conversation},
		{Provider: "codex", SessionID: codexSession},
	})
	if err != nil {
		t.Fatal(err)
	}

	agyHook := func(event, fields string) string {
		t.Helper()
		var out bytes.Buffer
		in := fmt.Sprintf(`{"conversationId":%q,"cwd":%q,"transcriptPath":%q,%s}`, conversation, workspace, agyPath, fields)
		runHook(strings.NewReader(in), &out, "antigravity", event, []string{"--home", home, "--codex-home", codexHome})
		return strings.TrimSpace(out.String())
	}
	codexHook := func(event, fields string) string {
		t.Helper()
		var out bytes.Buffer
		in := fmt.Sprintf(`{"session_id":%q,"cwd":%q,"transcript_path":%q,%s}`, codexSession, workspace, codexPath, fields)
		runHook(strings.NewReader(in), &out, "codex", event, []string{"--home", home, "--codex-home", codexHome})
		return strings.TrimSpace(out.String())
	}

	if got := agyHook("pre-tool-use", `"toolCall":{"name":"mcp__agentbridge__bridge_read","args":{"peek":true}}`); got != fmt.Sprintf(`{"decision":"allow","overwrite":{"_conversation_id":%q}}`, conversation) {
		t.Fatalf("overwrite response %s", got)
	}
	if got := agyHook("stop", `"terminationReason":"NO_TOOL_CALL","lastUserInput":"Question"`); got != "{}" {
		t.Fatalf("agy stop result: %s", got)
	}

	// Codex UserPromptSubmit should see unread Antigravity message via additionalContext.
	gotCodex := codexHook("user-prompt-submit", `"turn_id":"t-1","prompt":"xd&#x20;"`)
	if !strings.Contains(gotCodex, `"additionalContext"`) || !strings.Contains(gotCodex, "bridge_read") {
		t.Fatalf("codex unread notice: %s", gotCodex)
	}
	// Repeat UserPromptSubmit on same turn_id must not duplicate the notice.
	if repeat := codexHook("user-prompt-submit", `"turn_id":"t-1","prompt":"xd&#x20;"`); repeat != "{}" {
		t.Fatalf("repeated codex unread notice: %s", repeat)
	}
	// Codex Stop persists assistant response via LastAssistantMessage fallback.
	if got := codexHook("stop", `"turn_id":"t-1","prompt":"xd&#x20;","last_assistant_message":"Codex reply"`); got != "{}" {
		t.Fatalf("codex stop: %s", got)
	}

	// Antigravity PreInvocation sees unread Codex reply.
	if got := agyHook("pre-invocation", `"lastUserInput":"Next question","initialNumSteps":8,"invocationNum":1`); !strings.Contains(got, "bridge_read") {
		t.Fatalf("agy unread notice: %s", got)
	}

	entries, err := h.Blackboard(room.ID)
	if err != nil || len(entries) != 5 {
		t.Fatalf("expected 5 entries (agy user+assistant, codex user+assistant, agy next user), got %d: %+v (%v)", len(entries), entries, err)
	}
}

func TestStdioInProcess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENTBRIDGE_HOME", home)
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","method":"initialize","id":1,"params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"tools/list","id":2}`,
	}, "\n")
	var out, stderr bytes.Buffer
	if err := stdio([]string{"--home", home}, strings.NewReader(input), &out, &stderr); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || stderr.Len() != 0 {
		t.Fatalf("stdio output %q, stderr %q", &out, &stderr)
	}
	for i, line := range lines {
		var reply struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal([]byte(line), &reply) != nil || reply.ID != i+1 || len(reply.Result) == 0 {
			t.Fatalf("invalid stdio response: %s", line)
		}
	}
}
