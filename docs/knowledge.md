# SQLite 并发安全：背景与踩坑记录

> 第二层（Knowledge）：本次「默认并发安全」改动（`81bbabc` / `871ddf9` / `668b483`）相关的
> 背景知识与踩坑记录。规则见 [../AGENTS.md](../AGENTS.md)，自动化约束见
> [executable-constraints.md](executable-constraints.md)。

## 1. 背景：为什么需要改

- 存储是单文件 SQLite；`sync`（写）与 `api-server`（读）可以是两个进程，也可以一个进程
  `--mode=http,sync`；docker 下两个容器 bind mount 同一个目录 → 同一 db 文件 + 各自连接池。
- 驱动链：`gorm.io/driver/sqlite` → `github.com/mattn/go-sqlite3`（CGO）。gorm 只做 `sql.Open`，
  **不设置任何 PRAGMA**。
- mattn 的默认行为（已核对 v1.14.22 源码）：

| 项 | 默认 | 后果 |
| --- | --- | --- |
| `journal_mode` | 不设置 → SQLite 默认 **DELETE** | 写事务阻塞所有读，反之亦然；两进程场景必然偶发 `database is locked` |
| `busy_timeout` | 5000ms | 只对「获取锁」生效，**不覆盖** DEFERRED 事务升级写锁时的快照冲突 |
| `txlock` | `BEGIN`（DEFERRED） | 先读后写的事务在写入那一步直接 `SQLITE_BUSY`，`busy_timeout` 不生效 |
| `synchronous` | 驱动强制 `NORMAL` | 不是坑，但要知道 SQLite 本身默认是 FULL |
| `wal_autocheckpoint` | 不设置 → 1000 页（≈4MB） | `-wal` 可能很大，checkpoint 偏晚 |

## 2. 最终参数与原因

全部在 [../client/db.go](../client/db.go)：

| 设置 | 值 | 作用 / 坑 |
| --- | --- | --- |
| `_journal_mode` | `WAL` | 一写多读；模式写入 db 文件头，设置一次后对之后打开的连接持续生效 |
| `_synchronous` | `NORMAL` | WAL 下进程崩溃不损坏库，仅断电可能丢最后提交事务 |
| `_busy_timeout` | `5000` | 写锁被另一进程占用时排队等待，而不是立刻失败 |
| `_txlock` | `immediate` | 事务开始即 `BEGIN IMMEDIATE`，绕开 DEFERRED 升级时 `busy_timeout` 不生效的问题；代价是显式事务之间串行化 |
| `wal_autocheckpoint` | `100` 页（≈400KB） | 每条连接通过 `ConnectHook` 设置；取值 10 时 checkpoint/fsync 太频繁，拖慢写入 |
| 连接池 | `MaxOpenConns = MaxIdleConns = 8` | 读并发 + 限制 fd；池里每条连接都可能成为写连接 |
| 缓存 | 默认 private（不用 `cache=shared`） | shared cache 会放大锁粒度、易出 `SQLITE_LOCKED` |

语义：任一时刻只有一个写者，其它写者按 `busy_timeout` 排队；读不受写阻塞。

## 3. 本次踩到 / 确认的坑

1. **mattn 的 DSN 不支持 `wal_autocheckpoint`**。它的 DSN 只认内置几个参数（`_journal_mode`、
   `_busy_timeout`、`_synchronous`、`_txlock` 等），没有通用 `_pragma`。
   做法：注册一个带 `ConnectHook` 的驱动（`sqlite3_nga_grep`，避免和自带的 `sqlite3` 冲突），
   `Open` 改为自己 `sql.Open` 后交给 `sqlite.New(sqlite.Config{DSN, Conn: sqlDB})`。
2. **PRAGMA 是连接级设置**：`synchronous` / `busy_timeout` / `wal_autocheckpoint` 只对执行它的
   那条连接生效。连接池会新建连接，在 `*sql.DB` 上执行一次不算全局生效 —— 所以用 ConnectHook，
   并用测试取两条 `sql.Conn` 分别验证。
3. **autocheckpoint 从 10 调到 100**。10 页时几乎每次提交都触发 checkpoint（含 fsync），
   同一段 2 秒的双进程压测里写事务从默认 1000 页时的 54,609 个降到 8,141 个（约 6.7 倍差距）；
   100 页（≈400KB）是「`-wal` 别太大」和「写入别太慢」的折中。
4. **DSN 合并规则会带来意外**：`BuildDSN` 中调用方在 `--db` 里显式写的同名参数优先，
   所以 `--db="nga.db?_journal_mode=DELETE"` 会关掉 WAL。`handler.InitDefaultDB` 启动时会
   校验并 panic，但 `migrate` 命令只走 `client.NewDB`，没有这层校验。
5. **ozzo-validation 的 int 零值语义**：`validation.Required` 对 int 的 0 视为「空」，
   新增 `WalAutoCheckpoint` 字段时必须同步改 `TestPragmas_Validate` 的用例
   （已有用例构造零值 `Pragmas` 会从通过变成失败）。
6. **`Validate` 只要求 `wal_autocheckpoint > 0`**：如果它悄悄回落成 SQLite 默认的 1000，
   启动校验发现不了，只有「每条连接都等于默认值」的测试能兜住。
7. **Windows 上不关闭连接会导致测试失败**：SQLite 连接占用 db / `-wal` / `-shm`，
   `t.TempDir` 清理时报 `The process cannot access the file`。
   做法：`t.Cleanup` 里 `sqlDB.Close()`。
8. **`handler` 的全局 DB 只能初始化一次**：`InitDefaultDB` 用 `sync.Once`，
   `handler/db_test.go` 结束时已关闭全局连接，后续测试无法重新初始化 ——
   新测试要自己 `client.NewDB(t.TempDir()+...)`。
9. **直接 import mattn 会改变 go.mod**：`github.com/mattn/go-sqlite3` 从 indirect 变为
   direct 依赖，需 `go mod tidy` 后一起提交。
10. **WAL 的运维约束**：db 必须在本地文件系统（NFS/网络盘不行）；`-wal`/`-shm` 不能删；
    备份要用 `sqlite3 .backup`，直接 `cp nga.db` 会丢 `-wal` 里的已提交事务。
11. **双进程验证方式**：测试里用两个 `client.NewDB` 指向同一文件模拟两进程；真实两进程压测
    用临时程序（writer/reader 各一个进程）验证过，不把 fork 进程带进单测。
12. **启动日志是排查入口**：`handler.InitDefaultDB` 会打印实际生效的
    `journal_mode` / `synchronous` / `busy_timeout_ms` / `wal_autocheckpoint`，
    配置漂移（例如 DSN 覆盖）第一时间能看出来。

## 4. 相关文件

- 连接与参数：[../client/db.go](../client/db.go)（`DSNParams`、`BuildDSN`、`registerDriver`、`Pragmas`）
- 启动校验 / 日志：[../handler/db.go](../handler/db.go)（`InitDefaultDB`、`logDBPragmas`）
- 自动化验证：[../client/db_test.go](../client/db_test.go)、[../handler/db_test.go](../handler/db_test.go)
- 运维脚本：[../scripts/nga_backup_create.sh](../scripts/nga_backup_create.sh)
