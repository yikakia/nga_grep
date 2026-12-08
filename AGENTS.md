# AGENTS.md

本文件是仓库的**第一层：Instruction（Agent 必须遵循的规则）**。

- 背景知识、技术选型、模块特性、历史决策 → [docs/knowledge.md](docs/knowledge.md)
- 已被测试 / CI 固化的约束 → [docs/executable-constraints.md](docs/executable-constraints.md)

项目：NGA 论坛（bbs.nga.cn）版面帖子数据抓取 + 时间序列展示。Go 1.26 + CGO，单机 SQLite，
`sync`（抓取写库）与 `api-server`（只读 HTTP）两个进程共享同一个 db 文件，也可由一个进程
`--mode=http,sync` 同时承担两种角色。

## 0. 动手之前

- 先读对应模块：`client/`（数据库连接）→ `handler/`（进程编排、DB 初始化）→ `model/gen/`（生成代码）
  → `pkg/data/`（查询与指标）→ `handler/http/`（HTTP）。
- 提交前至少执行：

  ```sh
  go build ./...
  go vet ./...
  go test ./...
  ```

  涉及数据库 / 并发的改动再加 `go test -count=1 -race ./client/... ./handler/...`。
- 改了 DB / 并发配置时，同步更新 `docs/` 对应章节（见 §5）；API 契约、限流规则的改动
  以 §3 的约束为准，必要时在 PR 描述里说明。

## 1. 数据库（最高优先级，违反会破坏线上双进程）

MUST：

1. SQLite 连接只能通过 `client.NewDB` / `client.Open` 创建；进程内统一由 `handler.InitDefaultDB`
   完成初始化并设置 `gen.Q`。
2. 并发参数（`DSNParams`）、连接池大小、`defaultWalAutoCheckpoint` 的修改必须同时更新
   `Pragmas`、`QueryPragmas`、`Validate` 和 `client/db_test.go`，并保证启动校验通过。
3. 同一进程内所有调用方必须使用同一个 db path —— `InitDefaultDB` 遇到不一致会 panic。
   `--mode=http,sync` 共享同一个连接池。
4. 事务内必须使用回调参数 `tx`（`gen.Q.Transaction(func(tx *gen.Query) error)`）。
   不要在事务里再用全局 `gen.Q` 发写请求：会另取一条连接，而写锁已被外层事务持有，
   只能排队到 `busy_timeout` 超时后报 `SQLITE_BUSY`。
5. 写操作只允许出现在 sync 侧；`handler/http` 只读（限流计数在内存 / Redis，不落库）。
6. 备份 / 导出数据库必须使用 `sqlite3 .backup`（或停机后复制整个目录），禁止直接 `cp nga.db`。

NEVER：

- 在业务代码里直接 `gorm.Open(sqlite.Open(...))`、`sql.Open("sqlite3", ...)`，或换用第二个
  SQLite 驱动（`glebarez/sqlite`、`modernc` 等）。
- 使用 `cache=shared`；把 db 文件放到 NFS / 网络盘 / 只读挂载。
- 删除运行中数据库的 `-wal` / `-shm` 文件，或手动执行 `PRAGMA wal_checkpoint(...)`。
- 假设 `dbresolver` 生效：生成代码里的 `ReadDB()` / `WriteDB()` 当前没有注册 resolver，是 no-op。

## 2. 生成代码

- `model/gen/**`（含 `gen.go`）全部由 `gorm.io/gen` 生成，**禁止手改**。
- 修改表结构：改 `model/thread.go` → 执行 `go generate ./cmd/gen`（等价于 `cd cmd/gen && go run .`）
  → 提交生成结果，并确认 `migrate` 兼容性（见 §3）。
- `model/query.go` 是 gen 的 Query 接口定义，改方法签名后同样要重新生成。

## 3. 数据与迁移

- 只有 `AutoMigrate`（`app/cmd/migerate.go`），没有版本化迁移。只做**增量**变更：
  新增可空列 / 带默认值列；不要删列、不要改列类型或主键语义。
- 发布顺序：先 `nga_grep migrate --db=...`，再上新的二进制；旧代码必须能读新库。
- `ThreadCount.DateTime` 是 Unix 秒，也是业务主键（按 duration 左闭右开分桶），
  禁止改成毫秒或本地时间。
- `/api/timeseries` 返回的 `timestamp` 是**毫秒**，字段名与单位是前端契约，禁止改动。

## 4. 代码规范

- 注释用中文；错误信息用英文、小写、可用 `fmt.Errorf("...: %w", err)` 包装。
  （`pkg/data` 的历史代码用 `github.com/pkg/errors`，新代码不要再用。）
- 日志统一 `log/slog`：带请求上下文用 `slog.InfoContext` / `slog.WarnContext`；
  禁止 `log.Printf`、`fmt.Println`（CLI 输出除外）。
- 参数 / 配置校验统一用 `github.com/go-ozzo/ozzo-validation/v4`（参考 `client.Pragmas.Validate`），
  不要新增手写 if 校验链。
- 测试用 `testify`：`require` 断言前置条件（失败即止），`assert` 断言结果。
- 保持 `gofmt` 干净；不要顺手格式化无关文件（`handler/http/engine.go`、`handler/http/ratelimit.go`
  存在历史 gofmt 差异，别混进业务改动）。
- 新增第三方依赖前先确认对 CGO 交叉编译的影响；能复用现有库就不加；`go mod tidy` 后提交
  `go.mod` / `go.sum`。

## 5. 文档同步

- 改 DB / 并发配置 → 更新 `docs/knowledge.md` 的「最终参数与原因」「本次踩到 / 确认的坑」，
  并在 `docs/executable-constraints.md` 的「约束总表」里更新对应测试。
- 新增 / 修改 API → 先确认 §3 的契约约束（字段名、时间戳单位），并同步前端 `fe` 仓库。
- 新增可自动校验的约束 → 在 `docs/executable-constraints.md` 的「约束总表」里加一行
  （约束 / 守护方式 / 测试位置），必要时在 §3 补测试明细。

## 6. 测试与 Windows 注意事项

- 涉及 `*sql.DB` 的测试必须 `t.Cleanup` 关闭连接，否则 Windows 上 `t.TempDir` 删不掉
  `-wal` / `-shm` 会让测试失败。
- 不要新增依赖 `handler.InitDefaultDB` 的测试：它由 `sync.Once` 初始化，
  `handler/db_test.go` 结束时已关闭全局 DB，后续测试无法重新初始化。
- 需要模拟「两个进程」时，用两个 `client.NewDB` 指向同一文件
  （参考 `TestConcurrentReadWriteAcrossTwoPools`），不要真的 fork 子进程。

## 7. 不要碰的东西

- `fe/` 是 git submodule，前端改动在它自己的仓库；除非明确要求，不要提交 submodule 指针变更。
- `.env`、`data/`、`docker-compose.yml` 被 `.gitignore` 忽略；部署配置改动提交 `*.sample` 文件。
- `scripts/` 是运维脚本（sqlite 备份 + 上传 S3），改动时保持幂等，不要把真实路径写死进仓库。
- `cmd/gen` 是生成器，改它等于改生成结果：需要同时提交重新生成后的 `model/gen/**`。

## 8. 安全与观测

- `DEPLOYMENT` 未设置即视为 production：gorm tracing 不记录查询参数
  （`tracing.WithoutQueryVariables`），不要改成总是记录。
- 不要打印敏感 header / 查询参数；`handler/http/engine.go` 打印全部 header 的行为只在 Debug 级别。
- CORS 当前是**子串匹配**（`strings.Contains`）。新增允许来源时不要放宽成 `*`，
  也不要把 `localhost` 这类短串当成精确域名。
- 新增对外接口时沿用现有中间件链（CORS、otelgin、access log、recovery、trace_id 响应头），
  并注意 `GET /api/timeseries` 之外目前没有 health / metrics 端点。
