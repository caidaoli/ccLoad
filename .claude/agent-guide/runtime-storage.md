# 配置、管理账户、更新与存储

修改对应运行机制时读取相关章节。渠道级限流见 [routing.md](routing.md)，Responses WebSocket 生命周期见 [proxy.md](proxy.md)；原「关键机制」中的引导期配置说明位于本文件「系统设置与连接生命周期」章节。

- **OpenAI 缓存 TTL 持久化**（2026-11-10）：`logs` 及日志 API 新增 `cache_30m_input_tokens`、`cache_12h_input_tokens`，启动时沿现有列迁移为旧库补零默认值；单条、批量和混合存储同步均保留两列。旧日志不反推TTL；`cache_creation_input_tokens` 继续表示所有写入分桶总量。全局与渠道价格配置新增可选 `cache_write_12h_price`、`cache_write_12h_price_high`，缺省与显式零价不同，旧统一写入价的覆盖语义不变，详见计费契约。

## 系统设置与连接生命周期

- Antigravity 通过 SOCKS5 查询项目 ID 或订阅时，握手受共享查询的截止时间约束。单个等待者取消后，其他等待者仍可取得结果。查询超时会关闭仍在握手的套接字，同一连接池的其他请求可继续使用。

- **日志展示估算**：`logs.usage_estimate` 为可空 JSON 文本，字段为 `input_tokens`、`output_tokens`；SQLite、PostgreSQL、MySQL 的建表、迁移、单条/批量写入及混合复制必须保留。旧日志为空，不回填推测值；实际 token 与费用列、聚合查询不使用此字段。Cursor 多轮计费明细保存在可空的 `logs.cost_breakdown`；有快照时直接展示当时的分项费用，历史日志沿用原有明细计算。

- **系统设置与热更新**(`config_service.go`+`admin_settings.go`):`LoadDefaults` 启动读取配置；唯一写入口 `POST /admin/settings/batch` 由 `settingsUpdateMu` 串行化保存。`model_multimodal_fallback`、`model_custom_pricing`、`reasoning_auto` 和 `privacy_redaction` 由 `commitSettingUpdates` 在持久化成功后发布运行态快照，避免数据库终值与运行态错序；一次提交只含这些键时免重启，同时包含其他键则调用 `go s.triggerRestart()`，2 秒后重启生效。后端 `hotReloadedSettingKeys` 与前端 `hotReloadSettingKeys` 必须同步。其余设置继续使用启动缓存，不能在保存时顺手刷新。重启回调属于 `Server` 实例并由锁保护，禁止恢复为包级可变全局。
- **引导期配置只能是环境变量**:`ConfigService` 依赖已建好的 `storage.Store`,建库阶段消费的配置不可能迁进系统设置(要读设置得先开库,要开库得先知道设置)。`SQLITE_PATH`/`SQLITE_JOURNAL_MODE`(拼 DSN,`factory.go:buildSQLiteDSN`)、`CCLOAD_MYSQL`/`CCLOAD_POSTGRES`/`CCLOAD_ENABLE_SQLITE_REPLICA`/`CCLOAD_SQLITE_LOG_DAYS`(`factory.go:NewStore`)全属这一类,保持环境变量;运行期策略才进系统设置
- **全局限额与冷却时长**(`server.go:loadServerRuntimeConfig`):均为系统设置,启动读一次,改后重启生效。`max_concurrency`(全局并发信号量;三层同名警告见渠道级限流条)、`max_body_bytes`/`max_image_body_bytes`(Images 路径独立上限,同时约束 Responses WS 帧与 transcript,注入见 `newRequestBodyLimits`)、`cooldown_{auth,server,timeout,rate_limit,min,max}_seconds`(`loadCooldownSettings` 读出 `util.CooldownSettings`,经 `Store.ConfigureCooldown` 注入;下限>上限时整对回退默认)。旧 `CCLOAD_MAX_CONCURRENCY`/`CCLOAD_MAX_BODY_BYTES`/`CCLOAD_COOLDOWN_*` 已废弃,仍设置时启动打 WARN
- **下游请求读取超时**(`config/defaults.go`+`server.go:loadHTTPReadTimeout`+`main.go`):系统设置 `http_read_timeout_seconds`(秒,0=内建默认 120 秒,负数回退默认),启动读一次注入 `http.Server.ReadTimeout`,改后重启生效。它覆盖**请求头+请求体的整段读取**,和 `max_body_bytes` 是两件事:体积超限立即 413(`errBodyTooLarge`),读取超时是 408(`errBodyReadTimeout`),两条错误文案分别点名对应设置,别再互相误判——注意调大体积上限反而会让原本快速 413 的请求改为等到读取超时才失败
- **HTTP 正文共享内存预算**(`request_body_memory.go`+`proxy_handler.go`):`request_body_memory_budget_bytes` 为实例内所有进行中 HTTP 代理请求共享的正整数字节预算，默认 512MiB，设置页以 MiB 编辑，保存后重启生效。读取前按实际缓冲容量预留，扩容时同时计入新旧缓冲；gzip/deflate 每层预留 256KiB、br 每层 32MiB、zstd 每层 32MiB 解码工作区，解码器关闭后归还工作区。原始正文预留持有到 handler 返回，解析失败、取消与所有响应路径统一释放。预算耗尽不排队，HTTP/1 先终止剩余上传并关闭连接，返回 503 与 `Retry-After: 1`，不请求上游或触发渠道冷却；单请求体积超限仍 413，读取超时仍 408。此预算不限制进程总堆，不含协议改写、响应或 Responses WS transcript；WS 继续使用独立预算。配置按部署内存与并发正文大小调整，并为预算以外的内存留量。
- **入站压缩请求体**(`proxy_handler.go:parseIncomingRequest`+`content_encoding.go`):所有 HTTP 代理入口按 `Content-Encoding` 解码 gzip（含 x-gzip 别名）、deflate、br、zstd（可叠加）,`max_body_bytes` 约束**解码后**字节(解压炸弹同样 413);未知编码 415,压缩数据损坏 400,解码中读取超时仍 408。zstd 窗口限 8MB(RFC 9659)且单并发。解码后删除 `Content-Encoding`/`Content-Length`,上游只收明文,出站压缩(Codex OAuth zstd、Anthropic 第一方 gzip)照常按自身条件判断。WebSocket 不经此路径
- **上游超时**(`server.go:loadProtocolTimeouts`):`upstream_first_byte_timeout`(0=禁用,仅流式)、`stream_timeout`(0=禁用,流式总时长)、`stream_idle_timeout`(0=禁用,流式上游连续无数据)、`non_stream_timeout`(600s),首字节与非流式超时可按实际上游协议 `{protocol}_*` 覆盖;流空闲超时目前只有 `anthropic_stream_idle_timeout`(默认 180s,0=用全局值)一项协议覆盖。写回前调 `disableResponseWriteTimeout` 防 `WriteTimeout` 截断响应体
- **上调过的默认值**(`storage/migrate.go`):`max_body_bytes` 10MB→32MB、`non_stream_timeout` 120s→600s,迁移只改写仍等于旧默认值的记录,用户改过的值不动
- **上游连接最长复用时间**(`upstream_connection_age.go`+`codex_upstream_websocket.go`):`upstream_connection_reuse_limit_seconds`(默认 0=不限制)统一约束直连及渠道代理池中的 HTTP/1.1、HTTP/2、WebSocket 物理连接;达到时限后不再接收新请求,空闲连接立即关闭,在途请求/turn 完成后关闭,新请求自动建连。原生 WS 重连语义见「Responses WebSocket 会话与资源」;计划轮换不记失败、不触发冷却
- **上游 HTTP 连接池**(`server.go:buildHTTPTransport`+`upstream_connection_age.go`):所有渠道统一开启连接复用,每主机最多保留 20 条空闲连接,空闲超时 90 秒;Antigravity 只保留标准 HTTP/1.1 与按 refresh token 隔离 Transport 的协议/身份边界,不再覆盖连接池参数。Anthropic OAuth 按渠道账号身份与代理地址隔离 Transport（账号 UUID 优先,邮箱次之,缺失时用令牌/凭证摘要）,同一账号的令牌轮换保持连接池,不同账号不会复用物理连接或 uTLS 会话缓存。OAuth 凭证池与普通渠道代理池共用容量为 8192 的 LRU 客户端缓存；普通 API Key 渠道继续按代理地址共享连接。淘汰与关闭服务时拒绝旧 Client 的新请求、关闭空闲连接，并在在途响应关闭后清理连接；即使连接最长复用时间为 0，也保留该退休边界。启动时以持久化渠道总数计算每个 Transport 的 `MaxIdleConns=min(max(渠道数,1)×2,1024)`;渠道代理和凭证各有隔离 Transport,所以该值不是进程级套接字硬上限,运行期增删渠道不会改写已在用的 Transport
- **上游重定向**(`upstream_connection_age.go:refuseCrossOriginRedirect`):直连、渠道代理与 OAuth 凭证池的 Client 只跟随同源(scheme+host+端口，默认端口归一)重定向，最多 10 跳。net/http 跨域只剥 `Authorization`/Cookie，`x-api-key`、`x-goog-api-key` 与渠道自定义凭证头会原样带走，所以跨源一跳直接失败为 `util.ErrUpstreamInvalidResponse`(502、渠道级、切换下一个渠道),不把 3xx 透传给客户端。需要读 `Location` 的专用请求自行设 `CheckRedirect`

- **上游 HTTP/2 健康探测**(`server.go:buildHTTPTransport`+`codex_utls_transport.go:newCodexUTLSH2Transport`):普通 HTTPS 与专用 uTLS H2 连接共用 30 秒无入站帧后发 PING、15 秒无应答关闭连接的策略。只作用于实际使用 H2 的连接,不改变 H1/代理协议选择;这是连接级探测,不替代首字节/流式总超时、下游 SSE 心跳或 WebSocket 心跳,也不恢复已中断的生成。

## 动态思考等级

- 系统设置 `reasoning_auto` 使用 JSON：`enabled`、`decision_model`、`business_models`、`timeout_ms`，以及可选 `prompt_template`、`custom_prompt`；旧配置中的 `decision_channel_id` 作为未知字段忽略，不再固定渠道。默认关闭，空业务模型名单不启用任何模型；名单按去除思考后缀后的逻辑模型精确匹配，不支持通配符；保存时每个业务模型须有已启用聊天渠道且目录可查到至少两档等级（见[路由契约](routing.md)），设置页弹窗只请求 `GET /admin/reasoning-auto/prompts`：判断模型候选取 `decision_models`（已启用决策渠道的启用逻辑模型），业务模型候选取 `business_models`（已启用非决策渠道中满足该条件的逻辑模型），不加载完整渠道列表，也不在前端复制目录。models.dev 快照 schema v2 增加 `reasoning_efforts`；v1 缓存仍装载价格但丢弃 ETag，下次同步全量拉取。超时范围 100–10000 ms，默认 2000 ms。保存后热生效（`Server.reasoningAuto` 原子快照，`commitSettingUpdates` 发布）：下一个请求按新名单判定是否走动态等级，一次判断只读一份快照（包括指令），跨渠道重试不混用保存前后的配置；已有会话状态不清空，按 TTL 过期。热生效键集合为后端 `hotReloadedSettingKeys` 与前端 `hotReloadSettingKeys`，两处须同步；批量保存含其他设置时仍重启。
- 判断指令：`prompt_template` 空或 `auto` 按最终重定向后的实际模型匹配 `jev`、`vllm-sr`、`subq`、`aliyun`、`gemini`、`openai`，未知模型沿用 Jev；也可固定某个内置模板。`custom` 必须带完整 `custom_prompt`，其他模式不得带自定义内容。快照含 `instructions`、五档 `criteria`（low/medium/high/xhigh/max），以及可选 `depth`（instructions 与 high/xhigh/max 三档 criteria）；每段文本非空且至多 8192 UTF-8 字节，整个自定义 JSON 至多 65536 字节。`GET /admin/reasoning-auto/prompts` 返回内置内容、模型匹配前缀及 `model_templates`（按服务端真实二级重定向和请求体模型规则解析的逻辑模型→模板集合）；编辑器直接使用该集合，不复制路由算法。弹窗编辑内置内容后转自定义，切换模型保留自定义，恢复模型默认时清除快照；内置只保存模板标识，不保存复制文本。跨渠道对应多个提供商时，自动模式在实际调用时选择，编辑前须先指定模板。
- 动态判断及管理渠道测试按实际模型选择原生接口，手选指令不改变接口：Jev、`vllm-sr/d3*` 和 `subq-snap-1.3*` 使用 System One，vllm-sr 模板与 Jev 共用两问内容（独立模板置信度低、回退多，已于 2026-11-27 撤回），阈值仍按模型单独校准；阿里云 `decision-model*` 使用 `/compatible-mode/v1/systemone`（state 为序列化 conversation JSON 字符串）；`gemini-decision*` 使用 `/v1beta/decisions`、`x-goog-api-key`；`gpt-6-luna*` 使用 `/v1/decisions`、Bearer，后二者使用 input 字符串。明文请求体 ≥4 KiB 时按实际模型和原生协议选编码（`reasoningDecisionEncoding`，与 Codex/Anthropic 共用 `compressRequestBody`）：Jev 与 OpenAI 用 zstd（OpenAI 拒收 gzip），Gemini 用 gzip（zstd 返回 415），阿里云忽略 `Content-Encoding` 故保持明文（2026-11-16 官方端点实测）。`subq-snap-*` 虽共用 Jev 协议，仍直接发送未压缩 JSON（2026-12-16 SubQ 官方端点实测，zstd 和 gzip 均返回 422，未压缩返回 200）。请求规则已设编码时不压，调试日志记录明文。压缩请求返回 400/415 时立即以明文重发一次，明文 200 才按“渠道 + 请求域名 + 提供商”记入进程内 `plainRequestTargets`，此后该目标只发明文（重启后重新探测）；明文也失败不标记。Jev、vllm-sr 和 SubQ 内置有 depth，保留两问 choice、主问题置信度门槛和 depth 的 max 降为 xhigh；三家默认单题 score：阿里云中文、Gemini 和 OpenAI 英文（判断指令与五档标准一并切换，用户任务正文不翻译）。阿里云和 OpenAI 按剩余工作核心是否已定论区分 high 与 xhigh（2026-11-16 同集回放使 xhigh 召回从近 0 提升），OpenAI 另排除转述、按给定标准执行等步骤；Gemini 保留原五档标准与指令（去掉“选最低够用档位”，该措辞使 xhigh 召回仅 4/26）；OpenAI 使用独立指令，要求按剩余工作本身而非话题判断，xhigh 不列举支付、并发等话题（2026-11-27 回放：话题列举使方案已定的执行与收尾被判 xhigh/high，改后生产盲标 78.6→90.8%、共识 90.4→92.2%）；`gpt-6-luna*` 按概率期望 `floor(Σk·p_k/Σp+0.5)` 取档（2026-11-19 三方共识金标回放 84.3→90.4%，dev/test/生产各 +5~6pp），其余先按概率 argmax 取档、平票低档；`decision-model*` 仅当原档为 medium/high 且两档均在可选档位中时，以归一化概率期望与这两档索引的中点重判 medium/high，保留原 low/xhigh/max；`gemini-decision-1*` 的 argmax 为 high 时，若 xhigh 及以上概率和 ≥0.380，或该概率和 ≥0.350 且 high 及以上概率和 ≥0.780，则升到 xhigh（均按千分位取整）。2026-11-21 共识金标回放中，原 0.380 规则将最佳 xhigh 命中从 7/26 提至 16/26。2026-12-07 用两批归档响应复算新增条件，命中分别从 22/57 提至 24/57 和从 16/26 提至 17/26，均无新增误升。`gemini-decision-2` 只用 argmax：2026-12-21 回放中其 argmax 已判 xhigh 44 次（共识金标 26），沿用升档判 67 次；去掉升档后共识 230 条可接受 90.0→93.9%（+9/−0），截断改动后的新投影 178 条 86.5→93.3%（+12/−0），xhigh 召回 15/26、14/17。期望解码偏移 0.40 可接受率更高，但共识 xhigh 召回降到 8/26，未采用。Gemini 单题的判档置信度为空，保留 max，最终仍按业务模型能力裁剪。无效答案和拒答沿用判断失败回退；没有报告的用量不虚构为已知。自定义保留其来源模板是否含 depth 的策略。 两问取档门槛按实际模型匹配：`jev-*` 首题 high 概率门槛 0.40、深度 xhigh 概率门槛 0.90（2026-12-21 按 jev-1.16.0 回放由 0.70 上调）；`vllm-sr/d3*` 分别为 0.20/0.45。`subq-snap-1.3*` 自动选择 `subq`，首题使用专用指令，档位描述和深度题沿用 Jev，门槛见[动态思考等级](proxy.md#动态思考等级)。2026-12-15 用 492 条相同的脱敏输入比较 Jev 模板与 SubQ 专用模板，分别使用对应校准。两轮专用模板回放按原标注均可接受 450 条、精确命中 300 条，原方案为 439 和 291 条。低置信度回退从 100 条降至 95 和 94 条，xhigh 及以上召回从 33/83 变为 33/83 和 32/83。最早 196 条按共识标注分别可接受 191 和 190 条，精确命中 153 和 154 条。两轮均参与校准，未模拟连续会话最终生效等级。Jev 的深度 high 描述来自 491 条同批回归优化，尚不代表独立盲测结果。已固定模板或使用 `custom` 的配置保留原指令。
- 判断服务沿用渠道管理，判断渠道只能是 System One 渠道。System One 是认证类型 `auth_type=system_one`（由“添加 → 决策渠道”入口新建：预设对话框选 TypeSafe/Gemini/OpenAI/阿里云/vllm-sr/自定义并填 Key，打开编辑器时预填 URL 与 `decision-auto` → 预设模型的重定向；提供商按重定向后实际模型识别，故 `decision_model=decision-auto` 可跨提供商故障切换；中文界面统称“决策渠道”，之后不可改），URL 不声明协议，凭证与存储口径同 API Key（`model.UsesAPIKeyCredentials`），不可带 OAuth 凭证或管理账户。它是独立上游决策能力，不增加聊天协议转换；下游 `POST /v1/systemone` 按实际模型适配原生决策接口，独立于动态思考设置。模型发现默认走 `GET /v1/models`；Google/OpenAI 官方域名按原生目录读取已支持的决策模型，不合成上游未列出的模型；阿里云部署目录可能不列决策模型，此时手动添加 `decision-model`。定时聊天检测跳过决策渠道；手动测试按实际模型调用上述原生接口，测试请求不带 `client_protocol`（带了返回 400），普通渠道仍必填。
- 日志可空 `reasoning_decision` JSON 是持久化和管理 API 契约，决策调用日志以请求协议 `system_one` 区分（无独立来源）；开启 Debug 日志时，判断调用与手动测试同代理尝试一样保存实际发送的 System One 请求（凭证脱敏）及上游原始响应，未形成响应时记录传输错误；三种数据库及混合存储读写均需保留。旧日志元数据为空时行为不变。TypeSafe 旧错误分析设置与 `jev` 日志来源继续退役。
- 日志可空 `privacy_masked` JSON（`secret/personal/word/custom`，只写非零组）记录本次尝试实际外发正文中本 scope 可还原的去重占位符数；未触发为 NULL，仅管理员日志视图返回，令牌视图白名单不含；三种数据库及混合存储读写均需保留。

## 隐私脱敏

- `auth_tokens.privacy_mode` 的空串跟随全局开关，`on`、`off` 覆盖开关，沿用全局规则。编辑令牌时省略字段保留原值，显式空串恢复跟随。HTTP 的 API 和网页认证固定令牌模式，Responses WS 在每轮取得槽位后重新校验并固定。不要在鉴权后单独查缓存回退到全局模式。
- `logs.privacy_mask_ns` 记录自本次请求上一条业务尝试日志以来的业务扫描耗时，首次含入口阶段。自动判档日志单独记录本次判档的扫描耗时，判档被拦时同样记录。隐私拒绝的请求日志带拒绝前的扫描耗时。SQLite、MySQL、PostgreSQL 和混合存储均保留，默认零。仅管理员日志返回正值，令牌视图不返回。运行状态按请求或回合结束时的总耗时统计，包含判档扫描，策略拦截与处理失败共用拦截计数。

- `privacy_redaction` 为 JSON 设置，默认 `{}`（总开关关闭、密钥密码规则预选、个人信息关闭）。保存成功后在 `settingsUpdateMu` 内发布 `Server.privacyPolicy` 原子快照，在一个请求或 WS 回合内固定使用。自定义词表、规则独立于密钥和个人信息开关。
- `privacy.NewPolicy` 预编译规则。预筛选按正则语法推导必含字面量与无法跨越的分隔符，保持锚点和词边界语义。对至少 128 字节的文本，各规则共用一次扫描生成的三字节索引，仅排除必含片段缺失的候选。遇到 ſ 或 K 时额外检查可能折叠为 s 或 k 的区段，保留原文字节偏移。
- 普通文本（含短消息）与工具 JSON 共用同一策略的两代检测缓存，合计最多 131072 段正文和 524288 个命中，只存摘要、日期、偏移、类型和匹配上下文。缓存按摘要分 16 片，各自加锁并平分容量，避免并发请求在同一把锁上串行；单段命中超过 16384 个时不缓存。工具 JSON 缓存规则和键名命中，调用方已知值独立处理。启用生日规则时，年龄判定上界跨 UTC 日期后重新检测。检测缓存和本轮 JSON 去重的摘要在 amd64 上用 BLAKE2b-256，其他架构用 SHA-256，不影响占位符的 HMAC。
- 设置页弹窗分为基础规则（含允许名单）、自定义规则、测试预览。按命中类型共用拦截设置，失去检测来源的拦截需恢复检测或显式移除。切离预览清空输入框和结果，样例只在编辑器打开期间留在内存，切回时按最新草稿自动重跑。Esc 关闭整个编辑器并清空样例。预览调用 `POST /admin/privacy-redaction/preview`（`admin_privacy_preview.go`），以未应用草稿强制启用、用一次性 `privacy.Preview` 引擎处理≤64KiB样例，不读写线上字典、不持久化、不外发。弹窗“应用”先以空样例调用同一 preview 接口做服务端校验（RE2、匹配空串等），失败保持弹窗并显示原因。热更新键须同时维护前后端集合。
- `internal/privacy` 的规则参考 magpie `c74b932c8288e8aa103d0a231b57f3d71bd75b6d`，来源许可证为 `LICENSE.magpie`。HMAC 占位符及还原字典按调用方 Token hash 隔离，字典只保存在本进程内；空身份使用请求独立引擎。占位符为 `system_settings.privacy_placeholder_key` 密钥下的 HMAC：迁移时生成一次，重启和更新沿用，管理接口不展示、不可写（`admin_settings.go:internalSettingKeys`），缺失或格式错误时拒绝启动，不临时换随机密钥，否则历史占位符全部改写并击穿 prompt cache。混合模式首次导入随配置表带入，保留已有 SQLite 时每次启动以主库密钥覆盖本地。同一 scope 同一值及其 JSON 表示确定，原始语法片段与解码字符串即使值相同也使用不同占位符，淘汰后再出现仍得到相同占位符。字典逐值记录最近使用时间，空闲 24h 过期；总计最多 65536 个值 / 32MiB 原值与占位符，单 scope 4096 值；scope 只在持有值时存在，数量受总值数约束，不另设上限。满时按 LRU 淘汰空闲超过 1h 的值，可淘汰的不够才拒绝发送，不退回明文。重启或过期后字典为空，无法还原仅存在于上游隐藏历史中的旧占位符；客户端重放明文后会得到相同占位符并恢复还原。
- 拦截错误用 `errors.Is(err, privacy.ErrBlocked)` 识别，响应和日志仅公开首个被拦截文本或工具结果中的类型，按首次命中顺序去重，不回显原值或外层错误。日志页在所有语言下原样显示 `local: request blocked by privacy policy: KIND, KIND`。
- 请求日志信息列的本地错误统一使用英文。手动和定时检测仅在写入日志时转换本地错误提示，保留管理接口文案及上游原始错误。
- 预览响应保留 `masked/hits`，命中项增加 `source`（`builtin/word/custom`）与词表/自定义规则的零基 `rule_index`；复用生产 `Policy.scan` 并按实际替换优先级标记首个命中的来源，不把这些元数据加入线上字典或检测缓存。`warnings` 始终为数组，`broad_pattern` 指明零基自定义规则编号：按实际捕获范围覆盖多数普通样例时提示，但不拒绝应用或保存；空样例校验同样返回警告。测试预览页签与应用后的设置页展示警告，预览接口返回 `Cache-Control: no-store`。
- 文本正文上限 64MiB、JSON 深度 128、单文本 65536 个命中；配置上限 2MiB，words/allow 各256项、单项512 Unicode字符且不含换行，rules最多32条（kind最长24大写字母/数字/下划线，以字母开头；prefix 3–64字符或RE2 regex最多300字符二选一；有捕获组取首个参与匹配组）。API 无效配置拒绝持久化和发布；错误消息不回显原值。
- 接线、协议与恢复边界见 [代理契约](proxy.md#隐私脱敏)。开关关闭后，已有字典仍用于还原上游历史占位符，客户端回传的签名思考仍会解封为上游原文，见代理契约。

## 已下线设置

- TypeSafe（Jev）错误分析已移除。`TypeSafe_enabled`/`TypeSafe_api_key` 旧行保留在 `system_settings` 中不删，迁移不再播种；`admin_settings.go:internalSettingKeys` 让列表/单项查询不展示、批量写入按未知设置拒绝。历史 `log_source=jev` 日志行同样不删，但前后端不再识别该来源：读出按 proxy 归一，仅在“全部日志”中可见，不再有 Jev 专属标记、消息解析和 Debug 入口。
- 设置页将 API Token 登录和程序更新并入高级，按全局冷却规则、Token 登录/渠道显示、更新间隔/渠道/检查按钮排序；容器说明紧邻只读更新控件。

## API Token 网页登录

- 管理员密码登录限流基于可信代理规则解析出的客户端 IP：IPv6 同一 `/64` 共用尝试/锁定预算，IPv4 按单地址计数，IPv4-mapped IPv6 与对应 IPv4 共用预算。失败日志保留真实客户端 IP；成功的管理员密码登录清除对应预算，API Token 登录不能清除该预算。

- **趋势查询边界**：`/admin/metrics`、`/dashboard/metrics` 的 `bucket_min` 缺省为 5，显式传入必须为正整数且可表示为 Go 时长。按存储相同的对齐方式计算含首尾桶的数量，超过 10,000 桶返回 HTTP 400，调用方需缩短范围或加大粒度；不能让空数据补桶绕过资源上限。499 的已计费用量/成本保留在趋势中，次数与耗时仍排除取消请求。

- 系统设置 `api_token_login_enabled`、`api_token_show_channels` 均默认关闭，保存后重启生效。登录页始终保留 Token 入口；关闭时 `/login` 的 `api_token` 模式返回 403 和「未开启API Token登陆，请联系管理员」。启动时清除持久化 Token 网页会话，重新开启必须重新登录；管理员密码登录与普通 API 认证不受影响。
- 渠道显示只作用于 API Token 网页身份，管理员与未登录公开摘要保持原行为。隐藏时后端清空渠道筛选，裁剪渠道名称/ID、渠道选项及趋势中的渠道序列，前端隐藏相应列、筛选和图表。统计保留原有行和计算口径，不合并不同渠道的同名模型；投影不能修改缓存中的原始统计。开启显示也仅返回 Token 自身调用中的渠道身份，不返回渠道 URL、Key 或管理配置。

## 渠道管理与定时检测

- 普通 API Key 渠道可独立开启 `reachability_enabled`，正常间隔 `reachability_interval_minutes` 为 1–1440 分钟，新渠道默认 15。手动入口 `POST /admin/channels/:id/reachability` 立即检查所有启用地址。HEAD 不带查询串、用户信息、请求规则或推理凭据，不跟随重定向。各地址独立调度，网络错误和 5xx（501 除外）合计连续失败，前两次各隔 10 秒复检，第三次进入进程内探活冷却，随后按 5、10、20、30 分钟间隔复检，封顶 30 分钟。可达时清零并恢复正常间隔，仅解除探活冷却。全部地址冷却时沿用全冷却兜底配置。此状态不写代理统计，重启清空。
- 草稿余额查询 `POST /admin/channel-management/balance-preview` 接收管理账户字段和可选 `proxy_url`，不写渠道或额度快照，不轮换已保存凭据。

- 手动渠道测试显式指定 `key_index` 时可以测试禁用或冷却中的 Key，仍校验该 Key 的模型范围。测试成功不会重新启用 Key。省略索引和凭据时，自动选择会跳过禁用的 Key。

- 渠道编辑器从 `GET /admin/channels/:id/editor` 读取同一数据库快照的配置、模型和 Key，并保存响应体的 `version`（不下发 `ETag` 头：反向代理压缩会弱化或删除它）。完整表单通过 `If-Match` 提交，版本不符返回 412，保留当前草稿以便核对；重新打开后加载最新配置。配置、Key 与管理账号设置在同一事务写入。运行时冷却与 OAuth 令牌刷新不使草稿过期。

- **渠道与 Key 写入原子性**：管理端创建渠道及其 Key、编辑渠道时替换完整 Key 集合，均在同一存储事务提交配置/模型与 Key；失败不遗留新渠道，也不删除旧 Key。模型刷新在同一事务校验渠道模型快照及完整 Key 行身份、凭据、禁用和范围策略后提交模型与 Key 范围，冲突重新读取；不得用旧探测结果覆盖提交窗口内的手工禁用、范围编辑或 Key 重排。

- **模型发现请求头**：普通 API Key 渠道获取、单 Key 探测及批量刷新模型时默认发送 `User-Agent: ccLoad/<版本号>`，再应用渠道 `custom_request_rules.headers`，认证头仍受既有黑名单保护。新增或编辑预览提交当前未保存的 `custom_request_rules` 并复用渠道校验；GET 模型请求不应用 body 规则。显式删除 UA 时不允许 Go 自动补回默认 UA。OAuth 模型发现保留各提供商的专属身份。上游 Cloudflare 验证通过响应头及正文分类，在最终错误中保留验证原因和 HTTP 状态，不回显验证页 HTML。

- **批量模型刷新**：`merge` 保留渠道已有模型行，`replace` 移除未返回的模型（仍保留失败 Key 所需模型及已配置的多目标组）。Cursor 渠道的覆盖刷新必须得到非空实时目录，Bridge 不可用时保留原配置并报告失败；只读发现仍可展示内置目录。只有 Key 范围变化也返回 `updated` 并失效缓存。并发：前端每渠道单独请求、最多 4 个渠道同时在途；后端单渠道内逐 Key 探测最多 4 个并发（`modelFetchKeyConcurrency`），结果仍按 Key 顺序聚合，与串行一致；30 秒超时由该渠道全部 Key 共享。
  - 重算范围：`replace` 按每个成功探测的 Key 重算 `allowed_models`、`detected_models` 和空范围状态；`merge` 只重算 `model_scope_auto=true` 的 Key，不受限 Key 与手工白名单是策略而非探测产物，保持不变。重算以本次探测为准，不与旧范围取并集。失败或未探测 Key 保留原范围，模型名归一化时仍按原能力边界重映射。
  - 结果归属：探测结果按探测时的行 ID 与凭据重新绑定到写库前读取的 Key 行；同一凭据可配置多行，各行探测状态独立。探测期间被删除、重写或改值的 Key 视为未探测，不按 `key_index` 或凭据套用其他行的结果。
  - 匹配规则：按实际路由的最终上游模型匹配，包含自定义 body `model` 规则，Gemini 路径保持自身模型语义；编辑器探测（`editorFinalUpstreamModels`）使用同一规则。手工编辑渠道模型表保留已有探测范围；新模型不在该范围内时，需重新探测并应用 Key 范围。
  - 来源标记 `model_scope_auto`（持久化/API 字段）：`detected_models` 也保存归一化产生的手工目标边界，不能用非空判断来源。旧记录默认 false，不推断历史来源。覆盖刷新、编辑器明确应用探测结果（含范围不变仅转为自动）置 true；手工修改 Key 范围置 false；普通编辑、归一化和裁剪保留来源。API 省略该字段时仅在范围未变时保留原值；CSV 列 `api_key_model_scope_auto` 按 Key 顺序保存布尔数组，缺列同样保守保留。
- **渠道模型多行存储**：`channel_models` 仍以 `(channel_id, model)` 为主键；`model_variants` 保存同名模型的有序 JSON 行组，非空时为权威数据。旧 `redirect_model`/`disabled`/`pricing` 列只投影首个启用行（全停用则首行），以便旧查询读取代表值；旧库无 JSON 时按单行读取。损坏的 JSON 必须报读取错误，不得静默退回代表列。保存、批量导入和刷新都按请求模型+实际目标的行身份处理价格与停用状态。
- **渠道管理账户**(`channel_management_service.go`+`admin_channel_management.go`+`model/channel_management.go`):仅限 `auth_type=api_key` 且不含官方 OpenCode URL 的渠道(`supportsChannelManagement`),在 `oauth_credential` 字段存放版本化私有封套(`ChannelManagementEnvelope`,kind=`channel_management`,version=1)。三种 profile:`new_api`(New API,含 `user_id`、支持签到+余额)、`sub2api`(Sub2API,仅余额)、`sub2api_pro`(Sub2API Pro,签到+余额)。所有写入走 `CompareAndSwapChannelManagement` CAS,并发安全;`acquireChannel` 渠道级互斥保证同一渠道的余额刷新/签到/设置修改序列化。每日自动签到由 `channel_management_scheduler.go` 驱动:启动立即补偿扫描+每分钟定时扫描,按服务器本地时间 `HH:MM` 判到期,`LastScheduledDay` CAS claim 保证幂等;4 worker 并发执行,签到结果写 `log_source=checkin` 审计日志。手动签到/余额刷新走 Admin API `POST /admin/channels/:id/management-account/{checkin,balance}`。请求体写出后拒绝 uTLS 重放(`errManagementRequestAlreadySent`),POST 结果不确定时回读状态判定(`uncertain`)。CSV 导入导出支持 `management_daily_checkin_enabled`/`management_daily_checkin_time` 列,`oauth_credential` 列同时承载 OAuth 凭证和管理封套。编辑器端点 `GET /admin/channels/:id/editor` 回填凭据(`channelManagementEditorView`)供前端渠道编辑弹窗的管理账户区显示
- **MiniMax 手动生图检测**：自动协议的 API Key 渠道支持 `api.minimax.io`、`api.minimax.cn`、`api.minimaxi.com`。当上游以 HTTP 2xx 返回[已知业务错误](https://platform.minimax.cn/docs/api-reference/image-generation-t2i)时，检测结果用 `upstream_status_code` 保留原 HTTP 状态，`status_code` 记录有效状态。1026/2013 属于请求内容或参数错误（400），默认不重试、不冷却；1004/2049、1008、1002 分别按 401、402、429 套用既有 Key 策略。上游非 2xx 保留实际状态。
- **每日定时检测**(`channel_check_scheduler.go`):渠道独立配置 `scheduled_check_enabled`、`scheduled_check_interval_minutes`（1–1440 整数分钟，默认 300）、`scheduled_check_start_time`（服务端本地时间 `HH:MM`，默认 `00:00`）与 `scheduled_check_model`。每天从开始时间按间隔执行至当天结束，次日重新开始；按整分钟调度，停机/忙碌错过的时间点不补跑，渠道之间独立执行，同渠道禁止重叠。保存后从下一个未来计划时间点生效，继续遵守渠道开关与可用时段。渠道级冷却期间跳过定时检测，冷却到期后按原计划执行。执行定时检测前另行核对已确认的 Accio 账号额度窗口，窗口有效时跳过。OAuth 渠道复用管理测试的凭据准备流程，按需刷新过期凭据，不依赖 API Key 表；普通 Key 渠道按模型白名单选择未禁用、未冷却的 Key，全冷却时跳过。CSV 导入导出支持全部四项，旧 CSV 缺列时更新保留原值、新建使用默认值。启动迁移一次性将旧全局小时间隔换算为分钟并删除旧设置；旧全局为 0 时保持渠道检测关闭。
- **CodeBuddy OAuth 签到与余额**：复用 `managementCheckinLoop` 的服务器本地时间扫描，在每日 09:00、21:00 两个时点调用 CodeBuddy 计费接口签到并查询有效套餐余额；签到业务错误（例如今日已签到）不阻断余额查询。管理端可通过 `POST /admin/channels/:id/codebuddy-checkin` 手动签到，通过 `POST /admin/channels/:id/oauth-usage` 与批量用量接口手动刷新余额。余额快照通过 OAuth 凭证 CAS 写入 `oauth_usage`，渠道列表和 OAuth 用量卡片只展示安全的剩余积分值。

- **定时检测协议**：优先检测已声明协议的 URL，并按该 URL 的 `Protocols` 顺序发送原生协议请求；未声明时按 OpenAI → Anthropic → Codex → Gemini 探测，仅协议端点不支持时继续下一协议。切换 URL 后重新选择协议，不受渠道 `protocol_transform_mode` 影响；手动检测仍使用用户指定的客户端协议与渠道转换策略。

## 发布与更新

- 发布必须使用仓库 Skill:Codex 调 `$ccload-release`,Claude Code 调 `/ccload-release`;唯一源码在 `.agents/skills/ccload-release/`,`.claude/skills/ccload-release` 只是软链接
- 无参数默认 Beta;只有显式 `stable` 才发稳定版。Tag 只允许 `vX.Y.Z-beta.N` / `vX.Y.Z`
- `.github/workflows/test.yml` 是提交级唯一发布门禁:`master` 的完整 SHA 必须通过后端测试、Web 验证、构建、五平台交叉编译、lint 和 PostgreSQL 集成测试,发布脚本才允许打 Tag;交叉编译同时为 Release 预热按平台区分的 Go 构建缓存(Tag ref 的缓存互不可见,Release 只恢复不保存),GOCACHE 仅 master push 保存且保存前剔除本 Job 未用条目,防止滚动缓存无限膨胀。`.github/workflows/release.yml` 只校验 Tag、构建多平台产物并生成 Release 和 GHCR 镜像;Beta=`prerelease=true` 且不改 GitHub latest,镜像发布精确版本 Tag+`beta`;稳定版更新 GitHub latest,镜像发布精确版本 Tag+`latest`,且该稳定版为 SemVer 最高版本时同步把 `beta` 别名推进到它(存在更高 Beta Tag 时不动,禁止降级)——`beta` 别名语义=全渠道 SemVer 最高版本,与 `preview` 更新渠道一致
- GitHub Release 仅上传 ccLoad 各平台二进制和 `checksums.txt`,不再分发 `cursor-sdk-bridge-*` 旧更新器兼容附件;使用 `v4.7.3-beta.1` 旧更新器的用户需手动升级。
- Homebrew 使用本仓库 `Formula/ccload.rb` 作为 tap,安装四种 macOS/Linux Release 二进制并校验 SHA-256;稳定版 Release 成功后工作流更新 Formula 并普通推送 `master`,Beta 不更新。更新脚本拒绝版本回退。安装入口设置 `CCLOAD_CONTAINER=1` 复用现有外部更新托管模式,统一通过 `brew upgrade` 升级;服务工作目录为 Homebrew `var/ccload`,配置和数据保留在 Cellar 外。使用与失败恢复见 `docs/guide/deployment.zh-CN.md#homebrew`。
- 官方容器直接打包同一 Release 的 ccLoad Linux 二进制;Cursor SDK Bridge 在镜像构建时从 Cursor 官方下载 `bridge.lock` 锁定版本并校验 SHA-256。`CCLOAD_CONTAINER=1` 时不启动版本检查或进程内更新,`auto_update_*` 设置只读;稳定版/测试版分别通过 `latest`/`beta` 镜像标签切换
- 非容器部署的单一更新管理器同时负责前端版本提示和可选自动应用;默认 `auto_update_channel=stable`,`preview` 同时考虑稳定版/测试版并按 SemVer 取最高版本;`auto_update_interval_hours=0` 只关闭定时检查——设置页「检测更新」按钮走 `POST /admin/update/check`(`HandleManualUpdate` → `UpdateManager.CheckNow`,互斥单飞),在任何间隔值下都执行完整检查/校验/替换流程;容器部署不注册该入口

## 存储

- 存储相关配置全是引导期环境变量,不进系统设置(原因见「关键机制」引导期配置条)
- 模式:纯 SQLite(默认)/ 纯 MySQL(`CCLOAD_MYSQL`)/ 纯 PostgreSQL(`CCLOAD_POSTGRES`)/ 混合(主库 DSN + `CCLOAD_ENABLE_SQLITE_REPLICA=1`)
- 互斥:`CCLOAD_MYSQL` 与 `CCLOAD_POSTGRES` 同时设置 → `log.Fatal`
- PG DSN:URL(`postgres://user:pass@host:5432/db?sslmode=disable`)或 libpq 关键字串;驱动 `pgx/stdlib`
- 混合数据流:SQLite 是权威库,配置/鉴权/Key/冷却/设置/日志都同步读写 SQLite,提交成功即返回;主库只由进程内 write-behind worker 写入,同一实体合并最终状态,失败 10 秒后重试。分析读默认 SQLite,本地分析读取失败才允许回退主库。Web session 与 DebugData 仅存 SQLite
- 混合启动:仅首次创建 SQLite 文件时从主库一致性快照导入配置;`CCLOAD_SQLITE_LOG_DAYS=0` 全局关闭启动日志导入,否则每次启动都要求主库可用,SQLite 有日志时从主库增量导入 `time > MAX(sqlite.logs.time)` 的尾部日志,SQLite 日志为空时才按该变量限制首次日志窗口;已有 SQLite 配置禁止被启动恢复覆盖（仅 `privacy_placeholder_key` 沿用主库的值）。SQLite DSN 必须启用 `PRAGMA foreign_keys=1`
- 混合边界:单实例、单写者;不支持外部直接修改主库或多个混合实例。无 outbox,进程退出允许丢失待同步内存任务;日志写入/清理仅单次 best-effort,不进入 10 秒重试,新日志批次可替换旧批次并计入 dropped
- 刷新 journal（沿用表名 `codex_refresh_journal`，Codex 刷新及 Anthropic 过期凭证导入共用）与凭据同属敏感持久数据：grant 指纹唯一，发送前原子 claim，成功 receipt 仅写一次；不随渠道删除、不按时间清理。SQLite/MySQL/PostgreSQL 共用语义，混合模式仅同步读写权威 SQLite，不走异步复制或主库回退。从主库首次恢复配置到新 SQLite 时，在同一恢复事务中搬运主库已有的刷新记录，只补本地缺少的 grant，不覆盖本地权威记录；不为缺少记录的凭据伪造未完成申领，这类 grant 在下次刷新时正常申领一次。远端配置副本不能替代包含 journal 的本地数据库备份。
- SQLite 连接:写连接只有一条,串行化所有事务;WAL 文件库的日志分析读(列表、统计、趋势、健康度、今日成本等 `readAnalytics` 系方法)改走 4 连接 `query_only` 只读池,避免跨周统计占住写连接数秒,导致冷却清理(3 秒)和 OAuth 被动用量(2 秒)等短超时写入 `context deadline exceeded`。非 WAL 或内存库保持单连接
- 混合健康:Ping 只检查权威 SQLite;`RuntimeMetrics` 暴露主库 pending/failures/dropped/last_success
- 混合队列:按实体合并内存终态;高基数脏实体达到 10000 时折叠为一次 SQLite→主库全量状态对账,不静默丢失运行中配置任务
- 模型冷却与 URL 禁用状态写 SQLite 后作为渠道聚合终态异步复制主库,渠道删除时级联清理
- **Claude 重置并发控制**：按组织在当前进程内拒绝并发兑换，兑换前重新查询资格，每次操作最多发送一次兑换 POST。结果为 `unknown` 时不自动重试，管理员必须重新查询券状态后再决定是否兑换；不保存租约、组织封锁或确认结果，不提供 `Idempotency-Key` 结果重放。
