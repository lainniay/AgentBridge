package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallUninstallAndDoctor(t *testing.T) {
	abHome := filepath.Join(t.TempDir(), "ab-home")
	pluginDir := filepath.Join(t.TempDir(), "plugin")
	codexHome := filepath.Join(t.TempDir(), "codex-home")
	fakeBin := filepath.Join(t.TempDir(), "fake-agentbridge")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Seed a legacy sidecar folder to verify install cleans it up.
	legacySidecar := filepath.Join(pluginDir, "sidecars", "bridge")
	if err := os.MkdirAll(legacySidecar, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacySidecar, "sidecar.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("AGENTBRIDGE_HOME", abHome)
	t.Setenv("CODEX_HOME", codexHome)

	var out, stderr bytes.Buffer
	if err := installCmd([]string{
		"--plugin-dir", pluginDir,
		"--codex-home", codexHome,
		"--binary", fakeBin,
		"--skip-codex-mcp",
	}, &out, &stderr); err != nil {
		t.Fatalf("install failed: %v (stderr=%s)", err, stderr.String())
	}

	for _, rel := range []string{
		filepath.Join(pluginDir, "bin", "agentbridge"),
		filepath.Join(pluginDir, "plugin.json"),
		filepath.Join(pluginDir, "hooks.json"),
		filepath.Join(pluginDir, "mcp_config.json"),
		filepath.Join(pluginDir, "skills", "codex", "SKILL.md"),
		filepath.Join(codexHome, "skills", "agy", "SKILL.md"),
	} {
		if _, err := os.Stat(rel); err != nil {
			t.Fatalf("expected installed file %s: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(pluginDir, "sidecars")); !os.IsNotExist(err) {
		t.Fatalf("legacy sidecars dir was not removed: %v", err)
	}
	if !strings.Contains(out.String(), abHome) {
		t.Fatalf("install output missing AGENTBRIDGE_HOME %q: %s", abHome, out.String())
	}

	// Doctor verifies installation and reports daemonless Rooms status.
	out.Reset()
	if err := doctorCmd([]string{"--plugin-dir", pluginDir, "--codex-home", codexHome}, &out, &stderr); err != nil {
		t.Fatalf("doctor failed: %v", err)
	}
	report := out.String()
	if !strings.Contains(report, "[OK]   Plugin binary") || !strings.Contains(report, "[OK]   Codex $agy skill") || !strings.Contains(report, "[OK]   Codex hooks") || !strings.Contains(report, "[OK]   Rooms") {
		t.Fatalf("unexpected doctor report:\n%s", report)
	}

	// Uninstall removes plugin and skill, preserves AGENTBRIDGE_HOME unless --purge.
	if err := os.MkdirAll(abHome, 0o700); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := uninstallCmd([]string{"--plugin-dir", pluginDir, "--codex-home", codexHome}, &out, &stderr); err != nil {
		t.Fatalf("uninstall failed: %v", err)
	}
	if _, err := os.Stat(pluginDir); !os.IsNotExist(err) {
		t.Fatalf("plugin dir still present: %v", err)
	}
	if _, err := os.Stat(filepath.Join(codexHome, "skills", "agy")); !os.IsNotExist(err) {
		t.Fatalf("codex skill still present: %v", err)
	}
	if _, err := os.Stat(abHome); err != nil {
		t.Fatalf("uninstall without --purge removed AGENTBRIDGE_HOME: %v", err)
	}
}

func TestWorkspaceInstallUninstallAndDoctor(t *testing.T) {
	abHome := filepath.Join(t.TempDir(), "ab-home")
	globalCodex := filepath.Join(t.TempDir(), "global-codex")
	workspace := filepath.Join(t.TempDir(), "project")
	if err := os.MkdirAll(filepath.Join(workspace, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	existingConfig := filepath.Join(workspace, ".codex", "config.toml")
	if err := os.WriteFile(existingConfig, []byte("model = \"gpt-5.4\"\n\n[mcp_servers.other]\ncommand = \"other-mcp\"\n\n[mcp_servers.\"agentbridge\"]\ncommand = \"/stale/bin\"\n\n[mcp_servers.agentbridge.env]\nFOO = \"bar\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	existingHooks := filepath.Join(workspace, ".codex", "hooks.json")
	if err := os.WriteFile(existingHooks, []byte(`{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"echo custom"}]}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(t.TempDir(), "fake-agentbridge")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("AGENTBRIDGE_HOME", abHome)
	t.Setenv("CODEX_HOME", globalCodex)

	var out, stderr bytes.Buffer
	if err := installCmd([]string{"--workspace", workspace, "--codex-home", globalCodex, "--binary", fakeBin}, &out, &stderr); err == nil {
		t.Fatal("expected error when combining --workspace with --codex-home")
	}

	out.Reset()
	stderr.Reset()
	if err := installCmd([]string{"--workspace", workspace, "--binary", fakeBin}, &out, &stderr); err != nil {
		t.Fatalf("workspace install failed: %v (stderr=%s)", err, stderr.String())
	}

	wsPluginBin := filepath.Join(workspace, ".agents", "plugins", "agentbridge", "bin", "agentbridge")
	wsSkill := filepath.Join(workspace, ".agents", "skills", "agy", "SKILL.md")
	for _, path := range []string{
		wsPluginBin,
		filepath.Join(workspace, ".agents", "plugins", "agentbridge", "hooks.json"),
		filepath.Join(workspace, ".agents", "plugins", "agentbridge", "skills", "codex", "SKILL.md"),
		wsSkill,
		existingConfig,
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected workspace file %s: %v", path, err)
		}
	}
	// Global CODEX_HOME must remain untouched.
	if _, err := os.Stat(globalCodex); !os.IsNotExist(err) {
		t.Fatalf("workspace install touched global CODEX_HOME: %v", err)
	}

	cfgBytes, err := os.ReadFile(existingConfig)
	if err != nil {
		t.Fatal(err)
	}
	cfgText := string(cfgBytes)
	if !strings.Contains(cfgText, "[mcp_servers.other]") || !strings.Contains(cfgText, "model = \"gpt-5.4\"") {
		t.Fatalf("existing config overwritten: %s", cfgText)
	}
	if strings.Contains(cfgText, "/stale/bin") || strings.Contains(cfgText, "[mcp_servers.agentbridge.env]") {
		t.Fatalf("stale agentbridge table was not replaced: %s", cfgText)
	}
	if !strings.Contains(cfgText, "[mcp_servers.agentbridge]\ncommand = "+tomlString(wsPluginBin)) ||
		!strings.Contains(cfgText, tomlString(workspace)) {
		t.Fatalf("unexpected agentbridge config entry:\n%s", cfgText)
	}

	out.Reset()
	if err := doctorCmd([]string{"--workspace", workspace}, &out, &stderr); err != nil {
		t.Fatalf("workspace doctor failed: %v", err)
	}
	report := out.String()
	if !strings.Contains(report, "[OK]   Codex project MCP") || !strings.Contains(report, "[OK]   Codex hooks") || !strings.Contains(report, "[OK]   Codex $agy skill") {
		t.Fatalf("unexpected workspace doctor report:\n%s", report)
	}

	out.Reset()
	if err := uninstallCmd([]string{"--workspace", workspace}, &out, &stderr); err != nil {
		t.Fatalf("workspace uninstall failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workspace, ".agents")); !os.IsNotExist(err) {
		t.Fatalf("empty .agents dir should be cleaned up: %v", err)
	}
	cfgBytes, err = os.ReadFile(existingConfig)
	if err != nil {
		t.Fatalf("uninstall removed unrelated project config.toml: %v", err)
	}
	if strings.Contains(string(cfgBytes), "agentbridge") || !strings.Contains(string(cfgBytes), "[mcp_servers.other]") {
		t.Fatalf("unexpected config.toml after uninstall:\n%s", string(cfgBytes))
	}
	hooksBytes, err := os.ReadFile(existingHooks)
	if err != nil {
		t.Fatalf("uninstall removed unrelated project hooks.json: %v", err)
	}
	if strings.Contains(string(hooksBytes), "agentbridge") || !strings.Contains(string(hooksBytes), "echo custom") {
		t.Fatalf("unexpected hooks.json after uninstall:\n%s", string(hooksBytes))
	}

	// Uninstall when config.toml only held agentbridge should remove config.toml and empty .codex.
	wsOnly := filepath.Join(t.TempDir(), "only-agentbridge")
	if err := os.MkdirAll(wsOnly, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := installCmd([]string{"--workspace", wsOnly, "--binary", fakeBin}, &out, &stderr); err != nil {
		t.Fatalf("install wsOnly failed: %v", err)
	}
	if err := uninstallCmd([]string{"--workspace", wsOnly}, &out, &stderr); err != nil {
		t.Fatalf("uninstall wsOnly failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wsOnly, ".codex")); !os.IsNotExist(err) {
		t.Fatalf("empty .codex dir should be removed after uninstall: %v", err)
	}
}
