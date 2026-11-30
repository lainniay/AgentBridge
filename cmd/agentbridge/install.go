package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/lainniay/AgentBridge/internal/api"
	"github.com/lainniay/AgentBridge/internal/hub"
	"github.com/lainniay/AgentBridge/plugins"
)

func defaultPluginDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gemini", "config", "plugins", "agentbridge"), nil
}

func defaultCodexHome() (string, error) {
	if v := strings.TrimSpace(os.Getenv("CODEX_HOME")); v != "" {
		return filepath.Abs(v)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".codex"), nil
}

type installTargets struct {
	workspace   string
	pluginDir   string
	codexSkill  string
	codexConfig string
	codexHome   string
}

func resolveInstallTargets(flags *flag.FlagSet, workspace, pluginDir, codexHome string, requireWorkspaceDir bool) (installTargets, error) {
	explicit := make(map[string]bool)
	flags.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})

	ws := strings.TrimSpace(workspace)
	if ws != "" {
		if explicit["plugin-dir"] {
			return installTargets{}, errors.New("--workspace cannot be combined with --plugin-dir")
		}
		if explicit["codex-home"] {
			return installTargets{}, errors.New("--workspace cannot be combined with --codex-home")
		}
		absWS, err := filepath.Abs(ws)
		if err != nil {
			return installTargets{}, err
		}
		if requireWorkspaceDir {
			info, err := os.Stat(absWS)
			if err != nil {
				return installTargets{}, fmt.Errorf("workspace %s: %w", absWS, err)
			}
			if !info.IsDir() {
				return installTargets{}, fmt.Errorf("workspace %s is not a directory", absWS)
			}
		}
		defCodex, err := defaultCodexHome()
		if err != nil {
			return installTargets{}, err
		}
		return installTargets{
			workspace:   absWS,
			pluginDir:   filepath.Join(absWS, ".agents", "plugins", "agentbridge"),
			codexSkill:  filepath.Join(absWS, ".agents", "skills", "agy", "SKILL.md"),
			codexConfig: filepath.Join(absWS, ".codex", "config.toml"),
			codexHome:   defCodex,
		}, nil
	}

	dstPlugin, err := filepath.Abs(pluginDir)
	if err != nil {
		return installTargets{}, err
	}
	dstCodex, err := filepath.Abs(codexHome)
	if err != nil {
		return installTargets{}, err
	}
	return installTargets{
		pluginDir:  dstPlugin,
		codexSkill: filepath.Join(dstCodex, "skills", "agy", "SKILL.md"),
		codexHome:  dstCodex,
	}, nil
}

func installCmd(args []string, out, stderr io.Writer) error {
	defPlugin, err := defaultPluginDir()
	if err != nil {
		return err
	}
	defCodex, err := defaultCodexHome()
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet("install", flag.ContinueOnError)
	flags.SetOutput(stderr)
	workspace := flags.String("workspace", "", "install strictly inside a single workspace instead of global user directories")
	pluginDir := flags.String("plugin-dir", defPlugin, "Antigravity plugin install directory")
	codexHome := flags.String("codex-home", defCodex, "Codex home directory (defaults to $CODEX_HOME or ~/.codex)")
	binaryPath := flags.String("binary", "", "source agentbridge binary (defaults to current executable)")
	skipCodexMCP := flags.Bool("skip-codex-mcp", false, "skip registering agentbridge MCP in Codex")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected install arguments")
	}

	targets, err := resolveInstallTargets(flags, *workspace, *pluginDir, *codexHome, true)
	if err != nil {
		return err
	}

	srcBin := *binaryPath
	if srcBin == "" {
		srcBin, err = os.Executable()
		if err != nil {
			return fmt.Errorf("locate executable: %w", err)
		}
	}
	srcBin, err = filepath.Abs(srcBin)
	if err != nil {
		return err
	}

	dstBin := filepath.Join(targets.pluginDir, "bin", "agentbridge")
	if err := copyBinaryAtomically(srcBin, dstBin); err != nil {
		return fmt.Errorf("install binary: %w", err)
	}
	if err := extractTree(plugins.Assets, "antigravity", targets.pluginDir); err != nil {
		return fmt.Errorf("install Antigravity plugin: %w", err)
	}
	// Remove legacy sidecar panel directory if upgrading from an older version.
	_ = os.RemoveAll(filepath.Join(targets.pluginDir, "sidecars"))

	skillBytes, err := fs.ReadFile(plugins.Assets, "codex/skills/agy/SKILL.md")
	if err != nil {
		return fmt.Errorf("read embedded Codex skill: %w", err)
	}
	if err := writeFileAtomically(targets.codexSkill, skillBytes, 0o644); err != nil {
		return fmt.Errorf("install Codex skill: %w", err)
	}

	mcpStatus := "skipped (--skip-codex-mcp)"
	if !*skipCodexMCP {
		if targets.workspace != "" {
			if err := upsertCodexProjectMCP(targets.codexConfig, dstBin, targets.workspace); err != nil {
				return fmt.Errorf("configure Codex project MCP: %w", err)
			}
			mcpStatus = fmt.Sprintf("configured in %s (requires trusted project in Codex)", targets.codexConfig)
		} else {
			mcpStatus = configureCodexMCP(targets.codexHome, dstBin)
		}
	}

	abHome, _ := hub.HomeDir("")
	fmt.Fprintf(out, "Installed AgentBridge:\n")
	if targets.workspace != "" {
		fmt.Fprintf(out, "  Workspace:          %s\n", targets.workspace)
	}
	fmt.Fprintf(out, "  Binary:             %s\n", dstBin)
	fmt.Fprintf(out, "  Antigravity plugin: %s\n", targets.pluginDir)
	fmt.Fprintf(out, "  Codex skill ($agy): %s\n", targets.codexSkill)
	fmt.Fprintf(out, "  Codex MCP:          %s\n", mcpStatus)
	fmt.Fprintf(out, "  AGENTBRIDGE_HOME:   %s\n", abHome)
	fmt.Fprintf(out, "\nStart daemon (or add to your own service manager):\n  %q daemon\n", dstBin)
	return nil
}

func uninstallCmd(args []string, out, stderr io.Writer) error {
	defPlugin, err := defaultPluginDir()
	if err != nil {
		return err
	}
	defCodex, err := defaultCodexHome()
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	flags.SetOutput(stderr)
	workspace := flags.String("workspace", "", "uninstall from a single workspace")
	pluginDir := flags.String("plugin-dir", defPlugin, "Antigravity plugin install directory")
	codexHome := flags.String("codex-home", defCodex, "Codex home directory")
	purge := flags.Bool("purge", false, "also delete AGENTBRIDGE_HOME state and blackboards")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected uninstall arguments")
	}

	targets, err := resolveInstallTargets(flags, *workspace, *pluginDir, *codexHome, false)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(targets.pluginDir); err != nil {
		return fmt.Errorf("remove plugin directory: %w", err)
	}
	if err := os.RemoveAll(filepath.Dir(targets.codexSkill)); err != nil {
		return fmt.Errorf("remove Codex skill: %w", err)
	}
	if targets.workspace != "" {
		if err := removeCodexProjectMCP(targets.codexConfig); err != nil {
			return fmt.Errorf("remove Codex project MCP: %w", err)
		}
		pruneEmptyDirs(
			filepath.Dir(targets.pluginDir),
			filepath.Dir(filepath.Dir(targets.codexSkill)),
			filepath.Join(targets.workspace, ".agents"),
		)
		fmt.Fprintf(out, "Removed workspace AgentBridge setup (%s).\n", targets.workspace)
	} else {
		if codexBin, err := exec.LookPath("codex"); err == nil {
			cmd := exec.Command(codexBin, "mcp", "remove", "agentbridge")
			cmd.Env = withEnv(os.Environ(), "CODEX_HOME", targets.codexHome)
			_ = cmd.Run()
		}
		fmt.Fprintf(out, "Removed Antigravity plugin (%s) and Codex $agy skill.\n", targets.pluginDir)
	}
	if *purge {
		abHome, err := hub.HomeDir("")
		if err != nil {
			return err
		}
		if err := os.RemoveAll(abHome); err != nil {
			return fmt.Errorf("purge AGENTBRIDGE_HOME: %w", err)
		}
		fmt.Fprintf(out, "Purged AGENTBRIDGE_HOME (%s).\n", abHome)
	}
	return nil
}

func doctorCmd(args []string, out, stderr io.Writer, endpoint string) error {
	defPlugin, err := defaultPluginDir()
	if err != nil {
		return err
	}
	defCodex, err := defaultCodexHome()
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet("doctor", flag.ContinueOnError)
	flags.SetOutput(stderr)
	workspace := flags.String("workspace", "", "check a single-workspace installation")
	pluginDir := flags.String("plugin-dir", defPlugin, "Antigravity plugin install directory")
	codexHome := flags.String("codex-home", defCodex, "Codex home directory")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected doctor arguments")
	}

	targets, err := resolveInstallTargets(flags, *workspace, *pluginDir, *codexHome, false)
	if err != nil {
		return err
	}

	abHome, err := hub.HomeDir("")
	if err != nil {
		return err
	}
	printCheck := func(level, label, detail string) {
		fmt.Fprintf(out, "%-6s %-22s %s\n", "["+level+"]", label, detail)
	}

	printCheck("OK", "AGENTBRIDGE_HOME", abHome)
	if targets.workspace != "" {
		printCheck("OK", "Workspace", targets.workspace)
	}
	if _, err := os.Stat(filepath.Join(targets.pluginDir, "bin", "agentbridge")); err == nil {
		printCheck("OK", "Plugin binary", filepath.Join(targets.pluginDir, "bin", "agentbridge"))
	} else {
		printCheck("FAIL", "Plugin binary", "missing (run `agentbridge install`)")
	}
	if _, err := os.Stat(filepath.Join(targets.pluginDir, "hooks.json")); err == nil {
		printCheck("OK", "Antigravity plugin", targets.pluginDir)
	} else {
		printCheck("FAIL", "Antigravity plugin", "hooks.json missing")
	}
	if _, err := os.Stat(targets.codexSkill); err == nil {
		printCheck("OK", "Codex $agy skill", targets.codexSkill)
	} else {
		printCheck("WARN", "Codex $agy skill", "missing (run `agentbridge install`)")
	}
	if targets.workspace != "" {
		if hasTomlTableFile(targets.codexConfig, "mcp_servers.agentbridge") {
			printCheck("OK", "Codex project MCP", targets.codexConfig)
		} else {
			printCheck("FAIL", "Codex project MCP", fmt.Sprintf("missing [mcp_servers.agentbridge] in %s", targets.codexConfig))
		}
	}
	if _, err := os.Stat(filepath.Join(targets.codexHome, "sessions")); err == nil {
		detail := filepath.Join(targets.codexHome, "sessions")
		if _, idxErr := os.Stat(filepath.Join(targets.codexHome, "session_index.jsonl")); idxErr == nil {
			detail += " (session_index.jsonl present)"
		}
		printCheck("OK", "Codex sessions", detail)
	} else {
		printCheck("WARN", "Codex sessions", fmt.Sprintf("%s not found (check CODEX_HOME)", filepath.Join(targets.codexHome, "sessions")))
	}
	if sqlitePath, err := exec.LookPath("sqlite3"); err == nil {
		printCheck("OK", "sqlite3", sqlitePath)
	} else {
		printCheck("WARN", "sqlite3", "not in PATH (Antigravity workspace titles unavailable)")
	}

	client := httpClient(2*time.Second, 500*time.Millisecond)
	defer client.CloseIdleConnections()
	resp, err := client.Get(endpoint + "/healthz")
	if err != nil {
		printCheck("FAIL", "Daemon", fmt.Sprintf("not listening at %s (%v)", endpoint, err))
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		printCheck("FAIL", "Daemon", fmt.Sprintf("%s returned %s", endpoint, resp.Status))
		return nil
	}
	var health struct {
		Status   string              `json:"status"`
		Home     string              `json:"home"`
		Rooms    int                 `json:"rooms"`
		Watchers []api.WatcherStatus `json:"watchers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		printCheck("WARN", "Daemon", fmt.Sprintf("listening at %s (legacy /healthz payload)", endpoint))
		return nil
	}
	printCheck("OK", "Daemon", fmt.Sprintf("listening at %s (home=%s, rooms=%d, watchers=%d)", endpoint, health.Home, health.Rooms, len(health.Watchers)))
	for _, w := range health.Watchers {
		if w.LastError != "" {
			printCheck("WARN", "Watcher "+w.Provider, fmt.Sprintf("session=%s error=%s", w.SessionID, w.LastError))
		}
	}
	return nil
}

func configureCodexMCP(codexHome, binPath string) string {
	codexBin, err := exec.LookPath("codex")
	if err != nil {
		return fmt.Sprintf("codex CLI not in PATH; add manually to %s:\n    [mcp_servers.agentbridge]\n    command = %s\n    args = [\"mcp-stdio\", \"--provider\", \"codex\", \"--workspace\", \".\"]",
			filepath.Join(codexHome, "config.toml"), tomlString(binPath))
	}
	env := withEnv(os.Environ(), "CODEX_HOME", codexHome)
	rm := exec.Command(codexBin, "mcp", "remove", "agentbridge")
	rm.Env = env
	_ = rm.Run()

	add := exec.Command(codexBin, "mcp", "add", "agentbridge", "--", binPath, "mcp-stdio", "--provider", "codex", "--workspace", ".")
	add.Env = env
	if out, err := add.CombinedOutput(); err != nil {
		return fmt.Sprintf("failed (%v: %s)", err, strings.TrimSpace(string(out)))
	}
	return "registered via `codex mcp add`"
}

func upsertCodexProjectMCP(configPath, binPath, workspace string) error {
	existing, err := os.ReadFile(configPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	base, _ := removeTomlTable(string(existing), "mcp_servers.agentbridge")
	base = strings.TrimRight(base, " \t\r\n")
	section := fmt.Sprintf(
		"[mcp_servers.agentbridge]\ncommand = %s\nargs = [\"mcp-stdio\", \"--provider\", \"codex\", \"--workspace\", %s]\n",
		tomlString(binPath), tomlString(workspace),
	)
	content := section
	if base != "" {
		content = base + "\n\n" + section
	}
	return writeFileAtomically(configPath, []byte(content), 0o644)
}

func removeCodexProjectMCP(configPath string) error {
	existing, err := os.ReadFile(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	remaining, removed := removeTomlTable(string(existing), "mcp_servers.agentbridge")
	if !removed {
		return nil
	}
	if strings.TrimSpace(remaining) == "" {
		if err := os.Remove(configPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		pruneEmptyDirs(filepath.Dir(configPath))
		return nil
	}
	return writeFileAtomically(configPath, []byte(strings.TrimRight(remaining, " \t\r\n")+"\n"), 0o644)
}

func hasTomlTableFile(path, target string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		if table, ok := parseTomlTableHeader(line); ok && table == target {
			return true
		}
	}
	return false
}

func removeTomlTable(content, target string) (string, bool) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	kept := make([]string, 0, len(lines))
	skipping := false
	removed := false
	for _, line := range lines {
		if table, ok := parseTomlTableHeader(line); ok {
			if table == target || strings.HasPrefix(table, target+".") {
				skipping = true
				removed = true
				continue
			}
			skipping = false
		}
		if skipping {
			continue
		}
		if removed && strings.TrimSpace(line) == "" && len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "" {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n"), removed
}

func parseTomlTableHeader(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "[[") {
		return "", false
	}
	end := -1
	inDouble := false
	inSingle := false
	escape := false
	for i := 1; i < len(trimmed); i++ {
		c := trimmed[i]
		if inDouble {
			if escape {
				escape = false
				continue
			}
			if c == '\\' {
				escape = true
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case ']':
			end = i
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return "", false
	}
	rest := strings.TrimSpace(trimmed[end+1:])
	if rest != "" && !strings.HasPrefix(rest, "#") {
		return "", false
	}
	return normalizeTomlKey(trimmed[1:end])
}

func normalizeTomlKey(raw string) (string, bool) {
	var parts []string
	var cur strings.Builder
	hasToken := false
	inDouble := false
	inSingle := false
	escape := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inDouble {
			if escape {
				cur.WriteByte(c)
				escape = false
				continue
			}
			if c == '\\' {
				escape = true
				continue
			}
			if c == '"' {
				inDouble = false
				continue
			}
			cur.WriteByte(c)
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
				continue
			}
			cur.WriteByte(c)
			continue
		}
		switch c {
		case ' ', '\t':
			continue
		case '.':
			if !hasToken {
				return "", false
			}
			parts = append(parts, cur.String())
			cur.Reset()
			hasToken = false
		case '"':
			inDouble = true
			hasToken = true
		case '\'':
			inSingle = true
			hasToken = true
		default:
			cur.WriteByte(c)
			hasToken = true
		}
	}
	if inDouble || inSingle || !hasToken {
		return "", false
	}
	parts = append(parts, cur.String())
	return strings.Join(parts, "."), true
}

func tomlString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func pruneEmptyDirs(dirs ...string) {
	for _, dir := range dirs {
		if dir != "" {
			_ = os.Remove(dir)
		}
	}
}

func withEnv(base []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(base)+1)
	for _, entry := range base {
		if !strings.HasPrefix(entry, prefix) {
			out = append(out, entry)
		}
	}
	return append(out, prefix+value)
}

func copyBinaryAtomically(src, dst string) error {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return err
	}
	if dstInfo, err := os.Stat(dst); err == nil && os.SameFile(srcInfo, dstInfo) {
		return nil
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return writeFileAtomically(dst, data, 0o755)
}

func extractTree(src fs.FS, root, dstDir string) error {
	return fs.WalkDir(src, root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		data, err := fs.ReadFile(src, path)
		if err != nil {
			return err
		}
		return writeFileAtomically(filepath.Join(dstDir, rel), data, 0o644)
	})
}

func writeFileAtomically(dst string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(data)
	err = errors.Join(writeErr, tmp.Chmod(mode), tmp.Sync(), tmp.Close())
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}
