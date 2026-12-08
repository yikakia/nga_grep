package client

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	validation "github.com/go-ozzo/ozzo-validation/v4"
	"github.com/mattn/go-sqlite3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// SQLite 并发说明
//
// 这里用的是 gorm.io/driver/sqlite，底层是 github.com/mattn/go-sqlite3（CGO）。
// 该驱动只做 sql.Open，不会替我们设置任何 PRAGMA，它的默认行为是：
//
//	_journal_mode  不设置，沿用 SQLite 默认的 DELETE 模式 —— 读与写互相阻塞
//	_synchronous   固定执行 PRAGMA synchronous = NORMAL（驱动的默认值，SQLite 本身默认是 FULL）
//	_busy_timeout  5000ms
//	_txlock        BEGIN（即 DEFERRED）
//
// 而本项目有两个进程（sync 负责写、server 负责读）同时打开同一个 db 文件，
// 连接池里也会有多条连接，所以默认行为不足以支撑并发：
//
//   - DELETE 日志模式下，任意一个写事务都会阻塞所有读，反之亦然；
//   - DEFERRED 事务在真正写入时才去拿写锁，拿到之前读快照已经过期，此时会直接
//     返回 SQLITE_BUSY，busy_timeout 不生效，表现为偶发的 "database is locked"。
//
// 因此在建立连接时统一补充下面的并发安全参数（见 DSNParams）。
// 这里也不使用 cache=shared：共享缓存会把锁粒度放大到表级、更容易出现 SQLITE_LOCKED，
// 多进程场景下不需要它，保持默认的 private 缓存即可。
//
// 另外，mattn 的 DSN 不支持 wal_autocheckpoint（SQLite 默认 1000 页），
// 这里通过给驱动挂 ConnectHook，把每条新连接的 PRAGMA wal_autocheckpoint
// 设为 defaultWalAutoCheckpoint（默认 100 页，约 400KB），让 -wal 文件保持较小、
// checkpoint 更及时，同时避免 checkpoint 过于频繁拖慢写入。
//
// 注意：WAL 依赖 -wal / -shm 两个伴生文件以及进程间共享内存，
// db 文件必须放在本机文件系统上（不能是网络盘）。
const (
	// busyTimeout 写锁被其它连接（可能来自另一个进程）占用时最多等待多久。
	// 本项目的事务都很短，5s 足够覆盖调度抖动；超时才返回 SQLITE_BUSY 由上层感知。
	busyTimeout = 5 * time.Second

	// maxOpenConns 是单进程的连接池上限，避免连接数随请求量无上限增长。
	// WAL 下读连接之间互不阻塞，写与写由 SQLite 自己串行化，
	// 所以不需要像 DELETE 模式那样把连接数限制为 1。
	maxOpenConns = 8

	// maxIdleConns 与上限保持一致：每条连接建立时都会执行一遍 PRAGMA，
	// 保活可以减少反复建连的开销。
	maxIdleConns = maxOpenConns

	// defaultWalAutoCheckpoint 是每条连接上 PRAGMA wal_autocheckpoint 的值，单位是 WAL 页。
	// SQLite 默认 1000 页（4KB 页约 4MB），这里改成 100 页（约 400KB）：
	// -wal 文件会一直保持很小，读进程不用读很长的 WAL，checkpoint 也更及时；
	// 代价是 checkpoint（含 fsync）更频繁，写入吞吐会略微下降。
	defaultWalAutoCheckpoint = 100
)

// sqliteDriverName 是注册给 database/sql 的驱动名，避免与 mattn 自带的 "sqlite3" 冲突。
const sqliteDriverName = "sqlite3_nga_grep"

var registerDriverOnce sync.Once

// registerDriver 注册一个挂了 ConnectHook 的 mattn 驱动。
//
// mattn 的 DSN 只认识它内置的几个 PRAGMA 参数（_journal_mode、_busy_timeout 等），
// wal_autocheckpoint 不在其中；而 PRAGMA 是连接级的设置，必须在每条新连接建立时执行，
// 所以这里用 ConnectHook，而不是在拿到 *sql.DB 之后执行一次。
func registerDriver() {
	registerDriverOnce.Do(func() {
		sql.Register(sqliteDriverName, &sqlite3.SQLiteDriver{
			ConnectHook: func(conn *sqlite3.SQLiteConn) error {
				_, err := conn.ExecContext(
					context.Background(),
					fmt.Sprintf("PRAGMA wal_autocheckpoint = %d;", defaultWalAutoCheckpoint),
					nil,
				)
				return err
			},
		})
	})
}

// DSNParams 返回 SQLite 在「多进程 + 连接池」下并发安全所需的 DSN 参数。
func DSNParams() map[string]string {
	return map[string]string{
		// WAL 模式下读不阻塞写、写不阻塞读，只有写与写互斥，
		// 多个进程共享同一个 db 文件时实际上只能用这个模式。
		// 该模式会写入 db 文件头部，设置一次后对之后打开的连接持续生效。
		"_journal_mode": "WAL",
		// WAL 下 NORMAL 已能保证进程崩溃时数据库不损坏，
		// 只有断电等极端情况可能丢失最近已提交的事务。
		"_synchronous": "NORMAL",
		// 拿不到锁时先等待 busyTimeout 再报错，而不是立刻失败。
		"_busy_timeout": strconv.FormatInt(busyTimeout.Milliseconds(), 10),
		// 事务开始时就取写锁（BEGIN IMMEDIATE）。
		// 若保持默认的 DEFERRED，读写混合的事务在提交前才取写锁，
		// 冲突时 busy_timeout 不生效，会直接返回 SQLITE_BUSY。
		// 代价是显式事务之间会串行化（只影响 Begin/Transaction，不影响单条 autocommit SQL）；
		// 本项目只有 sync 的短写事务，可以接受。
		"_txlock": "immediate",
	}
}

// BuildDSN 把 params 合并进 dsn，dsn 中已存在的同名参数优先（调用方可显式覆盖默认值）。
//
// dsn 可以是纯路径（./nga.db）、file: URI，或已经带参数的 DSN。
func BuildDSN(dsn string, params map[string]string) string {
	base, query, _ := strings.Cut(dsn, "?")

	pairs := make([]string, 0, len(params))
	exists := make(map[string]struct{}, len(params))
	for _, pair := range strings.Split(query, "&") {
		if pair == "" {
			continue
		}
		pairs = append(pairs, pair)
		key, _, _ := strings.Cut(pair, "=")
		exists[key] = struct{}{}
	}

	for _, key := range slices.Sorted(maps.Keys(params)) {
		if _, ok := exists[key]; ok {
			continue
		}
		pairs = append(pairs, key+"="+url.QueryEscape(params[key]))
	}

	if len(pairs) == 0 {
		return base
	}
	return base + "?" + strings.Join(pairs, "&")
}

// NewDB 打开一个并发安全的 SQLite 连接，失败时 panic（与项目内其它初始化保持一致）。
func NewDB(dsn string) *gorm.DB {
	db, err := Open(dsn)
	if err != nil {
		panic(err)
	}
	return db
}

// Open 同 NewDB，但把错误返回给调用方。
func Open(dsn string) (*gorm.DB, error) {
	dsn = BuildDSN(dsn, DSNParams())
	registerDriver()

	// 自己建立 *sql.DB 再交给 gorm，这样每条连接都会走上面注册的驱动（带 ConnectHook）。
	sqlDB, err := sql.Open(sqliteDriverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite failed: dsn=%q: %w", dsn, err)
	}

	db, err := gorm.Open(sqlite.New(sqlite.Config{DSN: dsn, Conn: sqlDB}), &gorm.Config{})
	if err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("open sqlite failed: dsn=%q: %w", dsn, err)
	}

	if err := configurePool(db); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("configure sqlite pool failed: dsn=%q: %w", dsn, err)
	}
	return db, nil
}

// configurePool 设置连接池上限。连接生命周期的默认值（不过期）保持不变：
// WAL 下保持长连接可以避免反复执行建连时的 PRAGMA。
func configurePool(db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	sqlDB.SetMaxOpenConns(maxOpenConns)
	sqlDB.SetMaxIdleConns(maxIdleConns)
	return nil
}

// Pragmas 记录连接上实际生效的并发相关设置。
type Pragmas struct {
	// JournalMode WAL 时为 "wal"。
	JournalMode string `json:"journalMode"`
	// Synchronous 0 OFF / 1 NORMAL / 2 FULL / 3 EXTRA。
	Synchronous int `json:"synchronous"`
	// BusyTimeout 单位毫秒。
	BusyTimeout int `json:"busyTimeout"`
	// WalAutoCheckpoint 每积累多少页 WAL 触发一次 checkpoint。
	WalAutoCheckpoint int `json:"walAutoCheckpoint"`
}

//func (p Pragmas) validate() error {
//	if !strings.EqualFold(p.JournalMode, "wal") {
//		return fmt.Errorf("journal_mode=%q, want WAL", p.JournalMode)
//	}
//	if p.BusyTimeout <= 0 {
//		return fmt.Errorf("busy_timeout=%d, want > 0", p.BusyTimeout)
//	}
//	return nil
//}

// Validate 校验连接是否具备并发读写的能力。
func (p Pragmas) Validate() error {
	return validation.ValidateStruct(&p,
		validation.Field(&p.JournalMode, validation.Required, validation.NewStringRule(func(s string) bool {
			return strings.EqualFold(p.JournalMode, "wal")
		}, "journal_mode want wal")),
		validation.Field(&p.BusyTimeout, validation.Required, validation.Min(0)),
		validation.Field(&p.WalAutoCheckpoint, validation.Required, validation.Min(1)),
	)
}

// QueryPragmas 读取连接上实际生效的 PRAGMA，用于启动日志与测试断言。
func QueryPragmas(db *gorm.DB) (Pragmas, error) {
	sqlDB, err := db.DB()
	if err != nil {
		return Pragmas{}, err
	}

	var p Pragmas
	if err := sqlDB.QueryRowContext(context.Background(), "PRAGMA journal_mode").Scan(&p.JournalMode); err != nil {
		return Pragmas{}, fmt.Errorf("query journal_mode: %w", err)
	}
	if err := sqlDB.QueryRowContext(context.Background(), "PRAGMA synchronous").Scan(&p.Synchronous); err != nil {
		return Pragmas{}, fmt.Errorf("query synchronous: %w", err)
	}
	if err := sqlDB.QueryRowContext(context.Background(), "PRAGMA busy_timeout").Scan(&p.BusyTimeout); err != nil {
		return Pragmas{}, fmt.Errorf("query busy_timeout: %w", err)
	}
	if err := sqlDB.QueryRowContext(context.Background(), "PRAGMA wal_autocheckpoint").Scan(&p.WalAutoCheckpoint); err != nil {
		return Pragmas{}, fmt.Errorf("query wal_autocheckpoint: %w", err)
	}
	return p, nil
}
