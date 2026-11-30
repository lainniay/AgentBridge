# AgentBridge

本地、对等（Peer-to-Peer）的多 Agent 协作桥接系统，连接 **Antigravity** 与 **Codex** 的原生会话。

- **原生 Harness 优先**：每个模型继续运行在各自效果最佳的原生 Harness 中，只在高层对话意图与结论层共享黑板。
- **按需绑定、不绑即透明**：未绑定时零上下文污染、零工作区文件侵入；所有黑板与状态存放在 `${AGENTBRIDGE_HOME:-$HOME/.agentbridge}/`。
- **零第三方依赖单二进制**：内置 Antigravity 插件与 Codex Skill，一条命令完成安装。

## 安装与自检

```sh
go install github.com/lainniay/AgentBridge/cmd/agentbridge@latest
agentbridge install
```

或从源码目录构建安装：

```sh
go build -o ./agentbridge ./cmd/agentbridge
./agentbridge install
```

`agentbridge install` 为**纯无常驻进程（Daemonless）**架构，会自动：
1. 安装二进制与 Antigravity 插件（`plugin.json`、`hooks.json`、`mcp_config.json`、`/codex` Skill）到 `~/.gemini/config/plugins/agentbridge/`；
2. 安装 Codex `$agy` Skill 与 `UserPromptSubmit`/`Stop` Hook 到 `${CODEX_HOME:-$HOME/.codex}/`（`hooks.json` 保留用户既有 Hook）；
3. 若本机 `codex` CLI 可用，自动通过 `codex mcp add` 注册 `agentbridge` MCP，并在所有生成的配置中固化当前 `--home` 与 `--codex-home` 路径。

如果希望**双端都严格限定在单个项目内**（不写全局 `~/.gemini` 与 `$CODEX_HOME`），可使用 `--workspace`：

```sh
agentbridge install --workspace /path/to/project
agentbridge doctor --workspace /path/to/project
agentbridge uninstall --workspace /path/to/project
```

这会将 Antigravity 插件装到 `<workspace>/.agents/plugins/agentbridge/`、Codex `$agy` Skill 装到 `<workspace>/.agents/skills/agy/SKILL.md`，并将 `[mcp_servers.agentbridge]` 与 `UserPromptSubmit`/`Stop` Hook 写入 `<workspace>/.codex/config.toml` 和 `<workspace>/.codex/hooks.json`（Codex 仅在受信任项目中加载项目级 `.codex/` 配置）。

自检配置与当前房间状态（无需启动任何后台 Daemon）：

```sh
agentbridge doctor
```

## 日常使用

- **在 Antigravity 中**：输入 `/codex`（选择当前工作区的 Codex 会话绑定）、`/codex latest` 或 `/codex unlink`。
- **在 Codex 中**：输入 `$agy`（选择当前工作区的 Antigravity 会话绑定）、`$agy latest` 或 `$agy unlink`。
- **同步增量**：两端均通过 `bridge_read` 读取对端新增正文（支持 `mode="diff"|"full"|"path"` 与 `limit`/`after_seq`/`before_seq` 翻页），通过 `bridge_status` 查看绑定与未读状态。
- **无状态单次直读（免绑定）**：随时调用 `bridge_peek(provider, session_id="latest"|<id>, turns=3)` 直接列出或读取工作区内其他会话（含同端历史会话）的最近几轮正文，不创建房间也不修改 `state.json`。
- **终端快捷命令**：
  ```sh
  agentbridge link --latest --workspace "$PWD"
  agentbridge status --workspace "$PWD"
  agentbridge peek --workspace "$PWD" --provider antigravity --session latest --turns 3
  agentbridge unlink --room <id或前缀>   # 或 --all
  agentbridge prune                      # 清理原生会话已失效的僵尸房间
  agentbridge uninstall                  # 加 --purge 同时清理 AGENTBRIDGE_HOME
  ```

## 架构规范

详见 [AGENTS.md](./AGENTS.md)。
