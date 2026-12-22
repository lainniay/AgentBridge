package adapter

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestFormatArtifactBlockAndTruncation(t *testing.T) {
	got := FormatArtifactBlock("plan", "implementation_plan.md", "  # Plan\n- step 1  ", 1024)
	want := "<plan title=\"implementation_plan.md\">\n# Plan\n- step 1\n</plan>"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}

	unnamed := FormatArtifactBlock("plan", "", "Plan body", 1024)
	if unnamed != "<plan>\nPlan body\n</plan>" {
		t.Fatalf("unnamed plan = %q", unnamed)
	}

	art := FormatArtifactBlock("artifact", "walkthrough.md", "Done", 1024)
	if art != "<artifact title=\"walkthrough.md\">\nDone\n</artifact>" {
		t.Fatalf("artifact = %q", art)
	}

	// Ensure UTF-8 truncation never splits a multi-byte rune.
	chinese := strings.Repeat("中", 20)
	truncated := FormatArtifactBlock("plan", "", chinese, 10)
	if !strings.HasSuffix(truncated, "...(truncated)\n</plan>") {
		t.Fatalf("expected truncation marker: %q", truncated)
	}
}

func TestNormalizeTouchedFilesWithSymlinkWorkspace(t *testing.T) {
	base := t.TempDir()
	realWS := filepath.Join(base, "real", "project")
	linkParent := filepath.Join(base, "link")
	linkWS := filepath.Join(linkParent, "project")
	if err := os.MkdirAll(filepath.Join(realWS, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(linkParent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realWS, linkWS); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	realFile := filepath.Join(realWS, "pkg", "a.go")
	linkFile := filepath.Join(linkWS, "pkg", "a.go")
	if err := os.WriteFile(realFile, []byte("package pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := NormalizeTouchedFiles(linkWS, []string{
		realFile,
		linkFile,
		"pkg/b.go",
		"/home/u/.gemini/antigravity/brain/conv-1/implementation_plan.md",
		"/home/u/.codex/sessions/2026/11/rollout.jsonl",
	})
	want := []string{"pkg/a.go", "pkg/b.go"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestIsBridgeControlPrompt(t *testing.T) {
	for _, yes := range []string{"/codex", " /codex   latest ", "/CODEX unlink", "$agy", "$agy latest", "$agy unlink"} {
		if !IsBridgeControlPrompt(yes) {
			t.Fatalf("%q should be treated as control prompt", yes)
		}
	}
	for _, no := range []string{"/codex 顺便帮我看一下", "$agy 请看黑板", "normal prompt"} {
		if IsBridgeControlPrompt(no) {
			t.Fatalf("%q should NOT be treated as control prompt", no)
		}
	}
}

func TestFormatQuestionBlock(t *testing.T) {
	got := FormatQuestionBlock([]QuestionPrompt{
		{Question: "选择方案", Options: []string{"方案 A", "方案 B"}},
		{Question: "是否保留兼容"},
	})
	want := "[Question]\n1. 选择方案\n   - 方案 A\n   - 方案 B\n2. 是否保留兼容"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestIsBridgeManageTool(t *testing.T) {
	for _, yes := range []string{"bridge_manage", "mcp__agentbridge__bridge_manage", "agentbridge:bridge_manage", "srv.bridge_manage"} {
		if !IsBridgeManageTool(yes) {
			t.Fatalf("%q should match bridge_manage", yes)
		}
	}
	for _, no := range []string{"", "bridge_read", "mybridge_manage", "bridge_manage_extra"} {
		if IsBridgeManageTool(no) {
			t.Fatalf("%q should not match bridge_manage", no)
		}
	}
}

func TestSymlinkCanonicalAndTouchedFiles(t *testing.T) {
	base := t.TempDir()
	realWS := filepath.Join(base, "real-ws")
	if err := os.MkdirAll(filepath.Join(realWS, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	linkWS := filepath.Join(base, "link-ws")
	if err := os.Symlink(realWS, linkWS); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if !SameWorkspace(realWS, linkWS) {
		t.Fatal("real and symlink workspace should match")
	}
	if !PathWithinWorkspace(filepath.Join(realWS, "sub"), linkWS) {
		t.Fatal("real subdir should be within symlinked workspace")
	}
	if !PathWithinWorkspace(filepath.Join(linkWS, "sub", "future-dir"), realWS) {
		t.Fatal("non-existent subdir under symlinked workspace should be within real workspace")
	}

	// Deleted or not-yet-created files under a symlinked workspace still normalize cleanly.
	deleted := filepath.Join(linkWS, "new-dir", "deleted.go")
	got := NormalizeTouchedFiles(realWS, []string{deleted, filepath.Join(realWS, "sub", "kept.go")})
	want := []string{"new-dir/deleted.go", "sub/kept.go"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("NormalizeTouchedFiles = %v, want %v", got, want)
	}
}
