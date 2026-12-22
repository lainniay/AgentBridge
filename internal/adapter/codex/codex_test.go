package codex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lainniay/AgentBridge/internal/blackboard"
)

func rolloutFixture(t *testing.T, root string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/rollout.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "2026", "11", "20")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout.jsonl")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNativeRolloutDiscoveryAndSanitization(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	rolloutFixture(t, filepath.Join(home, "sessions"))
	a := New("")
	sessions, err := a.ListSessions("/project/example")
	if err != nil || len(sessions) != 1 || sessions[0].ID != "sample-thread" || sessions[0].Title != "Example" || sessions[0].Provider != "codex" {
		t.Fatalf("sessions %+v, error %v", sessions, err)
	}
	sessions, err = a.ListSessions("/project/other")
	if err != nil || len(sessions) != 0 {
		t.Fatalf("unrelated workspace sessions %+v, error %v", sessions, err)
	}
	if _, err := a.ReadHistory("parent-thread", 0); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("embedded parent metadata resolved as a session: %v", err)
	}

	entries, err := a.ReadHistory("sample-thread", 0)
	if err != nil {
		t.Fatal(err)
	}
	wantText := []string{"Update the sample.", "The sample was updated.", "Do another pass.", "An answer from a canceled turn.", "Check the result.", "The result is correct."}
	wantID := []string{"turn-one", "turn-one", "turn-aborted", "turn-aborted", "turn-three", "turn-three"}
	wantRole := []string{"user", "assistant", "user", "assistant", "user", "assistant"}
	if len(entries) != len(wantText) {
		t.Fatalf("entries %+v", entries)
	}
	for i, entry := range entries {
		wantAborted := i == 3
		if entry.Content != wantText[i] || entry.Role != wantRole[i] || entry.NativeTurnID != wantID[i] || entry.TS.IsZero() || entry.Aborted != wantAborted {
			t.Fatalf("unexpected entry %d: %+v", i, entry)
		}
	}
	if want := []string{"example.go", "new.txt", "old.txt"}; !reflect.DeepEqual(entries[1].FilesTouched, want) {
		t.Fatalf("file changes %v, want %v", entries[1].FilesTouched, want)
	}
	last, err := a.ReadHistory("sample-thread", 1)
	if err != nil || !reflect.DeepEqual(last, entries[4:]) {
		t.Fatalf("late join last turn %+v, error %v", last, err)
	}
}

func TestWatchSinceReplaysPostBindAndTailsCompleteLines(t *testing.T) {
	root := t.TempDir()
	path := rolloutFixture(t, root)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	write := func(content string) {
		t.Helper()
		if _, err := f.WriteString(content); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"timestamp":"2026-11-20T09:59:58Z","type":"event_msg","payload":{"type":"task_started","turn_id":"crosses-binding"}}
{"timestamp":"2026-11-20T09:59:58Z","type":"event_msg","payload":{"type":"user_message","message":"Pre-bind user."}}
{"timestamp":"2026-11-20T09:59:59Z","type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Recovered final."}]}}
{"timestamp":"2026-11-20T10:00:01Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"crosses-binding"}}
`)
	a := New(root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan blackboard.Entry, 8)
	finished := make(chan error, 1)
	since := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	go func() {
		finished <- a.WatchSince(ctx, "sample-thread", since, func(entry blackboard.Entry) error {
			events <- entry
			return nil
		})
	}()
	expect := func(role, content string) {
		t.Helper()
		select {
		case entry := <-events:
			if entry.Role != role || entry.Content != content {
				t.Fatalf("watch entry %+v, want %s %q", entry, role, content)
			}
		case err := <-finished:
			t.Fatalf("watch exited early: %v", err)
		case <-time.After(discoveryInterval + 3*time.Second):
			t.Fatalf("watch did not emit %q", content)
		}
	}
	expect("assistant", "Recovered final.")
	write(`{"timestamp":"2026-11-20T10:00:02Z","type":"event_msg","payload":{"type":"task_started","turn_id":"live"}}
{"type":"event_msg","payload":{"type":"user_message","message":"Live input."}}`)
	select {
	case entry := <-events:
		t.Fatalf("watch emitted unterminated line: %+v", entry)
	case <-time.After(320 * time.Millisecond):
	}
	write("\n")
	expect("user", "Live input.")

	// A resumed native thread can append to a distinct rollout segment.
	next := filepath.Join(filepath.Dir(path), "resumed.jsonl")
	if err := os.WriteFile(next, []byte(`{"type":"session_meta","payload":{"id":"sample-thread","cwd":"/project/example"}}
{"timestamp":"2026-11-20T10:00:03Z","type":"event_msg","payload":{"type":"task_started","turn_id":"resumed-turn"}}
{"timestamp":"2026-11-20T10:00:04Z","type":"event_msg","payload":{"type":"user_message","message":"Resumed input."}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	expect("user", "Resumed input.")
	history, err := a.ReadHistory("sample-thread", 0)
	if err != nil || len(history) != 10 || history[len(history)-1].Content != "Resumed input." {
		t.Fatalf("merged history %+v, error %v", history, err)
	}
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stop watch: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watch ignored cancellation")
	}
}

func TestSessionCatalogRefreshAndInvalidation(t *testing.T) {
	root := t.TempDir()
	a := New(root)
	path := filepath.Join(root, "rollout.jsonl")
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	meta := func(id string) string {
		return fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":"/project/example"}}`+"\n", id)
	}
	list := func(want ...string) {
		t.Helper()
		sessions, err := a.ListSessions("/project/example")
		if err != nil || len(sessions) != len(want) {
			t.Fatalf("sessions %+v, error %v, want %v", sessions, err, want)
		}
		for _, id := range want {
			found := false
			for _, session := range sessions {
				found = found || session.ID == id
			}
			if !found {
				t.Errorf("session %q missing from %+v", id, sessions)
			}
		}
	}

	partial := meta("original")
	write(path, partial[:len(partial)-10])
	list()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(partial[len(partial)-10:] + "{}\n")
	if closeErr := f.Close(); err != nil || closeErr != nil {
		t.Fatalf("finish partial rollout: write %v, close %v", err, closeErr)
	}
	list("original")

	second := filepath.Join(root, "second.jsonl")
	write(second, meta("new"))
	snapshot, err := a.sessions(false)
	if err != nil || len(snapshot["original"]) != 1 || len(snapshot["new"]) != 0 {
		t.Fatalf("background discovery ignored shared snapshot: %+v, error %v", snapshot, err)
	}
	list("original", "new") // On-demand discovery sees new files immediately.

	write(path, meta("short")) // Truncating the same inode invalidates its header.
	list("short", "new")
	replacement := filepath.Join(root, "replacement.tmp")
	write(replacement, meta("replacement-with-a-longer-header"))
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	list("replacement-with-a-longer-header", "new")
	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}
	list("replacement-with-a-longer-header")
	if _, ok := a.metadata[second]; ok {
		t.Fatal("removed rollout still in header cache")
	}
}

func TestWatchRejectsAnotherSessionReplacingCachedPath(t *testing.T) {
	root := t.TempDir()
	path := rolloutFixture(t, root)
	a := New(root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entries := make(chan blackboard.Entry, 16)
	stopped := make(chan error, 1)
	go func() {
		stopped <- a.WatchSince(ctx, "sample-thread", time.Time{}, func(entry blackboard.Entry) error {
			select {
			case entries <- entry:
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		})
	}()
	for range 6 {
		select {
		case <-entries:
		case err := <-stopped:
			t.Fatalf("watch exited before reading fixture: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("watch did not read fixture")
		}
	}

	other := filepath.Join(root, "replacement.tmp")
	if err := os.WriteFile(other, []byte(`{"type":"session_meta","payload":{"id":"other-thread"}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"other-turn"}}
{"type":"event_msg","payload":{"type":"user_message","message":"Unrelated prompt."}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other, path); err != nil {
		t.Fatal(err)
	}
	select {
	case entry := <-entries:
		t.Fatalf("foreign session entry emitted: %+v", entry)
	case err := <-stopped:
		t.Fatalf("watch exited before background discovery: %v", err)
	case <-time.After(350 * time.Millisecond):
	}

	cancel()
	select {
	case err := <-stopped:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stop watch: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watch ignored cancellation")
	}
}

func TestSessionIndexThreadNameAndSubagentFiltering(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	sessionsRoot := filepath.Join(home, "sessions", "2026", "11", "20")
	if err := os.MkdirAll(sessionsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	const ws = "/project/example"
	writeRollout := func(name string, lines ...string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(sessionsRoot, name), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Main user thread (should appear and get thread_name from session_index.jsonl)
	writeRollout("main.jsonl",
		fmt.Sprintf(`{"type":"session_meta","payload":{"id":"main-thread","cwd":%q,"source":"vscode","thread_source":"user"}}`, ws),
		`{"type":"event_msg","payload":{"type":"user_message","message":"Very long initial prompt that should be overridden by thread_name"}}`,
	)
	// User-forked thread without session_index entry yet (should appear with fallback prompt title)
	writeRollout("fork.jsonl",
		fmt.Sprintf(`{"type":"session_meta","payload":{"id":"user-fork","forked_from_id":"main-thread","cwd":%q,"source":"vscode","thread_source":"user"}}`, ws),
		`{"type":"event_msg","payload":{"type":"user_message","message":"Forked thread prompt"}}`,
	)
	// Internal subagent & guardian review threads (must be filtered out)
	writeRollout("subagent.jsonl",
		fmt.Sprintf(`{"type":"session_meta","payload":{"id":"sub-1","parent_thread_id":"main-thread","cwd":%q,"source":{"subagent":{"thread_spawn":{"parent_thread_id":"main-thread"}}},"thread_source":"subagent"}}`, ws),
		`{"type":"event_msg","payload":{"type":"user_message","message":"Subagent prompt"}}`,
	)
	writeRollout("guardian.jsonl",
		fmt.Sprintf(`{"type":"session_meta","payload":{"id":"sub-2","parent_thread_id":"main-thread","cwd":%q,"source":{"subagent":{"other":"guardian"}},"thread_source":"guardian_review"}}`, ws),
	)

	indexPath := filepath.Join(home, "session_index.jsonl")
	if err := os.WriteFile(indexPath, []byte(`{"id":"main-thread","thread_name":"实现 AgentBridge Phase 1"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	a := New("")
	sessions, err := a.ListSessions(ws)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 2 {
		t.Fatalf("got %d sessions, want 2 (subagents filtered): %+v", len(sessions), sessions)
	}
	titles := make(map[string]string, len(sessions))
	for _, s := range sessions {
		titles[s.ID] = s.Title
	}
	if titles["main-thread"] != "实现 AgentBridge Phase 1" {
		t.Fatalf("main-thread title = %q, want thread_name", titles["main-thread"])
	}
	if titles["user-fork"] != "Forked thread prompt" {
		t.Fatalf("user-fork title = %q, want fallback prompt", titles["user-fork"])
	}

	// Updating session_index.jsonl (e.g. thread rename) refreshes title without touching rollout.
	if err := os.WriteFile(indexPath, []byte(
		`{"id":"main-thread","thread_name":"实现 AgentBridge Phase 1"}`+"\n"+
			`{"id":"main-thread","thread_name":"已重命名的线程"}`+"\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	sessions, err = a.ListSessions(ws)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sessions {
		if s.ID == "main-thread" && s.Title != "已重命名的线程" {
			t.Fatalf("renamed thread title = %q", s.Title)
		}
	}
}

func TestCapturePlanItemsAndDeduplication(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	sessionsRoot := filepath.Join(home, "sessions", "2026", "11", "20")
	if err := os.MkdirAll(sessionsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"timestamp":"2026-11-20T10:00:00Z","type":"session_meta","payload":{"id":"plan-thread","cwd":"/project/example"}}`,
		// Turn 1: Plan item only (no separate final_answer).
		`{"timestamp":"2026-11-20T10:00:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`,
		`{"timestamp":"2026-11-20T10:00:01Z","type":"event_msg","payload":{"type":"user_message","message":"/plan 设计方案"}}`,
		`{"timestamp":"2026-11-20T10:00:02Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t1","item":{"type":"Plan","text":"# Plan 1\n1. Do A\n2. Do B"}}}`,
		`{"timestamp":"2026-11-20T10:00:03Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t1"}}`,
		// Turn 2: Short final_answer plus distinct Plan item -> both merged.
		`{"timestamp":"2026-11-20T10:01:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t2"}}`,
		`{"timestamp":"2026-11-20T10:01:01Z","type":"event_msg","payload":{"type":"user_message","message":"补充计划"}}`,
		`{"timestamp":"2026-11-20T10:01:02Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t2","item":{"type":"proposed_plan","content":[{"type":"text","text":"# Plan 2\n- Step X"}]}}}`,
		`{"timestamp":"2026-11-20T10:01:03Z","type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"请确认以下计划："}]}}`,
		`{"timestamp":"2026-11-20T10:01:04Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t2"}}`,
		// Turn 3: final_answer already contains the plan text -> no duplication.
		`{"timestamp":"2026-11-20T10:02:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t3"}}`,
		`{"timestamp":"2026-11-20T10:02:01Z","type":"event_msg","payload":{"type":"user_message","message":"再输出一次"}}`,
		`{"timestamp":"2026-11-20T10:02:02Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t3","item":{"type":"Plan","text":"# Plan 3\n- Same text"}}}`,
		`{"timestamp":"2026-11-20T10:02:03Z","type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"<proposed_plan>\n# Plan 3\n- Same text\n</proposed_plan>"}]}}`,
		`{"timestamp":"2026-11-20T10:02:04Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t3"}}`,
	}
	if err := os.WriteFile(filepath.Join(sessionsRoot, "plan.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	entries, err := New("").ReadHistory("plan-thread", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 6 {
		t.Fatalf("got %d entries, want 6: %+v", len(entries), entries)
	}
	if entries[1].Role != "assistant" || entries[1].Content != "<plan>\n# Plan 1\n1. Do A\n2. Do B\n</plan>" {
		t.Fatalf("turn 1 assistant = %+v", entries[1])
	}
	if entries[3].Role != "assistant" || entries[3].Content != "请确认以下计划：\n\n<plan>\n# Plan 2\n- Step X\n</plan>" {
		t.Fatalf("turn 2 assistant = %+v", entries[3])
	}
	if entries[5].Role != "assistant" || entries[5].Content != "<plan>\n# Plan 3\n- Same text\n</plan>" {
		t.Fatalf("turn 3 assistant should normalize <proposed_plan> and deduplicate plan text: %q", entries[5].Content)
	}
}

func TestCleanCodexNoiseDeduplicateUsersAndNormalizeFiles(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "codex-home")
	realWS := filepath.Join(base, "real", "proj")
	linkParent := filepath.Join(base, "link")
	linkWS := filepath.Join(linkParent, "proj")
	if err := os.MkdirAll(filepath.Join(realWS, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(linkParent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realWS, linkWS); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	touchedReal := filepath.Join(realWS, "src", "app.go")
	if err := os.WriteFile(touchedReal, []byte("package src\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CODEX_HOME", home)
	sessionsRoot := filepath.Join(home, "sessions", "2026", "11", "30")
	if err := os.MkdirAll(sessionsRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	lines := []string{
		fmt.Sprintf(`{"timestamp":"2026-11-30T10:00:00Z","type":"session_meta","payload":{"id":"clean-thread","cwd":%q}}`, linkWS),
		// Turn 0: standalone $agy control prompt must be omitted.
		`{"timestamp":"2026-11-30T10:00:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t0"}}`,
		`{"timestamp":"2026-11-30T10:00:01Z","type":"event_msg","payload":{"type":"user_message","message":"$agy latest"}}`,
		`{"timestamp":"2026-11-30T10:00:02Z","type":"event_msg","payload":{"type":"agent_message","phase":"final_answer","message":"已绑定到 Antigravity。"}}`,
		`{"timestamp":"2026-11-30T10:00:03Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t0"}}`,
		// Turn 1: IDE context prefix + &#x20; entity + duplicated consecutive user message under different turn IDs + cite/code-comment noise + symlinked file path.
		fmt.Sprintf(`{"timestamp":"2026-11-30T10:01:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# Context from my IDE setup:\n\n## Active file: foo.go\n\n## My request for Codex:\n检查&#x20;方案是否可行?&#x20;"},{"type":"input_image","image_url":"data:image/png;base64,abc"}]}}`),
		`{"timestamp":"2026-11-30T10:01:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`,
		`{"timestamp":"2026-11-30T10:01:01Z","type":"event_msg","payload":{"type":"user_message","message":"检查 方案是否可行? "}}`,
		fmt.Sprintf(`{"timestamp":"2026-11-30T10:01:02Z","type":"event_msg","payload":{"type":"patch_apply_end","turn_id":"t1","changes":{%q:{"type":"update"}}}}`, touchedReal),
		"{\"timestamp\":\"2026-11-30T10:01:03Z\",\"type\":\"response_item\",\"payload\":{\"type\":\"message\",\"role\":\"assistant\",\"phase\":\"final_answer\",\"content\":[{\"type\":\"output_text\",\"text\":\"可行。\ue200cite\ue202turn1search0\ue201\\n\\n```sh\\n::code-comment{example-inside-code}\\n```\\n\\n::code-comment{title=\\\"[P2] test\\\" body=\\\"noise\\\" file=\\\"src/app.go\\\" start=1 priority=2}\"}]}}",
		`{"timestamp":"2026-11-30T10:01:04Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t1"}}`,
		// Duplicate user message right after assistant? No, different turn after assistant is NOT consecutive duplicate,
		// EXCEPT here emit duplicate without assistant in between:
		`{"timestamp":"2026-11-30T10:02:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t2a"}}`,
		`{"timestamp":"2026-11-30T10:02:00Z","type":"event_msg","payload":{"type":"user_message","message":"继续\u0026#x20;执行"}}`,
		`{"timestamp":"2026-11-30T10:02:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t2b"}}`,
		`{"timestamp":"2026-11-30T10:02:01Z","type":"event_msg","payload":{"type":"user_message","message":"继续 执行"}}`,
		`{"timestamp":"2026-11-30T10:02:02Z","type":"response_item","turn_id":"t2b","payload":{"type":"function_call","name":"request_user_input","arguments":"{\"questions\":[{\"question\":\"是否覆盖配置\",\"options\":[{\"label\":\"是\"},{\"label\":\"否\"}]}]}"}}`,
		`{"timestamp":"2026-11-30T10:02:03Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t2b"}}`,
	}
	if err := os.WriteFile(filepath.Join(sessionsRoot, "clean.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	entries, err := New("").ReadHistory("clean-thread", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 4 {
		t.Fatalf("got %d entries, want 4: %+v", len(entries), entries)
	}
	// Note Turn 1 first response_item had [image] AND event_msg had text-only; wait: let's check both user and assistant!
	if entries[0].Role != "user" || entries[0].Content != "检查 方案是否可行?\n[image]" {
		t.Fatalf("turn 1 user = %q", entries[0].Content)
	}
	// Since t1 event_msg had "检查 方案是否可行? " without [image], wait - does that duplicate if different?
	wantAssistant := "可行。\n\n```sh\n::code-comment{example-inside-code}\n```"
	if entries[1].Content != wantAssistant {
		t.Fatalf("turn 1 assistant = %q, want %q", entries[1].Content, wantAssistant)
	}
	if wantFiles := []string{"src/app.go"}; !reflect.DeepEqual(entries[1].FilesTouched, wantFiles) {
		t.Fatalf("files_touched = %v, want %v", entries[1].FilesTouched, wantFiles)
	}
	if entries[2].Content != "继续 执行" {
		t.Fatalf("turn 2 user = %q", entries[2].Content)
	}
	wantQ := "[Question]\n1. 是否覆盖配置\n   - 是\n   - 否"
	if entries[3].Content != wantQ {
		t.Fatalf("turn 2 question = %q, want %q", entries[3].Content, wantQ)
	}
}

func TestCodexHooksAndPullOnReadSync(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	ws := t.TempDir()
	sessionsRoot := filepath.Join(home, "sessions", "2026", "11", "30")
	if err := os.MkdirAll(sessionsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	rolloutPath := filepath.Join(sessionsRoot, "rollout-hook.jsonl")
	a := New("")

	// 1. UserPromptSubmit cleans &#x20; and skips standalone $agy control prompt.
	user := a.HookUser(HookInput{
		SessionID:      "sess-1",
		TurnID:         "turn-1",
		TranscriptPath: rolloutPath,
		CWD:            ws,
		HookEventName:  "UserPromptSubmit",
		Prompt:         "xd&#x20;\n\n",
	})
	if user.NativeTurnID != "turn-1" || user.Content != "xd" {
		t.Fatalf("HookUser = %+v", user)
	}
	if ctrl := a.HookUser(HookInput{SessionID: "sess-1", TurnID: "turn-ctrl", Prompt: "$agy latest"}); ctrl.NativeTurnID != "" {
		t.Fatalf("expected control prompt skipped, got %+v", ctrl)
	}

	// 2. Stop fallback when transcript has not flushed yet uses LastAssistantMessage.
	entries, err := a.HookEntries(HookInput{
		SessionID:            "sess-1",
		TurnID:               "turn-1",
		TranscriptPath:       rolloutPath,
		CWD:                  ws,
		HookEventName:        "Stop",
		Prompt:               "xd&#x20;",
		LastAssistantMessage: "<proposed_plan>\n# Plan\n- step 1\n</proposed_plan>",
	}, ws)
	if err != nil || len(entries) != 2 || entries[1].Content != "<plan>\n# Plan\n- step 1\n</plan>" {
		t.Fatalf("Stop fallback entries = %+v, err=%v", entries, err)
	}

	// 2b. Stop when transcript has user_message flushed but task_complete not yet flushed
	// must NOT drop LastAssistantMessage.
	partialLines := []string{
		fmt.Sprintf(`{"timestamp":"2026-11-30T19:00:00Z","type":"session_meta","payload":{"id":"sess-1","cwd":%q}}`, ws),
		`{"timestamp":"2026-11-30T19:01:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1"}}`,
		`{"timestamp":"2026-11-30T19:01:00Z","type":"event_msg","payload":{"type":"user_message","message":"xd"}}`,
	}
	if err := os.WriteFile(rolloutPath, []byte(strings.Join(partialLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	partial, err := a.HookEntries(HookInput{
		SessionID:            "sess-1",
		TurnID:               "turn-1",
		TranscriptPath:       rolloutPath,
		CWD:                  ws,
		HookEventName:        "Stop",
		LastAssistantMessage: "实时兜底回复",
	}, ws)
	if err != nil || len(partial) != 2 || partial[0].Content != "xd" || partial[1].Content != "实时兜底回复" {
		t.Fatalf("partial-flush Stop entries = %+v, err=%v", partial, err)
	}

	// 3. Stop with flushed transcript captures files_touched and SyncTranscript skips unchanged stat.
	rolloutLines := []string{
		fmt.Sprintf(`{"timestamp":"2026-11-30T19:00:00Z","type":"session_meta","payload":{"id":"sess-1","cwd":%q}}`, ws),
		`{"timestamp":"2026-11-30T19:01:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1"}}`,
		`{"timestamp":"2026-11-30T19:01:00Z","type":"event_msg","payload":{"type":"user_message","message":"xd"}}`,
		`{"timestamp":"2026-11-30T19:01:01Z","type":"event_msg","payload":{"type":"patch_apply_end","turn_id":"turn-1","changes":{"main.go":{"type":"update"}}}}`,
		`{"timestamp":"2026-11-30T19:01:02Z","type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"已完成修改"}]}}`,
		`{"timestamp":"2026-11-30T19:01:03Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1"}}`,
	}
	if err := os.WriteFile(rolloutPath, []byte(strings.Join(rolloutLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	flushed, err := a.HookEntries(HookInput{
		SessionID:      "sess-1",
		TurnID:         "turn-1",
		TranscriptPath: rolloutPath,
		CWD:            ws,
		HookEventName:  "Stop",
	}, ws)
	if err != nil || len(flushed) != 2 || !reflect.DeepEqual(flushed[1].FilesTouched, []string{"main.go"}) {
		t.Fatalf("Stop transcript entries = %+v, err=%v", flushed, err)
	}

	// SyncTranscript returns entries first time, then changed=false on unchanged stat.
	synced, resolved, size, modNano, changed, err := a.SyncTranscript("sess-1", "", ws, time.Time{}, 0, 0)
	if err != nil || !changed || resolved != rolloutPath || len(synced) != 2 {
		t.Fatalf("first SyncTranscript: len=%d changed=%v path=%s err=%v", len(synced), changed, resolved, err)
	}
	_, _, _, _, changed2, err := a.SyncTranscript("sess-1", resolved, ws, time.Time{}, size, modNano)
	if err != nil || changed2 {
		t.Fatalf("unchanged SyncTranscript should skip: changed=%v err=%v", changed2, err)
	}
}

func TestAbortedTurnCommentaryFallbackAndEmptyAbort(t *testing.T) {
	root := t.TempDir()
	ws := t.TempDir()
	rolloutPath := filepath.Join(root, "aborted.jsonl")
	lines := []string{
		fmt.Sprintf(`{"timestamp":"2026-12-20T10:00:00Z","type":"session_meta","payload":{"id":"abort-sess","cwd":%q}}`, ws),
		// Turn 1: commentary then interrupted -> should capture commentary with Aborted=true.
		`{"timestamp":"2026-12-20T10:01:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t-commentary"}}`,
		`{"timestamp":"2026-12-20T10:01:00Z","type":"event_msg","payload":{"type":"user_message","message":"用 RSI 训练基座"}}`,
		`{"timestamp":"2026-12-20T10:01:01Z","type":"event_msg","payload":{"type":"agent_message","phase":"commentary","message":"我打算先写一个自动调度实验框架"}}`,
		`{"timestamp":"2026-12-20T10:01:02Z","type":"event_msg","payload":{"type":"turn_aborted","turn_id":"t-commentary","reason":"interrupted"}}`,
		// Turn 2: aborted before any assistant text -> only user entry, no empty assistant.
		`{"timestamp":"2026-12-20T10:02:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t-empty"}}`,
		`{"timestamp":"2026-12-20T10:02:00Z","type":"event_msg","payload":{"type":"user_message","message":"半句话"}}`,
		`{"timestamp":"2026-12-20T10:02:01Z","type":"event_msg","payload":{"type":"turn_aborted","turn_id":"t-empty","reason":"interrupted"}}`,
	}
	if err := os.WriteFile(rolloutPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := New(root)
	entries, err := a.ReadHistory("abort-sess", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("got %d entries, want 3: %+v", len(entries), entries)
	}
	if entries[1].Role != "assistant" || !entries[1].Aborted || entries[1].Content != "我打算先写一个自动调度实验框架" {
		t.Fatalf("unexpected aborted commentary entry: %+v", entries[1])
	}
	if entries[2].Role != "user" || entries[2].Content != "半句话" {
		t.Fatalf("unexpected third entry: %+v", entries[2])
	}
}

func TestFilterBridgeManageHandshakeTurn(t *testing.T) {
	root := t.TempDir()
	ws := t.TempDir()
	rolloutPath := filepath.Join(root, "bind.jsonl")
	lines := []string{
		fmt.Sprintf(`{"timestamp":"2026-12-20T11:00:00Z","type":"session_meta","payload":{"id":"bind-sess","cwd":%q}}`, ws),
		// Pure bind handshake turn ("1" -> bridge_manage -> "已绑定...") must be filtered.
		`{"timestamp":"2026-12-20T11:01:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t-bind"}}`,
		`{"timestamp":"2026-12-20T11:01:00Z","type":"event_msg","payload":{"type":"user_message","message":"1"}}`,
		`{"timestamp":"2026-12-20T11:01:01Z","type":"response_item","payload":{"type":"function_call","name":"mcp__agentbridge__bridge_manage","arguments":"{\"action\":\"bind\",\"target_session_id\":\"agy-1\"}"}}`,
		`{"timestamp":"2026-12-20T11:01:02Z","type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"已绑定 Antigravity 会话。"}]}}`,
		`{"timestamp":"2026-12-20T11:01:03Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t-bind"}}`,
		// Substantive turn must be kept.
		`{"timestamp":"2026-12-20T11:02:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t-real"}}`,
		`{"timestamp":"2026-12-20T11:02:00Z","type":"event_msg","payload":{"type":"user_message","message":"开始分析"}}`,
		`{"timestamp":"2026-12-20T11:02:01Z","type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"分析结果如下。"}]}}`,
		`{"timestamp":"2026-12-20T11:02:02Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t-real"}}`,
	}
	if err := os.WriteFile(rolloutPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := New(root)
	entries, err := a.ReadHistory("bind-sess", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].NativeTurnID != "t-real" || entries[1].NativeTurnID != "t-real" {
		t.Fatalf("expected only t-real entries, got: %+v", entries)
	}
	hookOut, err := a.HookEntries(HookInput{
		SessionID:            "bind-sess",
		TurnID:               "t-bind",
		TranscriptPath:       rolloutPath,
		CWD:                  ws,
		Prompt:               "1",
		LastAssistantMessage: "已绑定 Antigravity 会话。",
	}, ws)
	if err != nil || len(hookOut) != 0 {
		t.Fatalf("HookEntries should skip pure bridge_manage turn, got %+v, err=%v", hookOut, err)
	}
}
