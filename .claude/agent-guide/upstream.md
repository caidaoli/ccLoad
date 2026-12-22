# 上游提供商契约

只读取本次涉及的提供商文件。通用协议转换见 [protocol.md](protocol.md)，故障切换及 OAuth 凭证终态禁用见 [proxy.md](proxy.md)，配额累计见 [billing.md](billing.md)。省略目录的 app 文件位于 `internal/app/`；文中的渠道禁用、连接轮换等跨专题机制按这些链接查阅。

审查或修改 wire 形态、指纹、签名及发送前处理时，先读该提供商文件记录的参照上游固定提交（如"对照来源"）中的对应实现，列出其完整分支表后再与本地比对，不凭推理判定"方向错误"。本地的典型偏差是只移植了命中当前场景的分支。

移植 CLIProxyAPI 新版本的运行时修复走 `/sync-cliproxy-core`（Codex 用 `$sync-cliproxy-core`），按版本区间逐 commit 审查，不单独挑选。

| 提供商 | 契约 |
| --- | --- |
| Accio | [upstream/accio.md](upstream/accio.md) |
| Qoder | [upstream/qoder.md](upstream/qoder.md) |
| CodeBuddy | [upstream/codebuddy.md](upstream/codebuddy.md) |
| OpenCode Zen / Zen Go | [upstream/opencode.md](upstream/opencode.md) |
| Codex | [upstream/codex.md](upstream/codex.md) |
| Cursor | [upstream/cursor.md](upstream/cursor.md) |
| Loomy | [协议依据](../../internal/loomyauth/UPSTREAM.md) |
| Z.ai / BigModel | [upstream/zai.md](upstream/zai.md) |
| Antigravity | [upstream/antigravity.md](upstream/antigravity.md) |
| Vertex | [upstream/vertex.md](upstream/vertex.md) |
| OAuth 全局上游地址、登录代理、认证文件批量导入 | [upstream/oauth.md](upstream/oauth.md) |
| xAI | [upstream/xai.md](upstream/xai.md) |
| Anthropic / Claude Code | [upstream/anthropic.md](upstream/anthropic.md) |
