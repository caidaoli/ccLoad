# 动态思考等级

修改自动判档、判断投影、判断接口、等级注入或 Claude 消息级切档时读取。路径相对仓库根目录；省略目录的 app 文件位于 `internal/app/`。模型匹配与判断渠道选路见 [routing.md](routing.md)，系统设置、判断指令模板、判断渠道与日志契约见 [runtime-storage.md](runtime-storage.md#动态思考等级)。规则在前，实测数据集中在[实测依据](#实测依据)；改阈值或提示词前先看依据。

## 适用范围

- 等级作用于业务模型，与协议无关：OpenAI Chat、Responses（HTTP/WS）、Anthropic Messages、Gemini generateContent/streamGenerateContent 入口都参与。仅生成端点本身是业务轮；`/responses/compact`、`/responses/input_tokens`、`count_tokens`、`:countTokens` 等子资源不调用判断模型也不推进状态。
- 客户端是否指定非 `auto` 思考后缀在历史继承和自动注入之前记录；仅该后缀豁免判断，请求体中的显式等级可由判断结果覆盖。
- 同一轮只执行一次判断，Key/URL/协议/渠道重试与 WS 完整回放、原生增量发送共用结果。
- **候选等级**：取业务模型（请求原始模型）在 `models.json` 全部目录（含 Lookup 不读的 kimi/xai/meta/gemini-cli）中档位最全的 `Thinking.Levels` 里有 criteria 的档位（`low`…`max`）。不足两档则不判断，记 `skipped/unknown_model_capability`；判断结果不在候选内视为 `invalid_response`。
- **粗档模型**：等级含 `high`、`max` 而不含 `medium`、`xhigh` 的模型（DeepSeek、GLM-5.x、Kimi K3、Mistral 5 的 `low/high/max`，GLM-5.2 的 `high/max`）仍按完整五档判断，再换算为 `medium→high`、`xhigh→max`，其余取最近档。同名档位强度不同：这些厂商的 `high` 面向日常任务，`max` 面向复杂任务；判断提示词与阈值也只按五档校准过。重定向到粗档目标时用同一换算，会话状态保留换算前的等级。依据：GLM Coding Plan 与 Kimi Code 官方映射均为 `medium→high`、`xhigh→max`；DeepSeek 官方把传入的 `xhigh` 兼容为 `high`，但更新日志建议复杂场景用 `max`，此处按任务难度取 `max`。思考后缀不走此换算；含 `medium` 的四档模型（Claude 4.6）仍取最近档。

以下请求不调用判断模型：

- **Codex Persistent**：在后缀处理后按完整会话识别。存在 `reasoning.experimental.persistent` 对象，或最新有效更新（缺失时取基线）为 `disabled` 且存在支持该模式的原生目标时，跳过判断和复用，保留待确认降级。跳过不是因为改等级无效，而是判档大多会降档，违背用户选择 Persistent 的意图；设 xhigh 下限也几乎总是得到 xhigh，只是多一次判断调用。切回普通档后恢复判档，等级写法见[等级注入](#等级注入)。
- **压缩**：Responses input 中的 `compaction_trigger` 与 `/responses/compact` 一样不判断、不推进业务轮状态。跨协议压缩摘要成功后，HTTP/WS 执行会话用 ccLoad 摘要条目替换旧 input；通过 `previous_response_id` 续聊只回放摘要与新输入，不能再回放旧 trigger。摘要计费复用真实上游 usage，摘要生成失败或截断不提交成功压缩结果。
- **Codex 预热**：`generate:false` 请求没有可判断的输入，记 `skipped/prewarm`，按客户端等级发送，不改动会话状态与待确认降级。
- **Codex guardian 审批子代理**（请求头 `X-OpenAI-Subagent: guardian`）：审查的是另一代理的计划动作，判断模型会按被审任务定级，故记 `skipped/guardian` 并按客户端等级发送。
- **Claude Code 旁路 fork**：下一句建议、离开回顾、会话命名、子代理进度标签、`/btw` 这类回放主会话并追加固定提示的单轮请求，按最后一条 user 消息的提示前缀识别（前缀见 `reasoning_context.go`）。它们带主会话 ID 且复用主请求参数以共享 prompt cache，只读沿用会话当前生效等级（无则保留客户端设置），trigger 记 `auxiliary`，不推进会话等级与降级确认。
- **Claude Code 压缩摘要**仅匹配最后一条 user 消息中的固定文本指令。自动档按 `medium` 发送，保留原对话的顶层等级与消息级切档历史，摘要自己的切档不写回。日志记 `status=fixed`、`trigger=claude_compaction`，不填模型建议。显式后缀仍优先。压缩后的首条消息含 Claude Code 续接标记时，首条消息摘要参与会话身份，即使恢复时只有工具结果也会重新判断。
- **Codex 加密委派**在没有已生效等级、没有可读用户任务且 `NEW_TASK` 仅有加密正文时保留客户端档位，记 `skipped/encrypted_task`。出现可读的任务、代理消息或工具输出后再判断。已有会话的普通加密片段不触发跳过。

Codex Ultra 有意参与判档，不按 Persistent 跳过：它的价值在于客户端注入的主动委派指令，判档不会改变这一点。上游只看到目录指定的 `xhigh`（`X-Codex-Turn-Metadata.reasoning_effort=ultra` 是唯一标记），子代理请求按各自的上下文分别判档，可以用更低的档位提速。

## 等级注入

- 等级按实际模型目录档位换算或钳制后，像思考后缀一样写入客户端协议请求体，由协议转换带到任意上游：Chat `reasoning_effort`、Responses `reasoning.effort`、Anthropic `output_config.effort`、Gemini `thinkingLevel`。Claude 客户端直达 Claude 上游时改用消息级指令，见下条。
- Anthropic 的 `thinking.type=enabled` 改为 adaptive；无 `thinking` 字段时与后缀一致写为 adaptive（转换器只在 adaptive 下读取 `output_config.effort`）。
- 发送钳制优先上游协议对应目录，无档位再用上述全目录兜底。目录已收录但没有档位的模型（只有预算的 gemini-2.5、Claude 4.5 及更早）跳过注入，重定向到此类目标时同样跳过并记 `unknown_model_capability`；只有目录完全查不到的重定向名才沿用逻辑模型的等级。目标模型能力不明确时跳过注入。
- 发送边界按实际 wire 等级（小写归一后）与判断结果逐字比较判定是否生效；`max` 与 `xhigh` 是不同档位，不视为同级。
- **Codex 会话更新**：`input[].type=configuration_update` 的等级优先于基线，会使判断结果失效。
  - 注入自动等级时清除全部更新里的等级（只携带等级的更新整条删除，`text`/`tools` 等配置保留），由基线决定；模型思考后缀按同一规则清除；既未注入也无后缀的轮次原样发送。每轮按同一规则清除，重放前缀稳定，不需要记录。
  - 原生 WebSocket 增量续接时，上游历史里已有的更新无法清除（如刚切回普通档的 Persistent 会话）；继承等级与判断结果或后缀等级不同时在 input 末尾追加一条更新，见 `overrideInheritedEffort`。
  - 不在客户端更新之后追加第二条：官方不允许相邻更新，实测升档效果也弱于替换（推理 token 124 对 164，不处理为 96；gpt-6.3-astra，各 8 次，2026-12-26）。
- **Claude 消息级切档**：改顶层 `output_config.effort` 会让首条用户消息之后的缓存全部重写。
  - 条件：上游协议为 Anthropic、实际模型属于 `anthropicModelPreservesThinking`、客户端为 Anthropic 且声明 `per-turn-control-2026-07-01`（或旧名 `mid-conversation-output-config-2026-07-01`）。其他上游与客户端仍写顶层等级，并保留工具续轮重评；Codex 实测切档不影响缓存命中率，不需要此机制。
  - 写法：顶层等级固定为该对话首次发送的值，切档改为紧跟本轮用户消息插入 `{"role":"system","content":[],"output_config":{"effort":…}}`，之后每轮在原位重放；移位或漏发会使其后的 thinking 失效。客户端自带的等级指令仍先清除。
  - 没有用户输入的轮次（工具续轮、工具失败）不调用判断、不切档，因为上游只从下一次用户输入起采用新等级。
  - 记录按会话身份加首条消息摘要区分对话（主线程与子代理共用会话 ID），在发送边界随实际生效的尝试提交，发往其他上游或未生效时清除。锚点按消息下标与正文摘要（忽略 `cache_control`）匹配，历史被改写时丢弃该条及其后的指令。
  - 记录丢失、实际模型变化或历史压缩后，以当前等级为新的顶层等级重新开始。

## 会话状态与重评

- 有可靠会话 ID 时按认证主体、协议、会话/线程及业务模型隔离，无则仅做独立请求判断。Claude Code 会话身份取 `X-Claude-Code-Session-Id`，缺失时取 `metadata.user_id`；Codex 子代理与主线程共用 `Session-Id`，状态按 `Thread-Id` 隔离。
- 状态不落数据库，最多保留 1024 个身份，按执行会话 TTL 清理；满时新身份独立判断，已有身份继续复用。
- 状态在业务发送边界按实际 wire 等级提交，提交后版本递增，同轮后续重试不能撤销；较旧的并发 HTTP 判断不能覆盖较新的状态；在实际业务发送前取消不提交新状态。
- **升降级**：升级立即生效。降级仅在判断模型报了低于 0.5 的 `effort` 置信度时需连续两次有效低等级建议；不报置信度（aliyun/gemini 等单题打分模板，以及按期望取档的 `gpt-6-luna*`）或置信度 ≥0.5 时立即生效。上下文不完整、错误与取消不会推进降级；超 24 KiB 裁剪后的建议仍计入降级确认。
- **重评时机**：除 Claude 消息级切档的对话外，工具续轮每三轮重评，失败或新约束提前重评（结构化错误/退出码优先，否则只看输出首行标记）。与工具结果同条消息的真实用户文本（Claude Code 合并工具执行期间的输入）按用户输入立即重评，客户端注入的提醒与本地命令不算。
- **低置信度**：判断模型给出的 confidence 低于门槛时按 `low_confidence` 回退，记录建议与置信度但不改变已生效等级（首轮即保留客户端等级），下一轮强制重判。门槛默认 0.30，例外见[校准阈值](#校准阈值)；命中判定缓存也保留原模型。

## 判断投影

判断文本只发 `conversation`，不发当前生效等级。图片按实际模型的原生协议另附。回放显示当前等级会阻碍降档，迟滞由降级确认负责。

### 内容取舍

- 读取可获得的完整会话，最多 24 KiB 文本且保持 UTF-8 边界。
- **指令**：任意协议 user 消息中以 `<system-reminder>` 开头的内容块计入指令而非任务。指令摘要覆盖顶层 instructions、system/developer 消息和 Codex AGENTS/user_instructions，多个来源共享独立预算。
- **剔除**：Claude Code 本地命令块（`<local-command-caveat>`/`<local-command-stdout>`/`<local-command-stderr>` 及无参数的 `<command-name>`）既非任务也非指令。只含提醒或本地命令块的 user 消息不算本轮输入。Codex 的 `additional_tools`、`configuration_update` item 不是会话内容，投影与“本轮是否为用户输入”判断均跳过。Anthropic 投影跳过 thinking 块。
- **占位**：历史中的媒体和未知 item/block/part 类型都投影为 `[类型]`，照常判断，以免整段会话被一张旧截图或一个新类型永久作废。Fernet 密文（`gAAAAA…`，Codex agent 消息与 reasoning 密文，含 JSON 参数和 code-mode 源码）统一替换为 `[encrypted]`；Anthropic thinking 签名与 Gemini thoughtSignature 本就不进投影。
- **Codex 多代理 v2**：`agent_message`（派发任务、代理间消息与最终回报）是会话内容，加密的 `encrypted_content` 部分投影为 `[encrypted]`。子代理线程的 user 消息只有注入上下文，没有真实用户任务时，以父代理的 NEW_TASK 及同一发送方后续消息作为截断摘要中的原始任务与最新要求；主线程只收到发给自己的回报，不受影响。
- **图片**：最后一次模型输出之后的内联 PNG、JPEG、WebP 按出现顺序附在判档请求中，正文保留占位。工具新图触发 `tool_image` 提前重评，Claude 消息级切档仍须等待用户输入。判档缓存键包含图片类型、内容和顺序。文本脱敏不做 OCR，调试日志按实际请求记录图片。
- **图片协议**：按重定向后的模型选择。Jev 使用 `state.images` 引用 `assets` 并开启图片请求头，每边限制 280–1568 像素，必要时等比缩小、补白或将 WebP 转 PNG。GPT 和 Gemini 分别使用消息中的 `input_image` 和 `input` 里的 `image`。SubQ、阿里云、vllm-sr 的 `images` 分别为 Base64 对象、URL 对象和 data URL 字符串。无法接收整批图片的候选在本地跳过，不计费、不冷却。
- **上下文不完整**只有三种：
  - 请求结构损坏（JSON 无效、未知 role、content 形状错误；Chat 工具调用与 Codex `reasoning` 的 `content: null` 属正常形状）；
  - 仍带 `previous_response_id`（WS 与本进程 HTTP 续接已先用内存历史补全，剩下的说明历史只在上游）；
  - 最新一段输入含无法读取的媒体（如外链、文件 ID、非图片附件），或所有候选都无法接收全部图片。复用轮也须检查本轮媒体。

### 超限裁剪

以下规则只影响判断文本，不改变复用和重判条件。24 KiB 内保持原文，超限时：

- 首末任务各预留最多 4 KiB，同一条只计一次，入选最近对话的任务在原位标注。
- 指令先分 4 KiB，优先给模型首次输出之后最新一条 system/developer 留最多 128 B 正文，其余按顺序选前置指令，前置用不完的份额给中途指令。指令截短时留开头，任务和工具输出留首尾。
- 按交互组倒序选择最近对话，最新一组可用全部余量，较早条目先限 4 KiB。组内短条目先保全，长条目共享余量。
- 剩余空间先补已选对话、任务和前置指令，再从新到旧补中途指令，最后补提醒。
- 并行工具调用和结果分别摘录，调用 ID 与失败标记单独计入预算。最近工具批次连最短摘录也放不下时，保留最近结果并注明省略条数和其中的失败数。紧接一条用户追问时也保留这份摘要。

## 判断接口

动态判断及管理渠道测试按实际模型选择原生接口，手选指令不改变接口：

| 实际模型 | 接口 | 输入 | 压缩（明文 ≥4 KiB） | 默认题型 |
| --- | --- | --- | --- | --- |
| Jev、`vllm-sr/d3*` | System One | `conversation` | zstd | 双题 choice |
| `subq-snap-1.3*` | System One | `conversation` | 不压缩（所有 `subq-snap-*`；zstd 和 gzip 均返回 422） | 双题 choice |
| 阿里云 `decision-model*` | `/compatible-mode/v1/systemone` | state 为序列化 conversation JSON 字符串 | 不压缩（上游忽略 `Content-Encoding`） | 单题 score，中文 |
| `gemini-decision*` | `/v1beta/decisions`，`x-goog-api-key` | input 字符串 | gzip（zstd 返回 415） | 单题 score，英文 |
| `gpt-6-luna*` | `/v1/decisions`，Bearer | input 字符串 | zstd（拒收 gzip） | 双题 choice，英文 |

- 编码由 `reasoningDecisionEncoding` 按实际模型和原生协议选择，与 Codex/Anthropic 共用 `compressRequestBody`。请求规则已设编码时不压，调试日志记录明文。
- 压缩请求返回 400/415 时立即以明文重发一次，明文 200 才按“渠道 + 请求域名 + 提供商”记入进程内 `plainRequestTargets`，此后该目标只发明文（重启后重新探测）；明文也失败不标记。
- 无效答案和拒答沿用判断失败回退；没有报告的用量不虚构为已知。

## 判断指令

- 内置模板按提供商切换判断指令与五档标准，用户任务正文不翻译。已固定模板或使用 `custom` 的配置保留原指令；自定义保留其来源模板是否含 depth 的策略。
- vllm-sr 模板与 Jev 共用两问内容，阈值仍按模型单独校准；独立模板置信度低、回退多，已于 2026-11-27 撤回。`subq-snap-1.3*` 自动选择 `subq`，首题使用专用指令，档位描述和深度题沿用 Jev。
- 阿里云和 OpenAI 按剩余工作核心是否已定论区分 high 与 xhigh，OpenAI 另排除转述、按给定标准执行等步骤。OpenAI 使用独立指令，要求按剩余工作本身而非话题判断，xhigh 不列举支付、并发等话题；深度题沿用 Jev。Gemini 保留原五档标准与指令，但去掉“选最低够用档位”。
- criteria 必须按等级升序输出 JSON，不能用 Go map 的字母序。
- 修改 instructions 与 criteria 须先用 docs 样本回放对比；换判断模型或修改双题提示词后要重新校准，方法见 `~/s1eval-data/README.md`。

## 双题判档

- 同一次判断请求问两题：`effort` 列出全部可选档位；`depth` 只列 `high` 及以上档位（候选无 `xhigh` 时不问），仅在 `effort` 选 `high` 时用 `depth` 的选择替换建议。判断模型的 `effort` 只区分 low/medium/high，改描述或键名都选不出 xhigh/max，靠第二问才能展开。
- `depth` 的 choice 选 `max` 时降为 `xhigh`；`effort` 直接选 `max` 时保留。两题仍保留 `max` 选项，因为去掉后判断模型会把大量 xhigh 判回 high。
- 判断模型不回答 `depth` 时保持 `high`，回答但格式非法则按 `invalid_response` 处理。
- 置信度取 `effort` 原始答案，门槛只看 `effort`；`gpt-6-luna*` 例外，见下。

### 校准阈值

按重定向后的实际模型前缀匹配 `reasoningChoiceCalibrations`。M、H 为 `effort` 中 medium、high 及以上的概率和，D 为 `depth` 中 xhigh 及以上的概率和，各自按千分比四舍五入。

| 模型前缀 | low → medium | 低档 → high | high → xhigh | 置信度门槛 |
| --- | --- | --- | --- | --- |
| `jev-` | — | H ≥ 0.40 | D ≥ 0.90 | 0.30 |
| `vllm-sr/d3` | — | H ≥ 0.20 | D ≥ 0.45 | 0.30 |
| `subq-snap-1.3` | M ≥ 0.375（medium 可选且未升到 high） | H ≥ 0.325 | H ≥ 0.615 且 D ≥ 0.125；缺少首题概率时单看 D ≥ 0.125 | 0.275 |
| `gpt-6-luna` | 期望 ≥ 0.5 | 期望 ≥ 1.5 | D ≥ 0.75 | 不适用 |

- 答案不带概率时沿用 choice，带了但缺档位或越界按 `invalid_response` 处理。
- `gpt-6-luna*` 的首题按概率期望 `floor(Σk·p_k/Σp+0.5)` 取档，询问深度题时封顶 high，xhigh 只由深度题决定。choice 置信度不对应期望所取等级，因此不上报，不触发低置信度回退；答案不带概率时才沿用 choice 及其置信度。首题概率和偏离 1 超出舍入误差时按 `invalid_response` 处理。
- 阈值按模型设定而不按模板，因为 D3 的阈值套到 Jev 上会使偏高率升到 24%。

## 单题判档

- `gpt-6-luna*` 使用不含 depth 的模板时按概率期望 `floor(Σk·p_k/Σp+0.5)` 取档，其余先按概率 argmax 取档、平票低档。
- `decision-model*` 仅当原档为 medium/high 且两档均在可选档位中时，以归一化概率期望与这两档索引的中点重判 medium/high，保留原 low/xhigh/max。
- `gemini-decision-1*` 的 argmax 为 high 时，若 xhigh 及以上概率和 ≥0.380，或该概率和 ≥0.350 且 high 及以上概率和 ≥0.780，则升到 xhigh（均按千分位取整）。`gemini-decision-2` 只用 argmax。
- Gemini 单题的判档置信度为空，保留 max，最终仍按业务模型能力裁剪。

## 执行与失败处理

- **预算**：整个判断过程（包括失败后的冷却写入）共用一个超时预算；预算耗尽允许冷却写入失败，不能延迟业务回退。容量满直接回退，不递归判断、不执行客户端工具。
- **合并与复用**：判定模型、提示模板、候选等级与投影输入（脱敏前）完全相同的判定合并为一次上游调用，成功结果在进程内复用 1 分钟，失败不复用。合并的首个请求被取消时，等待者在自身预算内重新判定。复用不写判定日志，也不占容量槽。
- **渠道与冷却**：按配置模型选择 System One 渠道，固定选中的模型行，按普通 API 渠道的策略处理失败。
  - 独立 API Key 收到上游 429 后，按明确的恢复时间冷却当前 Key，缺少有效提示时固定冷却一分钟。按当前 Key 尝试次数上限换 Key；全部启用 Key 冷却后才因 Key 耗尽升级渠道冷却。
  - 可恢复的网络故障按渠道策略换 URL，配置的同渠道重试延迟写入冷却。尝试耗尽后切下一判断渠道；请求级终止错误、取消或预算耗尽会结束判断。
  - 有效判定清除当前渠道、成功 Key 和实际模型的冷却与退避历史。
  - HTTP 2xx 的结构化错误或显式正文规则按有效错误处理，保留真实 HTTP 状态；无效答案记 502、换判断渠道，不写冷却。
  - 本地 RPM/并发拒绝跳过该渠道，未外发时不记上游尝试。
- **日志**：每次实际尝试独立记录日志及已报告的运营用量和费用，业务日志记录总判断耗时。
- **回退**：失败保留先前有效等级，无有效等级则使用原请求默认行为。

## 实测依据

### 状态与切档

- **Persistent**（2026-12-14，gpt-6.3-astra）：HTTP 直接把基线改为 `disabled`，WS 保留基线并追加 `disabled` 更新，两种形态的推理深度都由基线决定，`disabled` 约等于 xhigh。
- **Claude 消息级切档**（2026-12-22，opus-5-6）：约 15K 正文切档，改顶层重写约 15.4K，消息级只写约 97；缺少指令的后续请求不报错，但上一轮 thinking 会被丢弃。
- **降级确认**（2026-11-19 生产盲标）：被确认压住的降级 21 条中 8 条因此偏高、仅 2 条被救回，按现行规则回算可接受率 78.8→85.0%，判低 2.5→5.0%。离线 D3 低档建议在 ≥0.5 时判低 12%、<0.5 时 44%，Jev 两段均为 15%。

### 双题

- **阈值取档**（2026-11-17 离线主集）：按 choice 取档会把大量 high/xhigh 判成 medium，改按阈值后可接受率 Jev 75.9→85.3%、D3 75.0→87.9%。
- **Jev 深度门槛**（2026-12-21，jev-1.16.0 回放）：由 0.70 上调到 0.90。Jev 的深度 high 描述来自 491 条同批回归优化，尚不代表独立盲测结果。
- **`gpt-6-luna` 改两问**（2026-12-27 回放）：由单题 score 改为 choice 首题加 Jev 深度题。新投影 261 条可接受 87.7→93.1%（+15/−1），最佳 xhigh 命中 7→11/23；旧投影共识 230 条 92.2→90.4%（+4/−8），xhigh 命中 10→6/26。
  - 方案间有分歧的 63 条经三方重标，其余新投影样本为单人标注。门槛 0.75 由同批数据选出；另取旧投影 260 条独立样本（gpt-6.2-sol 单人标注）验证无提升，可接受 86.9→85.8%（+5/−8，p=0.58），xhigh 命中 9→6/31。
  - 新投影独立样本 146 条（12-26 剩余 36 条、m2 抓取 18 条、12-27 新会话 92 条），gpt-6.2-sol 与 claude-opus-5-5 双标，门槛固定 0.75：可接受 82.9→83.6%（+1/−0）与 88.4→91.1%（+4/−0，p=0.125），xhigh 判定 10→5 次、命中 2→4（两位标注者相同）。未见退步，但提升不显著；剩余误差以首题偏低为主。
  - 若沿用置信度回退，491 条中有 36 条低于 0.30，其中 31 条判档可接受。只移动单题期望阈值会使 xhigh 大量漏判，未采用。
- **`max` 处理**：生产盲标注中 `depth` 选 `max` 的样本多为 xhigh 级，真正需要 max 的极少；基线回放中主答案从不选 `max`，只在用户明确要求最高强度时出现。加第三问（max 门槛题、按风险升档）的回放没有净收益。
- **criteria 措辞与顺序**：更细的 criteria 会拉低中档置信度并把长审查推到 xhigh，state 加 phase/has_tools 无净收益。加入 `max` 后字母序会把多条中档样本推到 high。`max` 用“Research-grade…”措辞时普通样本与四档基线一致，含糊的“最难问题”措辞会让 xhigh/max 低置信度摇摆。
- **SubQ 专用模板**（2026-12-15，492 条相同的脱敏输入，Jev 模板与 SubQ 专用模板分别使用对应校准；两轮均参与校准，未模拟连续会话最终生效等级）：

  | 指标 | 原方案 | 专用模板两轮 |
  | --- | --- | --- |
  | 原标注可接受 | 439 | 450、450 |
  | 原标注精确命中 | 291 | 300、300 |
  | 低置信度回退 | 100 | 95、94 |
  | xhigh 及以上召回 | 33/83 | 33/83、32/83 |

  最早 196 条按共识标注分别可接受 191 和 190 条，精确命中 153 和 154 条。

### 单题

- **阿里云、OpenAI**（2026-11-16 同集回放）：按核心是否已定论区分使 xhigh 召回从近 0 提升。
- **OpenAI 指令**（2026-11-27 回放）：话题列举使方案已定的执行与收尾被判 xhigh/high，改后生产盲标 78.6→90.8%、共识 90.4→92.2%。
- **OpenAI 期望取档**：2026-11-19 三方共识金标回放 84.3→90.4%，dev/test/生产各 +5~6pp。
- **Gemini 指令**：“选最低够用档位”使 xhigh 召回仅 4/26。
- **`gemini-decision-1*` 升档**：2026-11-21 共识金标回放中，0.380 规则将最佳 xhigh 命中从 7/26 提至 16/26。2026-12-07 用两批归档响应复算新增的 0.350/0.780 条件，命中分别从 22/57 提至 24/57 和从 16/26 提至 17/26，均无新增误升。
- **`gemini-decision-2` 不升档**（2026-12-21 回放）：其 argmax 已判 xhigh 44 次（共识金标 26），沿用升档判 67 次。去掉升档后共识 230 条可接受 90.0→93.9%（+9/−0），截断改动后的新投影 178 条 86.5→93.3%（+12/−0），xhigh 召回 15/26、14/17。期望解码偏移 0.40 可接受率更高，但共识 xhigh 召回降到 8/26，未采用。

### 接口压缩

- 判断接口表中的压缩结论来自官方端点实测：Jev、OpenAI、Gemini 与阿里云为 2026-11-16，SubQ 为 2026-12-16（未压缩返回 200）。vllm-sr 沿用 System One 协议的 zstd，未单独实测，拒收时靠明文重发兜底。
