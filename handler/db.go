package handler

import (
	"fmt"
	"log/slog"
	"sync"

	"github.com/yikakia/nga_grep/client"
	"github.com/yikakia/nga_grep/internal/env"
	"github.com/yikakia/nga_grep/model/gen"
	"gorm.io/gorm"
	"gorm.io/plugin/opentelemetry/tracing"
)

var (
	defaultDBOnce sync.Once
	defaultDBPath string
)

// InitDefaultDB 初始化 gorm/gen 的默认 DB。
//
// 由于 HTTP 与 sync 可能并发启动，为避免对 [`gen.SetDefault()`](model/gen/gen.go:24) 的并发写造成数据竞争，
// 这里使用 sync.Once 确保只初始化一次。
//
// 连接本身由 [`client.NewDB`](client/db.go) 统一配置并发安全参数（WAL / busy_timeout / BEGIN IMMEDIATE /
// wal_autocheckpoint=100），因此 sync 与 server 两个进程可以同时打开同一个 db 文件：
// 读不阻塞写，写与写之间自动排队。
//
// 注意：若在同一进程中传入不同的 dbPath，将直接 panic。
func InitDefaultDB(dbPath string) {
	defaultDBOnce.Do(func() {
		defaultDBPath = dbPath
		db := client.NewDB(dbPath)

		var traceOpts []tracing.Option
		// 开发环境才显示查询参数
		if env.IsProduction() {
			slog.Info("disable query variables for non-dev env")
			traceOpts = append(traceOpts, tracing.WithoutQueryVariables())
		}
		err := db.Use(tracing.NewPlugin(traceOpts...))
		if err != nil {
			panic(err)
		}

		gen.SetDefault(db)

		logDBPragmas(db, dbPath)
	})

	if defaultDBPath != dbPath {
		panic(fmt.Errorf("default db path mismatch: first=%q now=%q", defaultDBPath, dbPath))
	}
}

// logDBPragmas 校验并打印实际生效的并发相关 PRAGMA。
//
// 参数是在 client.NewDB 里自动追加的，但调用方仍可通过 DSN 显式覆盖，
// 所以启动时做一次断言：一旦 journal_mode 不是 WAL，多进程读写会退化成互相阻塞，
// 这种配置错误越早暴露越好。
func logDBPragmas(db *gorm.DB, dbPath string) {
	pragmas, err := client.QueryPragmas(db)
	if err != nil {
		panic(fmt.Errorf("query sqlite pragmas failed: db=%q: %w", dbPath, err))
	}
	if err := pragmas.Validate(); err != nil {
		panic(fmt.Errorf("sqlite connection is not concurrency safe: db=%q: %w", dbPath, err))
	}

	slog.Info("sqlite ready",
		slog.String("db", dbPath),
		slog.String("journal_mode", pragmas.JournalMode),
		slog.Int("synchronous", pragmas.Synchronous),
		slog.Int("busy_timeout_ms", pragmas.BusyTimeout),
		slog.Int("wal_autocheckpoint", pragmas.WalAutoCheckpoint),
	)
}
