# SQLite 并发相关约束（可执行）

> 第三层（Executable Constraints）：本次「默认并发安全」改动中，真正由测试守住的约束。
> 第一层规则见 [../AGENTS.md](../AGENTS.md)，背景与踩坑见 [knowledge.md](knowledge.md)。

## 1. 自检命令

```sh
go build ./...
go vet ./...
go test -count=1 ./...
go test -count=1 -race ./client/... ./handler/...
```

前置条件：CGO 必须开启，本机有 C 编译器（Windows 用 mingw / WSL，Linux 装 gcc），
否则 `mattn/go-sqlite3` 直接编译失败；`-race` 同样需要 CGO。

## 2. 约束总表

| ID | 约束 | 守护方式 | 位置 |
| --- | --- | --- | --- |
| C1 | `--db` 传入的 DSN 参数优先于默认值，默认参数齐全且顺序稳定 | `TestBuildDSN` | [../client/db_test.go](../client/db_test.go) |
| C2 | 新连接生效：`journal_mode=wal`、`synchronous=1`、`busy_timeout=5000`、`wal_autocheckpoint=默认值`、池上限 8 | `TestNewDBAppliesConcurrencyPragmas` | 同上 |
| C3 | `wal_autocheckpoint` 对池里**每条**新连接生效（ConnectHook 生效） | `TestWalAutoCheckpointOnEveryConnection` | 同上 |
| C4 | 两个连接池指向同一 db 文件并发读写不出现 `database is locked` | `TestConcurrentReadWriteAcrossTwoPools` | 同上 |
| C5 | `Pragmas.Validate` 规则：必须 wal；busy_timeout / autocheckpoint 不能为 0 或负数 | `TestPragmas_Validate` | 同上 |
| C6 | `InitDefaultDB` 可重复调用、启动校验不误判、PRAGMA 查询成功 | `TestInitDefaultDB` | [../handler/db_test.go](../handler/db_test.go) |

## 3. 测试明细

### C1 `TestBuildDSN`

5 种输入：纯路径、Windows 路径、`file:` URI 带已有参数、调用方覆盖
（`?` 后显式写 `_journal_mode=DELETE`）、末尾多余 `?`；断言最终 DSN 字符串。
破坏方式：改 `DSNParams()` 的键/值或合并顺序。字符串级断言，改默认参数要同步改期望值。

### C2 `TestNewDBAppliesConcurrencyPragmas`

临时库上 `QueryPragmas` 断言：`wal`、`synchronous==1`、`busy_timeout==5000`、
`wal_autocheckpoint==defaultWalAutoCheckpoint`、`Validate()==nil`、
`Stats().MaxOpenConnections==maxOpenConns`。
局限：只验证一条连接（每条连接由 C3 覆盖）。

### C3 `TestWalAutoCheckpointOnEveryConnection`

取池里**两条独立 `sql.Conn`**，各自查询 `PRAGMA wal_autocheckpoint` 并断言等于默认值。
破坏方式：把 ConnectHook 改成在 `*sql.DB` 上执行一次（第二条连接会回落成 1000）。
为什么必须有：`Validate` 只要求 `> 0`，回落成 SQLite 默认 1000 时启动校验发现不了。

### C4 `TestConcurrentReadWriteAcrossTwoPools`

两个 `client.NewDB` 指向同一文件（模拟 sync + api），1 个 goroutine 写 100 个事务、
3 个 goroutine 各读 100 次，断言无错误且最终行数 100。
破坏方式：`journal_mode` 改回 DELETE、去掉 `_txlock=immediate`、`busy_timeout` 设为 0。
局限：同进程两个连接池，不是真正的两个 OS 进程（真实双进程是本地手工压测验证的）。

### C5 `TestPragmas_Validate`

表驱动 7 个用例：`wal` 通过、`WALL` 失败、`WAL` 通过（大小写不敏感）、
`busy_timeout` 0 / -1 失败、`wal_autocheckpoint` 0 / -1 失败。
破坏方式：放宽 `Validate` 规则（如去掉 `Min(1)`）。
注意：ozzo-validation 里 `Required` 把 int 的 0 视为空，新增字段时要同步补/改用例。

### C6 `TestInitDefaultDB`

临时库上调用 `InitDefaultDB` 两次，要求都不 panic；结束时通过
`gen.Q.ThreadCount.UnderlyingDB().DB()` 关闭全局连接。
破坏方式：让 `logDBPragmas` 的校验误判（如把比较改成大小写敏感）。
注意：该测试关闭全局 DB 后 `sync.Once` 不会重开，同一包不要再加依赖它的测试。

## 4. CI 现状与缺口

- [../.github/workflows/release.yml](../.github/workflows/release.yml) 只做 linux/windows 构建
  和 Docker 镜像推送，**不跑 `go test`、`go vet`、lint**，所以 C1–C6 失败不会阻断发布，
  必须本地执行。
- 本次改动**未被自动化覆盖**的部分：
  - 真实双进程（两个 OS 进程共享 db 文件）；
  - `autocheckpoint` 回落时启动校验无感知（只有 C3 测试兜住）；
  - `migrate` 命令不做 PRAGMA 校验；
  - `--db` 显式覆盖默认参数导致 WAL 关闭的路径（只有启动 panic，无单测）；
  - Windows 上的测试（CI 无 windows runner，本地靠关闭连接规避）。

## 5. 以后新增连接级 PRAGMA 的检查清单

1. `client/db.go`：常量 / `DSNParams()` / `ConnectHook`；
2. `client/db.go`：`Pragmas` 字段 + `QueryPragmas` 查询 + `Validate` 规则；
3. `client/db_test.go`：C2 加断言；连接级参数扩展 C3 的 `sql.Conn` 循环；
   DSN 参数更新 C1 期望字符串；
4. `handler/db.go`：`logDBPragmas` 的启动日志字段。

## 6. 运行注意

- 用 `-count=1` 避免命中测试缓存（改了常量/DSN 之后尤其重要）。
- DB 测试用 `t.TempDir()` + `t.Cleanup` 关闭 `*sql.DB`（Windows 必须，否则删不掉 db/-wal/-shm）。
- 不要在 `t.Parallel()` 里共用同一个 db 路径（SQLite 会互相阻塞，结果不稳定）。
- `handler` 包测试自带独立 `client.NewDB`，不要依赖已被 C6 关闭的全局连接。
