# Qoder

- `qoder_oauth` 使用显式 `region=cn|global`，支持 PKCE、PAT、canonical JSON；账号按地区与用户区分。网页保留 device-token 单对；PAT 的 job refresh 被401/403拒绝后可重新兑换并核对身份，发布复用共享刷新/CAS。canonical到期时间仍存Unix秒，上游期限兼容见 [来源及分支表](../../../internal/qoderauth/UPSTREAM.md)。
- 参照 Magpie 插件 `52e31c4a1fdb857d673c6e92c90ef4a6c1294c68`。国内门户 `qoder.cn`、国际 `qoder.com`，带官方client_id；国内推理/目录在gateway.qoder.com.cn，国际统一api3.qoder.sh。App身份、COSY1.1.69、ClientType10；推理不伪造机器风控token，也不运行/安装UMID。
- 目录App优先、Chat补充，同key取App；过滤禁用与auto/default，保留旧显示名归一的公开ID，同名后续条目用原生key。缓存绑定渠道/地区/用户/访问令牌，一小时失效；缺项重取，异常免费视图最多每五分钟尝试一次刷新。
- 目录明确禁用请求模型且查询确认积分耗尽时返回 429，仅冷却该账号的实际请求模型。没有有效恢复提示时从首次起每次冷却 30 分钟；所有已配置的启用模型均冷却时才升级渠道冷却。普通限流和其他额度错误沿用通用策略。
- 渠道BodyRules及system/developer零宽处理之后，前置Qoder默认身份并合并原system/developer；用户/工具内容不做敏感词改写。COSY 对编码后的原始正文签名；推理上传在签名后使用 HTTP zstd 压缩，Cosy-Bodyhash 和 Cosy-Bodylength 仍对应解压后的字节。正常代理与管理测试共用此入口。
- 请求支持稳定会话、用户轮任务复用、business.model_key和原生缓存标记；任务缓存账号隔离、512项/空闲2小时。按目录选思考档/输出上限，短预算默认关闭或最低思考档；上下文粗估包括输出预算。工具历史ID、图片、推理别名及schema按来源分支表处理。
- 原生SSE归一后进入已有转换器；工具文本仅匹配已声明工具，保留代码示例；处理迟到名称和同index不同ID，纯无名调用报502。保留多choices、严格帧校验和无终态EOF报错；输出后不重放。非流式复用Chat聚合器。
- 排队仍按 503 交统一路由。HTTP 200 JSON 与 SSE 中的业务错误均参与分类。403 仅在有令牌过期信号时触发凭证刷新，明确额度不足归一为 429，普通权限拒绝保留 403。明确请求错误归一 400，供应商内部错误归一 502；明确输出上限拒绝仅同渠道降额修复一次。
- 额度从 `/api/v2/quota/usage` 获取原生 credits，保存 oauth_usage 安全快照，不进入 token 成本账本。手动和自动签到只领取当期每日通用积分，结果不确定时回查同一活动。按 UTC+8 10:00 开窗，国际版开窗前不领，已知国际 Free 不展示或执行签到，升级后刷新额度恢复。国内和国际版均随[每日定时检测](../runtime-storage.md#渠道管理与定时检测)执行，活动迟发可手动领取。
- 国际签到依赖官方UMID，并先从Sash取UID；桌面/CLI组件环境参数均为3。发现官方安装与CLI缓存，支持其目录环境变量。Linux/macOS amd64/arm64缺组件时下载官方npm包、校验SHA-512并原子安装到data/qoder-umid/runtime-info；Windows只复用官方安装组件。保留后台安装、进度轮询、取消及生命周期契约，容器需glibc/libstdc++/libgcc。

- CodeBuddy 与 Qoder 按渠道类型选择上传编码，普通代理和管理端共用。上游在首个模型帧前拒绝编码时，用未压缩请求重发一次。Qoder 保留消息、模型、会话和任务，为重发生成新的请求 ID 与 COSY 签名，避免上游拒绝重复请求。若第二次发送没有可用 RPM，返回原拒绝，并在下次获准发送时验证明文。明文响应正常结束后，按渠道 ID、实际源站和提供商记入进程内标记，后续直接发送明文，重启后重新尝试压缩。Qoder 流内 403（`Forbidden`/`signature invalid`）也可能来自账号风控或签名本身：压缩请求因此被拒、明文重发仍得到同类 403 时，该目标暂停压缩回退 10 分钟，期间只发压缩请求、不探测也不重发，避免每个请求翻倍；明确的编码错误（415、解压失败）不触发暂停。
