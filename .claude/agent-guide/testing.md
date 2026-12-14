# 测试并行化

调整测试并行度时读取；普通功能修改不要求顺带并行化测试。

`make race` 运行全量 race。`scripts/race-shard.sh` 把 `RACE_SHARD_PACKAGE`（默认 `./internal/app`）的顶层测试按名轮转拆到 `RACE_SHARDS` 个进程，默认取逻辑核数，最多 12 片。各进程独立执行串行测试，再放行 `t.Parallel()` 测试。其余包同时按常规 `go test` 运行，`RACE_P` 控制包并行度。`RACE_PARALLEL` 控制每个测试进程内的并行度，默认取 `RACE_P` 和 4 的较小值。三个参数均可显式覆盖。

- `make race` 默认设置 `GORACE=atexit_sleep_ms=0`，省去每个测试进程及其子进程退出前的等待。已设置非空 `GORACE` 时沿用原值。
- 分片测试二进制保存在 `$(go env GOCACHE)/ccload-race`。每轮仍执行 `go test -race -c`，由 Go 校验构建 ID 并按需重新链接，随后运行全部分片。
- `newInMemoryServer` 从同一份空库快照复制默认配置，各实例的设置对象独立。预写配置或包装存储的测试仍从各自的数据库读取启动配置。
- `setupProxyTestEnv` 和 `setupProxyTestEnvWithSettings` 使用独立空库和生产代理路由，保留 API 认证、日志、计费和额度异步写入，跳过历史统计恢复、管理端和定时维护。内置协议注册表按进程只读复用，修改转换器前给当前实例分配 `newProtocolRegistry()`。
- 网页登录与仪表盘代理用 `setupDashboardProxyTestEnv`，验证完整启动、恢复或定时维护用 `newInMemoryServer` 或 `NewServer`。
- `storage.CreateSQLiteStore(":memory:")` 每个进程只迁移一次空库，每次调用从快照恢复独立副本。默认设置的初始更新时间来自快照。验证迁移或重开数据库时使用临时文件或直接构造旧库。

- 积极 `t.Parallel()`:并行测试必须独立 Store/Server、随机监听端口、局部 mock,不共享可变 fixture;调用 `t.Setenv`/`t.Chdir`,或修改进程环境、工作目录、`http.DefaultTransport`、全局模型目录、包级 session/cache、全局 goroutine 计数的测试必须串行
- 优先并行化含 sleep、deadline、轮询、异步日志等待的高耗时测试;不为凑并行数改纯解析微测试
- `newInMemoryServer*` 在 worker 启动前将实例日志批处理周期设为 20ms，保留真实异步持久化；验证生产批处理周期的测试直接使用 `NewServer` / `NewLogService`，默认仍为 1 秒。不要修改全局周期或在 worker 启动后改写实例周期。
- 并行化前后同命令计时(`/usr/bin/time -p go test -tags sonic -count=1 ./internal/app`),收益属噪声就撤销;新增/调整并行测试后跑 `go test -race -tags sonic -count=1 -shuffle=on ./internal/app`
