# 使用说明

**[English](usage.md) | 简体中文** · [← 返回 README](../../README.zh-CN.md)

配置完成后即可通过兼容 API 调用：

## API 代理

**Claude API 代理（需授权）**：

先在 Web 界面配置 API 令牌，然后按 Claude API 兼容接口调用：

```bash
curl -X POST http://localhost:8080/v1/messages \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer your-api-token" \
  -H "anthropic-version: 2023-06-01" \
  -d '{
    "model": "claude-sonnet-4-6",
    "max_tokens": 1024,
    "messages": [
      {
        "role": "user",
        "content": "Hello, Claude!"
      }
    ]
  }'
```

**OpenAI 兼容 API 代理（Chat Completions）**：

OpenAI SDK 只需替换 `base_url` 即可接入，业务代码无需改动：

```bash
curl -X POST http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer your-api-token" \
  -d '{
    "model": "gpt-4o",
    "messages": [
      {
        "role": "user",
        "content": "Hello!"
      }
    ]
  }'
```

**图像生成（Images API）**：

`POST /v1/images/generations` 兼容 OpenAI Images 接口，请求体上限独立由 `max_image_body_bytes` 控制。渠道模型是 `grok-4.6` 及之后的 xAI 对话模型时，ccLoad 会把请求自动桥接成 xAI Responses 的 `image_generation` 工具调用：非流请求聚合为标准 Images JSON，流式请求输出 `partial_image` / `completed` SSE 事件。

**Codex CLI 接入（推荐配置）**：

为 ccLoad 定义自定义 provider，并用 `model_provider` 选中它。

```toml
# ~/.codex/config.toml
model_provider = "ccload"   # 顶层配置，必须写在任何 [...] 段落之前

[model_providers.ccload]
name = "OpenAI"
base_url = "http://localhost:8080/v1"
wire_api = "responses"
experimental_bearer_token = "your-api-token"
supports_websockets = true
```

把 `your-api-token` 换成 ccLoad 令牌，Codex 会直接使用该令牌，无需登录。令牌以明文保存在 `config.toml` 中。设置 `supports_websockets = true` 为自定义 provider 启用 Responses WebSocket。自定义 provider 不发送 `version` 头，Codex 后端因此不会按模型的 `minimal_client_version` 拦截这些请求。

在 Codex 的 `/model` 中选择工作模式。Ultra 需要客户端 0.144.0 及以上，GPT-6.3 Astra 的 Persistent 需要 0.177.0 及以上。只有同一模型名下的所有可用路由都支持该模式时，目录才会显示它。可使用支持该模式的 Codex OAuth 账号，或把兼容中转的上游协议明确设为 `codex`。直连 `api.openai.com` 的 API Key 使用另一种 Persistent 请求格式，目录不显示该模式。

**Codex Responses WebSocket**：

下游 WebSocket 和上游 WebSocket 是两个独立开关：认证后的客户端始终可以升级 `GET /v1/responses`，也可以使用 Codex 直连别名 `GET /v1/codex/responses` 或 `GET /backend-api/codex/responses`；渠道的 `websockets` 只决定 ccLoad 是否尝试连接原生 Codex 上游 WebSocket。未启用该字段的渠道仍可通过 HTTP/SSE 桥接参与候选和故障切换。

在 `/web/channels.html` 中选择包含 Codex 能力 URL 的渠道，勾选“原生 WebSocket”并点击“检测”即可启用。使用 Admin API 时对应的关键字段如下；URL 仍填写 `http://` 或 `https://` 地址，ccLoad 会在原生 WS 请求时转换为 `ws://` 或 `wss://`：

```json
{
  "urls": [{"url": "https://upstream.example.com", "protocols": ["codex"]}],
  "websockets": true
}
```

以 `websocat` 为例连接下游：

```bash
websocat \
  -H='Authorization: Bearer your-api-token' \
  -H='Session-Id: stable-conversation-id' \
  ws://localhost:8080/v1/responses
```

连接后发送文本帧。第一轮必须使用 `response.create` 并包含 `model`；后续轮次可使用 `response.append` 和上一轮返回的 `response.id`：

```json
{"type":"response.create","model":"your-model","input":[{"type":"message","role":"user","content":"Hello"}]}
```

```json
{"type":"response.append","previous_response_id":"resp_xxx","input":[{"type":"message","role":"user","content":"Continue"}]}
```

客户端持续读取 Responses 事件，直到收到 `response.completed`、`response.done`、`response.incomplete`、`response.failed` 或 `error`。只支持文本帧；二进制帧会返回 `unsupported_frame`。

故障切换只处理分类为可重试的 Key、模型或渠道级上游错误。客户端参数错误、无法转换的请求和消息过大不会切换。跨 Key、URL、渠道或传输的切换只发生在下游尚未提交任何可见的非心跳事件时；原生 WS 在同一上游上的一次内部重连使用下面单独说明的语义边界。

| 当前上游 | 后续动作 | ccLoad 行为 | 客户端行为 |
|---|---|---|---|
| HTTP/SSE 在提交可见事件前失败 | 切换到另一个 HTTP/SSE 候选 | 内部切换并重放完整 transcript | 无需处理 |
| 原生 WS 连接中断或 `previous_response_not_found`，且尚无语义事件 | 重连同一上游 | 内部重连一次并重放完整 transcript | 无需处理 |
| 原生 WS 在提交可见事件前失败 | 切换到 HTTP/SSE 或另一个原生 WS 候选 | 内部切换并重放完整 transcript | 无需处理 |
| 原生 WS 握手被拒绝或握手 EOF | 回退同渠道、同 Key、同 URL 的 HTTP/SSE | 内部回退并重放完整 transcript | 无需处理 |
| HTTP/SSE | 下一候选是原生 WS | 发送 `502/server_error/upstream_unavailable`，随后以 close code `1011` 关闭下游 | 使用相同会话标识重连，并发送不带 `previous_response_id` 的完整会话输入 |

原生 WS 的同一上游内部重连把 `response.created`、`response.queued` 和 `response.in_progress` 视为非语义事件，因此在这些事件之后仍可重连一次；其他事件都越过该重连边界。注意，这三个生命周期事件仍是已经提交给下游的可见事件，不能据此承诺继续跨候选切换。一旦文本、推理、工具调用或其他实际输出已经转发，ccLoad 不再切换或重放，避免重复输出、工具调用和费用。消息过大使用 close code `1009`，也不会故障切换；关闭原因会写明 `max_body_bytes` 及当前上限。过大的 WebSocket 消息和返回 413 的 HTTP 请求都不进入请求日志，请在服务日志中查看对应的 `[WARN]` 记录，其中包含路径、令牌 ID 和上限。

所有渠道上游 HTTP Transport（包括 Antigravity 按凭证隔离的 HTTP/1.1 连接池）统一开启连接复用：每主机最多保留 20 条空闲连接，空闲 90 秒后关闭。启动时按持久化渠道总数为每个 Transport 设置总空闲连接容量，即渠道数的 2 倍，最少 2、最多 1024。渠道代理和 Antigravity 凭证仍拥有隔离的 Transport，因此 1024 是单个 Transport 的上限，不是整个进程的套接字硬上限。

重连时必须使用相同的 API 令牌和稳定的 execution 请求头。`Session-Id` 表示顶层 Codex 会话；存在 `Thread-Id` 时，ccLoad 组合两个请求头建立身份，使主代理和每个子代理线程分别拥有独立的 transcript、Response ID 和 turn lock。没有 `Thread-Id` 的客户端继续使用原 `Session-Id` 契约。`prompt_cache_key`、请求体 `session_id` 及其他缓存路由提示不代表 execution session，不会触发本地串行，也不会共享本地会话状态。execution session 是单进程内存状态：新安装默认最多保留 256 个会话，进程级 transcript 有效载荷总预算为 256 MiB；已有数据库记录不迁移。空闲 TTL 继续默认 15 分钟（小内存机器可设为 10 分钟）。下游全部断开 5 分钟后，每分钟运行的清理器会关闭上游物理连接，因此实际回收时间约为 5–6 分钟，但会话 transcript 会继续保留到 TTL。稳定会话及其已提交 transcript 在 TTL 到期前绝不会因会话容量或内存预算压力被逐出。会话数达到上限时只拒绝新的会话身份，已有稳定会话仍可继续。已提交载荷超预算后，包括已有会话在内的所有新回合都会在触达上游前被拒绝。两类限制都通过 WebSocket `429/rate_limit_error/rate_limit` 事件返回；客户端应等待 TTL 回收后重试，或修改设置并重启。重启会丢失内存会话，因此客户端随后必须发送不带 `previous_response_id` 的完整会话输入。

Transcript 预算是新工作准入阈值，不是严格分配上限：已经准入的回合允许完成并提交。除已配置预算外，有限的最坏超量为 `responses_ws_max_sessions × max_body_bytes`。进程重启不会恢复会话或累计会话指标。多实例部署必须使用粘性路由保证重连命中同一实例；否则客户端应发送不带 `previous_response_id` 的完整会话输入。会话数、TTL 和 transcript 预算可在系统设置中通过 `responses_ws_max_sessions`、`responses_ws_session_ttl_minutes`、`responses_ws_max_transcript_bytes` 调整。`GET /admin/runtime-metrics` 的 `transcript_bytes` 表示当前有效载荷字节数，不包含 Go 运行时、WebSocket 缓冲区和请求处理中临时对象的开销；同一响应还提供 WebSocket 拒绝、日志队列/落库失败，以及混合存储主库同步积压、失败、丢弃和最后成功时间。

**Codex Alpha Search（仅原生透传）**：

`POST /v1/alpha/search` 接收 Codex 原生搜索请求，`model` 字段可省略。该请求族没有本地转换路径：ccLoad 会在所有模型兼容渠道上尝试 Codex 原生端点，按 URL 缓存端点缺失结果，然后切换到下一个 URL 或渠道。

```bash
curl -X POST http://localhost:8080/v1/alpha/search \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer your-api-token" \
  -d '{
    "query": "golang channels"
  }'
```

普通渠道 URL 会自动追加 `/v1/alpha/search`。精确 URL 需要设置 `exact: true`，且 `url` 已指向完整端点，例如 `{"url":"https://upstream.example.com/v1/alpha/search","exact":true,"protocols":["codex"]}`。转发前会移除 Responses 专用字段 `prompt_cache_key` 和 `prompt_cache_retention`。

## 模型思考后缀

任意协议入口都支持在模型名尾部追加思考后缀，例如 `claude-sonnet-4-6(high)`、`gpt-5.2(xhigh)`、`gemini-3.1-pro(8192)`。ccLoad 先剥离后缀完成路由，再按实际转发的上游协议把等级写进请求体的思考参数（Anthropic `thinking`、OpenAI/Codex `reasoning.effort`、Gemini `thinkingBudget`）：

- **等级**：`minimal` / `low` / `medium` / `high` / `xhigh` / `max`；超出上游模型能力时收敛到最近可用档
- **关闭**：`(none)` 或 `(0)` 关闭思考
- **自动**：`(auto)` 交由上游默认思考策略；模型启用了[动态思考等级](#动态思考等级)时改由判断结果决定
- **数字预算**：`(16384)` 等非负整数按 token 预算下发（Anthropic `budget_tokens`、Gemini `thinkingBudget`）。OpenAI/Codex 入口将 24577–32768 映射为 `xhigh`，更高预算在支持时映射为 `max`，并按模型可用档位收敛。

后缀不是模型身份：选路、鉴权、冷却、日志和发往上游的模型名一律使用基名，渠道模型列表无需登记带后缀的条目。HTTP 代理、Responses WebSocket 和管理后台的渠道测试都支持该后缀；渠道自定义请求规则晚于后缀生效，可覆盖它写入的字段。括号内容不是已知等级或非负整数的模型名（如上游真的叫 `foo(bar)`）原样透传。

## 统一决策 API

外部应用可以直接调用 `POST /v1/systemone`。在**渠道管理 → 添加 → 决策渠道**创建渠道后，用 ccLoad API 令牌发送请求，无需开启动态思考等级。将多个渠道的逻辑模型都设为 `decision-auto` 可跨提供商故障切换，也可以填写已配置的其他逻辑模型名。

```bash
curl http://localhost:8080/v1/systemone \
  -H "Authorization: Bearer your-api-token" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "decision-auto",
    "state": "I was charged twice.",
    "questions": {
      "route": {
        "type": "choice",
        "instructions": "Which team should handle this request?",
        "criteria": {"billing": "Payment issues", "support": "Other issues"}
      }
    }
  }'
```

从 `answers.route.choice` 读取所选团队。接口只返回非流式 JSON，保留原题名，按上游报告返回 `usage.input_tokens` 和 `usage.output_tokens`。请求计入调用方令牌用量。

- 通用题型为二元判断 `noul`、单选 `choice` 和评分 `score`。评分标准按数组顺序从 0 编号。建议用字符串填写指令和标准。
- Jev、vllm-sr 和自定义 System One 沿用原协议。阿里云、Gemini 与 OpenAI 将对象或数组形式的 `state` 作为 JSON 文本发送。Gemini 与 OpenAI 仅转换上述题型，无法转换 `box` 或额外的媒体字段时尝试其他可用渠道。全部候选都无法转换时返回 HTTP 400。

## 动态思考等级

系统设置 `reasoning_auto` 让一个快速决策模型按轮为指定模型挑选思考强度，默认关闭。

1. 在渠道管理点击 **添加 → 决策渠道**，选择预设（TypeSafe、Gemini、OpenAI、阿里云、vllm-sr 或自定义）并填写 API Key，编辑器会预填 URL 和 `decision-auto` → 对应模型的重定向，保存即创建 System One 渠道。普通聊天渠道判断太慢，保存设置和运行时都会拒绝。
2. 在 **设置 → 动态思考等级** 中启用，选择决策模型，勾选要启用的业务模型（精确基名，不支持通配；空名单不启用任何模型），设置判断超时（0.1–10 秒，默认 2 秒）。应用到设置后点击“保存所有更改”，立即生效，无需重启。

同一个决策模型可配置在多个 System One 渠道上。提供商按重定向后的实际模型识别，决策模型选 `decision-auto` 即可在按预设创建的多家渠道间故障切换。判断请求按现有渠道优先级、健康度与冷却规则选路，失败后在总判断超时内尝试下一渠道；所有候选失败才回退等级。旧配置保留决策模型，原 `decision_channel_id` 不再限制路由。

对已启用的模型：

- 无思考后缀或 `(auto)` 后缀的请求通常会先判断，结果覆盖请求体中的基线等级。显式等级、`(none)` 和数字预算跳过判断。
- 自动模式下，Claude Code 的固定压缩摘要使用 `medium`。恢复主任务后重新判断，摘要的等级不会带入后续任务。
- Codex 子代理首次收到加密任务且看不到任务正文时，沿用客户端等级，等有可读的任务说明或工具结果再判断。
- 判档时，本轮用户或工具提供的内联 PNG、JPEG、WebP 会发送给决策渠道，故障切换时也可能发送给备用渠道。支持 Jev、GPT、Gemini、SubQ、阿里云和 vllm-sr。历史图片只留占位。Jev 所需的缩放或补白只影响判档副本。外链、文件 ID、其他附件或所有候选都无法接收的图片会触发等级回退。
- **图片隐私**：文本脱敏不会识别或遮盖截图中的内容。开启 Debug 日志后，判档请求可能保存图片。启用前请确认各决策渠道都可以接收这些图片。
- Codex Persistent 跳过判断和历史等级复用。请直接选择模式，`(auto)` 会清除顶层等级。会话内最新的等级更新优先于基线。Ultra 由客户端转换成固定等级，仍可被动态判档调整。
- 候选等级取自请求模型的目录（目录未知时为 low–xhigh），目录列出 `max` 时它也是候选；每次实际发送再像后缀一样按上游模型收敛。
- 判断超时、出错或低置信度时沿用该会话上一次的等级；没有时按原请求发送，`(auto)` 回到模型默认行为。
- 判断结果不改变模型名和选路；渠道自定义请求规则仍最后生效，可以覆盖它。

## 多模态回退

Responses 请求中，函数和自定义工具返回的图片、文件也会触发回退。工具返回字符串时，只有能还原为文本和图片部件数组且至少含一张有效图片的内容才会触发回退。

系统设置 `model_multimodal_fallback` 以 JSON 对象 `{"文本模型":"回退模型"}` 为不支持视觉的模型配置回退模型（最多 64 条映射 / 8 KB；key 按小写基名归一，value 可带思考后缀）。请求含图片、文件等非文本内容时，ccLoad 在思考后缀处理与令牌、渠道、Key 过滤**之前**把模型整体改写为回退模型——选路、冷却与日志全部跟随回退模型。HTTP 入口检测客户端协议的请求体；Responses WebSocket 回合检测**完整 transcript**，因此历史里进入过的图片会让后续每一轮都稳定落在回退模型上。在设置页打开 **多模态回退模型** 即可编辑映射。与其他热重载设置一样，只保存该映射时立即生效；单次提交触及其他设置仍会在约 2 秒后重启进程。

## 隐私脱敏

在**设置 → 动态思考等级旁的「隐私脱敏」**中配置。功能默认关闭。勾选启用后，点击「应用到设置」校验草稿，再点击「保存所有更改」即可立即生效，无需重启。

- **基础规则**包含「密钥与密码」和「个人信息」两个检测开关，分别覆盖 API Key、私钥、JWT 等凭据，以及邮箱、中国大陆手机号、身份证、银行卡等个人信息。各类型可选「脱敏」或「拦截」，能单独开关的扩展类型还可选「不处理」。家目录用户名和 `user@host` 分别控制检测，两者识别出的用户名共用同一动作，主机名另设动作。允许名单按完整值匹配，忽略大小写，命中后同时豁免脱敏和拦截。
- **自定义规则**可设置词表、前缀或 RE2 正则规则。词表和各自定义类型可设置动作。同一类型共用拦截设置，包括同名的内置规则。
- **测试预览**将草稿视为已启用，测试尚未应用的配置。样例仅发送给当前 ccLoad 实例，结果显示拦截判定、脱敏文本和替换值。编辑器在内存中保留样例，切回页签时重新测试，关闭编辑器时清空。

默认对命中值脱敏。设为拦截的类型命中后，ccLoad 会阻止请求外发，HTTP 请求返回 400，管理员日志会写入一条不关联渠道的拒绝记录。错误消息和日志只列出首个触发拦截的文本或工具结果中的拦截类型，不回显原值。例如 `request blocked by privacy policy: PRIVATE_KEY, API_KEY`。自定义类型名也会显示给调用方，请勿在名称中包含敏感信息。如果某个已设为拦截的类型失去检测来源，编辑器会提示。应用前需恢复对应检测或移除失效的拦截设置。英文密码字段归入 `SECRET`，连接串密码和中日韩口令归入 `PASSWORD`。

自定义词表和规则独立于两个内置检测开关。词表支持忽略大小写和整词匹配。批量导入支持 JSON 规则数组、每行一个前缀，或用 Tab 分隔类型、`prefix` 或 `regex`、匹配内容。预览新增和跳过的重复项后，追加到草稿、应用并保存。用「复制规则 JSON」导出自定义规则。

在 **API Token** 页可以为每个令牌单独选择「跟随全局」「强制开启」或「关闭」。新旧令牌默认跟随全局。强制开启沿用全局配置的规则，即使全局开关关闭也生效。**选择「关闭」会同时跳过新内容的脱敏和拦截**，已有映射仍能还原。修改对后续请求和 WebSocket 下一轮生效。

ccLoad 在发送前把命中值换成稳定占位符，回复返回后还原，支持 HTTP、SSE 和 Responses WebSocket。映射按调用方 API Token 隔离，只保存在当前进程内；关闭功能后已有映射仍可还原，空闲 24 小时过期，服务重启也会清空。映射容量满时按最久未用优先淘汰 1 小时以上未使用的值，淘汰后容量仍不足则拒绝请求，不会透传明文。若上游隐藏历史仍引用已失效的占位符，需要客户端重放完整历史。

密钥规则能识别常见的命令行参数、代码赋值、环境变量列表、HAR 记录及 Markdown 标签和表格中的凭据。无引号的值只有像密码或随机串时才会脱敏，低频命令的专用写法可用自定义规则补充。

密钥规则也识别正文链接中 `token`、`sig` 等查询参数的值及符合令牌特征的长路径片段。模型如果把链接目标中的占位符编码成 `%7B%7B…%7D%7D`，ccLoad 还原后会对原值重新做 URL 编码，保留链接中的空格、斜杠等字符。

ccLoad 会还原可见的思考文字。后续请求请保留原始分片，并将思考文字和完整签名一起回传，这样即使重启服务或关闭脱敏，也能恢复上游签名时的原文。如果同一占位符横跨有签名和无签名的 Gemini 思考分片，ccLoad 会保留该占位符，以便逐片准确回放。

开启 Debug 日志后，日志中只出现占位符，不保存被替换的原值；Debug 弹窗会高亮占位符，并在顶部汇总上游请求中被替换的值数量、出现次数和类型。

**设置 → 查看运行状态**的「隐私脱敏」分组显示开关状态、触发脱敏的请求数、平均脱敏耗时、分类替换数、占位符还原统计、因脱敏失败未发出的请求，以及映射字典的令牌数、条目数和占用。计数在本进程累计，重启后清零。

每成功还原一处占位符，「已还原占位符」加一。「未能还原的占位符」只统计确认无法还原的完整占位符，同一占位符在一个请求或 WebSocket 轮次内只计一次。未知标记和残缺前缀会原样保留，例如代码样例中的标记和已过期的占位符。「含未识别标记的响应」对包含这类标记的请求或轮次各计一次，并写一条服务日志：`unknown_placeholder=true` 表示有格式完整但查不到映射的占位符，`incomplete_prefix=true` 表示有残缺前缀。

日志表「信息」列的紫色 🛡 角标表示该次尝试实际向上游发出了占位符。数字为去重后的替换值数量，悬停可看分类。

正文中的鉴权头、curl 引号内的 `-H` 和 `--header` 参数、Cookie 和 Set-Cookie 支持按值遮蔽。同一令牌后续单独引用已识别的长凭据时仍会遮蔽。短凭据和 Digest 签名按上下文处理，以免误遮蔽普通短词。实际 HTTP 鉴权头保持不变。

若多条规则重叠，「测试预览」会分别显示触发拦截的类型和实际替换项。外发前被拦截的请求不会向共享字典登记新值。自动思考判档单独检查，判档被拦截后不再切换判档渠道，业务请求按默认逻辑继续，并接受自己的外发检查。

管理员可在日志详情中查看脱敏耗时。判档日志单独计时，首次业务尝试包含入口扫描，重试只计新增扫描。运行状态按完整请求或 WebSocket 回合计算平均耗时，拦截数包含策略拒绝和处理失败，不含仅判档被拦截的请求。正文里 `YOUR_API_KEY` 一类文档占位凭据不会被遮蔽。

脱敏仅覆盖可识别文本，不读取图片/音频/文件内容，不改认证头、模型与工具标识，加密思考原样传递。规则可能漏报或误报，可用自定义规则及允许名单调整；本功能不清洗已有日志。隐私映射或处理容量超限时请求会被拒绝，不会改为明文发送。

## 本地 Token 计数

发送请求前可用本地 Token 估算接口预估消耗，不调用上游 API：

```bash
curl -X POST http://localhost:8080/v1/messages/count_tokens \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer your-api-token" \
  -d '{
    "model": "claude-sonnet-4-6",
    "messages": [
      {"role": "user", "content": "Hello, how are you?"}
    ],
    "system": "You are a helpful assistant."
  }'

# 响应示例
# {
#   "input_tokens": 28
# }
```

**特点**：
- ✅ 符合 Anthropic 官方 API 规范
- ✅ 本地估算，不调用上游，不消耗 API 配额
- ✅ 支持系统提示词、工具定义、大规模工具场景
- ✅ 需授权令牌访问（在 Web 管理界面 `/web/tokens.html` 配置令牌）

## 渠道管理

Codex OAuth 渠道出现“自动续期已失效，请重新授权”时，请重新授权该账号。当前 access token 仍有效时可以继续处理请求。如果刷新请求的结果无法确认（例如上游已处理但响应丢失），ccLoad 会持久记录该次刷新，停止重复提交旧刷新令牌；重启、删除渠道或重新导入同一凭据不会解除此限制。重新授权取得新令牌后可恢复自动续期。

备份和恢复必须保留完整权威数据库中的凭据及刷新记录。混合存储模式下，启用后的刷新记录只写入本地 SQLite，必须与主库一并备份；本地库丢失后，恢复的凭据会重新申领一次刷新，极端情况下可能触发上游的重放检测。

通过 Web 界面 `/web/channels.html` 或 API 管理渠道。下文的管理接口示例使用 Admin API Key（需 v5.5.0 或更高版本），在设置页生成，权限说明见 [Token 认证系统](configuration.zh-CN.md#token-认证系统)：

```bash
# 添加渠道，并逐 URL 声明协议能力
curl -X POST http://localhost:8080/admin/channels \
  -H "X-Admin-API-Key: your_admin_api_key" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "Claude-API",
    "api_key": "sk-ant-api03-xxx",
    "urls": [
      {"url": "https://api.anthropic.com", "protocols": ["anthropic"]},
      {"url": "https://api2.anthropic.com"}
    ],
    "protocol_transform_mode": "auto",
    "priority": 10,
    "rpm_limit": 0,
    "max_concurrency": 0,
    "models": [{"model": "claude-sonnet-4-6"}, {"model": "claude-opus-4-6"}],
    "enabled": true
  }'
```

**OpenAI 兼容上游示例**：

```bash
# 添加使用 OpenAI 线协议的渠道
curl -X POST http://localhost:8080/admin/channels \
  -H "X-Admin-API-Key: your_admin_api_key" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "OpenAI-Compatible",
    "api_key": "sk-xxx",
    "urls": [
      {"url": "https://api.openai.com", "protocols": ["openai"]}
    ],
    "protocol_transform_mode": "auto",
    "priority": 10,
    "rpm_limit": 0,
    "max_concurrency": 0,
    "models": [{"model": "gpt-4o"}],
    "enabled": true
  }'
```

> 任何 OpenAI 兼容服务均可使用，只需把 `urls[].url` 改为它的 API 基础地址。不要包含 `/v1` 或具体端点路径，ccLoad 会按所选协议自动追加。`protocols: ["openai"]` 声明将该渠道作为 OpenAI 上游路由。

> **协议行为说明**：每个 `urls` 条目可通过 `protocols` 声明 `anthropic`、`codex`、`openai`、`gemini` 能力，非空列表是权威配置。`upstream`、`auto`、`local` 三种模式如何决定实际上游协议，见[协议路由](architecture.zh-CN.md#协议路由)。

> **多URL说明**：`urls` 是有序的 `{url, exact, protocols}` 对象数组。`exact: true` 表示该地址已经是完整上游请求 URL。系统按延迟加权选择 URL，并对故障 URL 独立冷却；local 模式会先把显式声明协议的 URL 稳定排到自动 URL 前面，各组内部顺序不变。

> **模型条目说明**：`models` 的每个元素是 `{model, redirect_model, disabled, pricing}`。同一渠道可多次填写同一个 `model`，用不同 `redirect_model` 作为轮转目标；每行可独立停用、定价。请求按组内启用且未冷却的行轮转，Key/URL/协议重试保持同一目标；全部冷却时选择最早恢复的行。精确重定向后允许再查找目标模型的首个启用行一次（`A→B→C` 会发送到 C），不会推进 B 组的轮转游标，也不会继续查找第三层。`disabled: true` 仅停用该行，组内全停用时模型才从对外列表消失。管理测试可用 `redirect_model` 指定目标，省略时按组轮转；定时检测只使用启用行。

> **Key 模型白名单**：`api_keys` 的每个元素可带 `allowed_models` 字符串数组，限定这个 Key 只服务哪些模型；省略、留空或写 `"*"` 都表示不限制，保持原有行为。列出的模型必须已存在于该渠道的 `models` 中（渠道声明通配模型时除外），否则保存被拒；保存时按渠道模型名归一大小写并去重，编码后不超过 2000 字节。匹配的是**渠道逻辑模型**：先模糊匹配、再比对白名单，`redirect_model` 重定向在这之后发生，所以白名单填渠道模型名而不是上游模型名。请求先按模型过滤 Key 再进入 Key 重试；某渠道所有 Key 都不服务该模型时直接跳过该渠道，不冷却也不记失败。Web 界面在 Key 行的 **模型范围** 中勾选，并可用 **检测此 Key** 探测上游实际支持的模型再自动匹配渠道模型。适合同一中转站下不同 Key 拥有不同模型权限的场景。

> **独立 Key 中转回退**：当同一中转站下的不同 Key 实际对应不同服务商时，可在渠道编辑器的 **高级设置 → 其他** 中启用 **渠道故障优先换 Key**。遇到可重试的模型级或渠道级上游故障（如 5xx、连接错误、首字节超时）时，ccLoad 会先冷却当前 Key 并尝试本渠道的其他 Key，全部 Key 都不可用后才切换其他渠道。该选项默认关闭，保持原有的模型/渠道冷却行为。

> **RPM限制说明**：`rpm_limit` 是渠道级请求数上限，按滚动 60 秒窗口统计；`0` 表示不限制。代理转发、手动测试、单 URL 测试和定时检测都会计入，达到上限后该渠道会被跳过；多 URL 故障重试按实际发出的上游 HTTP 请求计数。计数保存在当前进程内，服务重启会清空，多实例部署时各实例独立统计。

> **并发限制说明**：`max_concurrency` 是渠道级同时在飞请求上限；`0` 表示不限制。槽位从发起上游请求前占用，到响应体关闭后释放，流式请求会占用到流结束；达到上限后该渠道会被跳过，不触发冷却。计数保存在当前进程内，多实例部署时各实例独立统计。

> **权重说明**：渠道 `weight`（0–10000）决定同优先级渠道之间的平滑加权轮询比例。`0`（默认）为自动，按可用 Key 数计；设为正数后替代 Key 数，部分 Key 冷却也不缩减该渠道份额。每个 `api_keys` 条目还可设置 `weight`（0–10000，`0` 按 1 计），只在同一 Key 优先级档内分流，不影响渠道权重。会话亲和优先于权重。更新时省略 `weight` 保留原值，显式传 `0` 重置为自动。OAuth 渠道不支持 Key 权重。

### Z.ai Coding Plan（ZCode）

在渠道管理中选择 **Z.ai Coding Plan**，先选择 **国际版 Z.ai** 或 **国内版 BigModel**，再完成浏览器授权或导入对应站点的 Coding Plan API Key。国内外账号分别保存，使用同一个邮箱也不会互相覆盖。提供商浏览器 OAuth 暂时不可用时，仍可通过 API Key 导入接入。

浏览器登录同时支持 ZCode 体验套餐和付费 Coding Plan，仅有体验套餐也可以接入。付费模型目录优先读取账号目录，失败后回退到 models.dev 和内置列表；体验模型由账号实际套餐决定，提供 `-Trial` 模型名。渠道卡片分别展示付费额度窗口和体验套餐余额、生效及到期时间。

编辑 Z.ai 渠道时，在凭证区域设置 **优先使用体验额度**（默认开启，切换后立即保存）。普通模型优先使用有效体验额度，体验调用失败且尚未开始输出时可回退付费；关闭后优先付费。仅有体验套餐的账号仍使用体验额度。显式选择 `-Trial` 模型只使用体验套餐，失败不会消费付费额度。此偏好保存在现有渠道凭证中，无需数据库迁移。

只有 API Key 的渠道只能使用付费套餐；使用体验额度需要 ZCode 登录凭证，登录过期后须重新授权。已有渠道重新登录会补充新发现的模型，也可手动刷新模型列表。

### Cursor

在渠道管理中选择 **Cursor** 并导入 Cursor User API Key。ccLoad 会用它换取控制面会话；不提供无法用于推理的浏览器登录和 `accessToken` 导入。身份和额度刷新走 `api2.cursor.sh`；模型目录直接读取 SDK Bridge 的 `ListModels`，保留原生模型 ID，并按账号目录提供速度和上下文选项。例如，`composer-2.5-slow` 选择标准速度，`claude-haiku-5-5@300k` 选择 300k 上下文。上下文与速度的组合必须由目录明确列出。导入或在渠道管理中「获取模型」后，Codex 和 Gemini 的模型列表会显示账号目录声明的标称上下文，例如 `@300k` 显示 `300000`。旧渠道可获取一次模型以补齐窗口和思考档位。Codex 显示模型支持的档位，自动思考从可用路由共同支持的档位中选择。同名路由的窗口不一致或缺少记录时，使用原有静态目录值。启动时只要存在 Cursor 渠道，ccLoad 就会在后台查找并探活已有 `cursor-sdk-bridge`；没有可用 Bridge 时下载官方锁定版本、校验内置 SHA-256，并原子安装到 `cursor-sdk/bin/<version>`：设置 `SQLITE_PATH` 时位于数据库旁，否则使用操作系统用户缓存，最后才回退系统临时目录。该过程不阻塞 HTTP 服务启动，不需要安装 Cursor CLI；手动或离线安装可从 [Cursor SDK Bridge 官方发布页](https://github.com/cursor/sdk-bridge/releases)下载。

SDK Agent 只开放 Cursor 的 `mcp` capability group：SDK custom tools 通过 Cursor 合成的 `custom-user-tools` MCP server 暴露，网关本机的 shell、文件等其他内建工具仍被禁用。客户端函数通过 `LocalAgentOptions.custom_tools` 注册；ccLoad 在经过鉴权的 loopback 地址提供 `SdkCustomToolCallbackService`，把原生回调转换为 Anthropic `tool_use` 或 OpenAI `tool_calls`，并挂起对应 Agent，直到客户端下一轮交回匹配结果。在同一 Cursor 渠道上并行运行主代理和子代理时，每个线程应持续发送自己的 `Thread-Id`，并沿用首次请求的 `Session-Id`。Claude Code Messages 也识别其原生会话标识和 `X-Claude-Code-Agent-Id`。只有标识与原调用一致，才能交回工具结果或重放回复。单纯交回工具结果时，省略工具列表会继承当前权限，显式空列表会关闭后续工具调用。客户端可在工具结果的内容块中附带内联截图和文字。

使用 Responses 的 `previous_response_id` 时，两次请求都传相同的 `Session-Id`；并行子线程各自传稳定的 `Thread-Id`。也可发送完整历史并移除 `previous_response_id`。Cursor 支持 `/v1/responses/compact` 生成和恢复 ccLoad 摘要。并行工具的结果应整批交回，遗漏时可补齐后用原调用 ID 重试。如果客户端每次只能执行一个工具，可设置 `parallel_tool_calls: false`；Anthropic Messages 使用 `tool_choice.disable_parallel_tool_use: true`。

渠道卡片可刷新包含额度 / API / Auto 三个花费窗口（`DashboardService/GetCurrentPeriodUsage`）。

### Vertex AI

在渠道管理中点击 **添加 → Vertex**，上传或粘贴 Google Cloud 服务账号密钥 JSON（也支持 CLIProxyAPI 的 Vertex 凭证文件）。区域可选，默认 `global`；`us`、`eu` 走区域端点（REP），`us-central1` 等其他区域使用对应区域主机，区域只用于新建渠道的上游 URL。ccLoad 用服务账号自行签发 JWT 换取访问令牌，通过 Vertex publisher 端点提供 Gemini 模型；支持获取模型，不支持额度查询。同一服务账号重复导入时替换原渠道的密钥并启用渠道，不会新建渠道。

### OpenCode Zen / Zen Go

在渠道管理中点击 **添加 → OpenCode**，选择 Zen 或 Zen Go。地址已预填（`https://opencode.ai/zen`、`https://opencode.ai/zen/go`），只需填入 OpenCode API Key，再获取或配置模型。OpenCode 不同模型开放的协议不同，ccLoad 会自动探测并按模型记住可用协议。Zen Go 渠道卡片可刷新额度窗口。

### 接口连通性检测

在普通 API Key 渠道中开启「连通性检测」后，可在渠道名和接口地址下方查看状态。悬停查看各地址的结果，点击立即复查全部启用地址。检测默认关闭，正常间隔为 1–1440 分钟，新渠道默认 15 分钟，已有渠道保留原设置。检测使用渠道的代理发送不带凭据和查询参数的 HEAD 请求，不调用模型。定时探活与模型检测可分别开启。

各地址独立计时。网络故障和 5xx 服务异常合并计算连续失败次数。501 可能仅表示不支持 HEAD，和 403、404 一样视为可达。

连续失败的前两次各等 10 秒复查，第三次失败时暂时避开该地址。冷却期间依次间隔 5、10、20、30 分钟复查，之后每 30 分钟一次。恢复可达后清零计数，仅解除探活冷却，并恢复正常间隔。所有启用地址都冷却时，仍遵守全冷却兜底设置。连续失败三天会显示提示，渠道保持原有启停设置。探活记录在重启后重新累积。

### 管理账户（API Key 渠道）

在保存前点击「查询余额」，只需填写管理地址和对应的管理凭据，无需渠道 API Key 或模型。New API 可按站点要求填写网站用户 ID。Sub2API 可使用有效的登录会话或账号密码。查询结果仅供预览，不保存草稿。

API Key 渠道可以选择绑定上游管理账户，用于余额查询和每日签到。在渠道编辑器中打开 **高级设置 → 管理账户**，选择 profile 并填入上游凭据：

| Profile | 余额 | 签到 | 说明 |
|---------|------|------|------|
| **New API** | ✅ | ✅ | 可选 `user_id`，适配多租户站点 |
| **Sub2API** | ✅ | ❌ | 仅查询余额 |
| **Sub2API Pro** | ✅ | ✅ | 基于订阅的余额，含日/周/月额度窗口 |

**每日自动签到**：在管理账户面板中启用并设置时间（HH:MM，服务器本地时间）。ccLoad 每分钟扫描一次；错过的时间窗口会在下次扫描时补偿。签到结果以 `checkin` 日志来源记录审计日志，可在日志页面查看。不支持签到的 profile（Sub2API）会被静默跳过。

**手动操作**：渠道卡片提供 **刷新余额** 和 **签到** 按钮，也可通过 Admin API 调用：
```bash
# 刷新余额
curl -X POST http://localhost:8080/admin/channels/:id/management-account/balance \
  -H "X-Admin-API-Key: your_admin_api_key"

# 手动签到
curl -X POST http://localhost:8080/admin/channels/:id/management-account/checkin \
  -H "X-Admin-API-Key: your_admin_api_key"
```

> **CSV 往返**：导出包含 `management_daily_checkin_enabled` 和 `management_daily_checkin_time` 列；导入可以只更新签到设置而不影响凭据。`oauth_credential` 列同时承载 OAuth 凭据和管理封套，可用于跨实例迁移。

## 自定义请求规则（高级）

渠道编辑弹窗底部「高级」按钮可打开二级模态，按渠道粒度改写转发给上游的 **HTTP 请求头** 与 **JSON 请求体**，常用于 `User-Agent` 覆写、强制版本头、微调 `thinking` / `max_tokens` 等字段。规则按配置顺序生效，保存后对该渠道后续所有请求立即生效。

**动作矩阵**:

| 对象 | `remove` | `override` | `append` |
|---|---|---|---|
| HTTP Header | 删除指定 header（支持对多值头按 token 精确剔除，如 `Anthropic-Beta`） | `Header.Set` 替换所有值 | `Header.Add` 追加一个值（多值头语义） |
| JSON Body | 按点分路径删除 key / 数组元素 | 按路径设置值，不存在则创建中间节点 | 不支持（JSON 语义模糊） |

**JSON 路径语法**:
- 点分路径 + 数字数组下标：`thinking.budget_tokens`、`messages.0.role`、`generation_config.temperature`
- 值支持任意 JSON 字面量：数字 `0.7`、布尔 `true`、字符串 `"claude-opus-4-6"`、对象 `{"type":"adaptive"}`、数组 `["a","b"]`

**安全约束**（硬保护，前端校验被绕过也由后端兜底）:
- **认证头黑名单**：`Authorization`、`x-api-key`、`x-goog-api-key`（大小写不敏感）任何规则一律忽略并写 `slog.Warn`
- **CRLF 注入防御**：header 名称/值禁止包含 `\r\n`
- **非 JSON body 静默跳过**：`Content-Type` 不含 `application/json`、body 为空、或反序列化失败时原样透传，不阻断请求
- **容量上限**：单渠道 header 规则 ≤ 32 条、body 规则 ≤ 32 条、单条 value ≤ 8 KB；违反返回 400

**典型示例**:
```jsonc
{
  "custom_request_rules": {
    "headers": [
      { "action": "override", "name": "User-Agent", "value": "claude-cli/1.0 (custom)" },
      { "action": "remove",   "name": "Anthropic-Beta", "value": "context-1m-2025-08-07" },
      { "action": "append",   "name": "Accept", "value": "application/json" }
    ],
    "body": [
      { "action": "override", "path": "thinking", "value": {"type":"adaptive"} },
      { "action": "override", "path": "max_tokens", "value": 4096 },
      { "action": "remove",   "path": "stop_sequences" }
    ]
  }
}
```

> **与内置逻辑的关系**：自定义规则在 anyrouter 的 `anthropic-beta` 注入和 anyrouter adaptive thinking 兜底之后生效，可覆盖或移除这些字段。项目生成的 Anthropic 请求用 `thinking.type=adaptive` + `output_config.effort` 控制思考深度；anyrouter `/v1/messages` 额外补齐缺失 thinking 并归一旧的 `thinking.type=enabled`。认证头无论何时都不可改写。

## 批量数据管理

渠道数量较多时，可用 CSV 导入导出批量维护配置：

**导出配置**:
```bash
# Web界面: 访问 /web/channels.html，点击"导出CSV"按钮
# API调用:
curl -H "X-Admin-API-Key: your_admin_api_key" \
  http://localhost:8080/admin/channels/export > channels.csv
```

**导入配置**:
```bash
# Web界面: 访问 /web/channels.html，点击"导入CSV"按钮
# API调用:
curl -X POST -H "X-Admin-API-Key: your_admin_api_key" \
  -F "file=@channels.csv" \
  http://localhost:8080/admin/channels/import
```

**CSV格式示例**:
```csv
name,api_key,urls,priority,model_entries_json,enabled
Claude-API-1,sk-ant-xxx,"[{""url"":""https://api.anthropic.com"",""protocols"":[""anthropic""]}]",10,"[{""model"":""auto"",""redirect_model"":""claude-sonnet-4-6""},{""model"":""auto"",""redirect_model"":""claude-opus-4-6""}]",true
```

**特性**:
- 支持中英文列名自动映射
- 智能数据验证和错误提示
- 增量导入和覆盖更新
- `weight`、`api_key_weights` 列分别承载渠道与 Key 权重；缺少该列时导入保留原有权重
- UTF-8编码，Excel兼容
- `oauth_credential` 同时包含 OAuth 凭据和 API Key 渠道管理账号封套，可用于跨实例迁移；CSV 属于敏感文件，使用后应立即妥善删除

升级说明：新导出的 CSV 只使用 `model_entries_json` 保存有序模型行及停用、价格配置。旧 `models`/`model_redirects`/`model_pricing` 列仍可单独导入；新旧模型列混用会被拒绝。原有的两步链式重定向 `A→B→C` 可与 A 的多目标轮转同时使用；不会继续跟随第三层。

## 监控与管理后台

管理后台提供请求、日志、Token 和渠道状态的实时视图：

![ccLoad管理界面](../../images/ccload-dashboard.webp)
![ccLoad日志界面](../../images/ccload-logs.webp)
*实时监控大屏：Claude Code、Codex、OpenAI、Gemini四大平台数据一目了然*

**核心功能**：
- 📈 **24小时趋势图** - 请求量一目了然，高峰低谷清清楚楚
- 🔴 **实时错误日志** - 渠道异常可秒级发现；可直接从日志页中断进行中的请求——中断按上游断链分类并触发故障切换，不会被当作客户端取消
- 📊 **渠道调用统计** - 用数据判断渠道负载和可用性
- 💬 **模型测试工作台** - 支持按渠道、按模型和对话式模型测试：
  - 对话模式支持图片上传与粘贴，直接验证多模态请求
  - 可切换思考等级、模型内置搜索与流式输出，观察协议转换后的真实响应
  - 对话记录可导出为 Markdown / HTML，方便留档和复盘
  - 独立的图片生成标签页，可选 Images API 或 Chat Completions 生成图片，提示词在页面刷新后保留
- ⚡ **性能指标** - 延迟、成功率，性能瓶颈无处藏
- 💰 **Token用量统计** - 钱花哪了心里有数：
  - 自定义时间范围，想看哪段看哪段
  - 按API令牌分类，多租户也能分账
  - 支持Gemini/OpenAI缓存Token展示
- 📶 **代理流量** - 调用统计、日志和 API 令牌三张表的“接收”“发送”两列合计客户端与上游两侧收到和发出的字节，日志页进行中的请求会实时刷新，首页“流量”卡片显示所选时间范围的合计与走势，“用量分布”按模型、渠道、请求协议和渠道类型列出接收、发送，请求趋势页可切换到“流量”查看接收、发送曲线。只计实际传输的正文字节（不含请求头和 TCP/TLS 开销），与网卡计数和云账单会有差异。请求中途换渠道时，客户端侧流量计在最后一个渠道的日志上。数据来自请求日志，随日志一起保留和清理；API 令牌页选择“全部”时显示的是累计统计，不含流量。Cursor 渠道只统计 ccLoad 与本地 Bridge 之间的数据，不是到 Cursor 服务端的外网流量，不能用来估算带宽成本。不需要时可在系统设置“界面偏好”中关闭“显示流量”
- 🎛️ **日志列显隐自定义** - 点击齿轮图标按需显示/隐藏列，设置自动保存到浏览器
