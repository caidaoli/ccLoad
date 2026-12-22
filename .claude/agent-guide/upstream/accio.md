# Accio

- 推理 429 明确报 `quota exhausted` 时，有效的自定义冷却规则优先。默认先冷却当前实际上游模型 10 分钟，同一渠道在该轮只在后台请求一次 `GET /api/entitlement/quota`。若 `usagePercent == 100` 且 `refreshCountdownSeconds` 给出有效的未来截止时间，按该时刻校准同轮模型并冷却整个账号；确认的窗口到期前不参与全冷却兜底。其他查询结果保留临时冷却，`blocked by sentinel rate limit` 继续走普通 429 退避。
- 所有出站接口统一使用不含 ccLoad 标识的标准 Chrome UA，共用 JSON Content-Type/Accept、`Accept-Language/x-language: en`、`x-platform: desktop`、`x-os`（macOS 为 `macos`）、`x-app-version: 0.34.4` 与地区头；推理另设 SSE Accept、`version: 0.34.4` 和 `appKey: OneChat`。2026-11-07 国际版同账号同出口对照：推理 `undici` 返回 `Bxpunish: 1` HTML，仅换 UA 可恢复 SSE，只改版本或 appKey 仍被拦截；不再保留 `undici` 或 Go 默认 UA。控制面错误展示真实 HTTP 状态与数字业务码，重试分类仍用归一状态，不回显原始响应消息。
- Accio 先将 `system` / `developer` 文本中的 `Claude`、`Codex` 大小写敏感替换为 `Accio`，再复用 `antigravity_sensitive_words`。后者仅处理 `system` / `developer` 消息字符串和 text 内容块；在渠道请求体规则之后、ADK 编码之前插入零宽字符，正常代理与管理测试共用入口。空数组只禁用零宽处理，名称替换仍生效；敏感词配置修改后重启生效。
- `accio_oauth` 对 Registry 暴露逻辑 OpenAI Chat。支持显式 `region=cn|global` 的 PKCE 网页授权及 canonical/官方 camelCase JSON 凭据导入，无签到；按地区与用户标识账号。重新导入保留模型配置，目录批量导入按身份去重。
- 网页授权复用 Codex OAuth 管理器的启动、回调、状态、取消及生命周期：国内登录 `www.accio-ai.com/login`，国际登录 `www.accio.com/login`，客户端 `accio-work`；随机本机端口接收 `/auth/callback-accio`，远程部署可提交完整回调 URL。`return_url` 与换码 `redirectUri` 逐字相同；state 一次性消费，PKCE verifier 留在服务端。
- 国内国际共用 `phoenix-gw.alibaba.com`，`x-package-region` 分别为 `CN` / `GLOBAL`。用户资料 `/api/auth/userinfo` 使用 POST JSON `accessToken`（2026-10-20 实测纠正参考项目 GET 导致的 405）。额度与订阅 GET 使用 query `accessToken`，刷新 POST 使用 body `accessToken/refreshToken`，不携带 Bearer。
- 代理临期一分钟刷新。管理端查额度和订阅先用现有访问令牌，即使本地已到期也只在上游返回 401/403 且存在刷新令牌时刷新并重查一次。刷新响应的 `userId` / `user_id` 与原账号冲突时，用返回的访问令牌查询 `userinfo`，确认仍是原账号才保存。令牌值相同也可延长有效期。singleflight 合并并发刷新，CAS 保留并发写入的额度快照。
- 目录 `POST /api/llm/config` 获取可见对话模型，公开 ID 与推理 body 的 `model` 统一使用目录 `modelName`，列表按名称去重、不生成编码重定向，缺少名称的条目跳过。不解析或匹配 `modelCode`，旧编码重定向不兼容；不使用静态别名或兜底模型。目录按渠道/地区/用户缓存一小时并绑定访问令牌指纹，避免换凭据仍用旧能力。
- `accio_wire.go` 在统一出站边界构造 ADK `/api/adk/llm/generateContent?sg_k=md5(request_id)` 请求；认证 token 仅放实际请求体，逻辑请求留给调试/重试/转换。消息、工具及思考参数转原生字段，思考落点由模型目录 `protocol` 决定。
- Accio 会话字段 `session_key`、`conversation_id/name` 在跨协议转换后、渠道 BodyRules 前从原始 body 补回；接受驼峰及 `session_id/sessionId` 别名，按原生名优先取首个非空字符串并去首尾空白。非字符串报错；重试不恢复规则已删除的字段，不从头部推导会话。每次 `request_id/message_id` 仍独立生成。
- 推理携带 `utdid`：官方 JSON 的 `utdid/deviceId` 保存为 `device_id`；缺少时按地区+已验证用户标识派生稳定 desktop 标识，刷新令牌不改变设备身份，重新授权缺项保留已有设备值。2026-10-20 实测缺该头会返回 HTTP 200 HTML + `Bxpunish: 1`；补头后进入真实 SSE，但测试环境仍收到业务码 555 / sentinel rate limit（映射429）。管理测试诊断记录实际原生请求，body token 与设备头脱敏；网关挑战先分类为502并剔除挑战Cookie/跳转地址，不误报EOF或刷新令牌。
- 官方 `sgcookie/sgCookie` 经导入、OAuth 换码和刷新保存为可选 `sgcookie`，仅随推理发送同名头并在调试输出脱敏；缺项保留已有值，拒绝超过4096字节或非可见 ASCII 的值。刷新期间仅更新 cookie 时保留最新 cookie 并发布已轮换令牌，不能把 cookie 更新误判为新授权而丢弃已消费刷新令牌的结果。
- 正常推理响应为 SSE，转换成 Chat SSE 后复用现有协议转换及非流式聚合器；空 `content` 对象允许缺少 `parts` 或 `parts: null`，仍处理同帧终态与 usage，除 `null` 外的非数组 `parts` 拒绝。保留工具参数与 usage，缺失终态的 EOF 返回错误，已有输出后不重放。原生业务错误映射 401/429/502，SSE 错误携带顶层 status 供通用分类器识别。
- 普通 `text` 中的 `<think>` / `<thinking>` 按流状态拆为正文和 `reasoning_content`，支持标签跨原生帧；`thought: true` 的结构化思考保持原文。工具、结构化思考和流终止前排空残留标签片段，保留输出顺序、签名与错误终态；管理测试页使用相同解析器。
- 额度以百分比窗口展示，订阅字段保留原单位；只保存安全 `oauth_usage` 快照，不进入 USD 窗口成本账本。控制面错误不回显令牌/query URL，禁止跟随重定向。
- 参考提交及独立实现边界见 `internal/accioauth/UPSTREAM.md`；使用说明见 `docs/guide/accio.zh-CN.md`。
