package client

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestBuildDSN(t *testing.T) {
	params := DSNParams()

	cases := []struct {
		name string
		dsn  string
		want string
	}{
		{
			name: "plain path",
			dsn:  "nga.db",
			want: "nga.db?_busy_timeout=5000&_journal_mode=WAL&_synchronous=NORMAL&_txlock=immediate",
		},
		{
			name: "windows path",
			dsn:  `D:\data\nga.db`,
			want: `D:\data\nga.db?_busy_timeout=5000&_journal_mode=WAL&_synchronous=NORMAL&_txlock=immediate`,
		},
		{
			name: "file uri with existing params",
			dsn:  "file:nga.db?cache=private&mode=rwc",
			want: "file:nga.db?cache=private&mode=rwc&_busy_timeout=5000&_journal_mode=WAL&_synchronous=NORMAL&_txlock=immediate",
		},
		{
			name: "caller override wins",
			dsn:  "nga.db?_journal_mode=DELETE",
			want: "nga.db?_journal_mode=DELETE&_busy_timeout=5000&_synchronous=NORMAL&_txlock=immediate",
		},
		{
			name: "trailing question mark",
			dsn:  "nga.db?",
			want: "nga.db?_busy_timeout=5000&_journal_mode=WAL&_synchronous=NORMAL&_txlock=immediate",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, BuildDSN(c.dsn, params))
		})
	}
}

func TestNewDBAppliesConcurrencyPragmas(t *testing.T) {
	db := NewDB(filepath.Join(t.TempDir(), "nga.db"))
	t.Cleanup(func() { closeDB(t, db) })

	pragmas, err := QueryPragmas(db)
	require.NoError(t, err)

	assert.Equal(t, "wal", pragmas.JournalMode)
	assert.EqualValues(t, 1, pragmas.Synchronous) // NORMAL
	assert.EqualValues(t, busyTimeout.Milliseconds(), pragmas.BusyTimeout)
	assert.Equal(t, defaultWalAutoCheckpoint, pragmas.WalAutoCheckpoint)
	require.NoError(t, pragmas.Validate())

	sqlDB, err := db.DB()
	require.NoError(t, err)
	assert.Equal(t, maxOpenConns, sqlDB.Stats().MaxOpenConnections)
}

// TestWalAutoCheckpointOnEveryConnection 验证 ConnectHook 对连接池里每条新连接都生效，
// 而不是只在第一条连接上执行一次。
func TestWalAutoCheckpointOnEveryConnection(t *testing.T) {
	db := NewDB(filepath.Join(t.TempDir(), "nga.db"))
	t.Cleanup(func() { closeDB(t, db) })

	sqlDB, err := db.DB()
	require.NoError(t, err)

	ctx := context.Background()
	for i := range 2 {
		// sql.Conn 是池里一条独立的物理连接。
		conn, err := sqlDB.Conn(ctx)
		require.NoError(t, err)

		var autocheckpoint int
		require.NoError(t, conn.QueryRowContext(ctx, "PRAGMA wal_autocheckpoint").Scan(&autocheckpoint))
		assert.Equalf(t, defaultWalAutoCheckpoint, autocheckpoint, "connection #%d", i)

		require.NoError(t, conn.Close())
	}
}

// TestConcurrentReadWriteAcrossTwoPools 用两个 *gorm.DB 指向同一个文件，
// 模拟 sync 与 server 两个进程：一边持续写事务、一边持续读，
// 断言不会出现 "database is locked"。
func TestConcurrentReadWriteAcrossTwoPools(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nga.db")

	writer := NewDB(path)
	reader := NewDB(path)
	t.Cleanup(func() {
		closeDB(t, writer)
		closeDB(t, reader)
	})

	require.NoError(t, writer.Exec(
		"CREATE TABLE IF NOT EXISTS counter (id INTEGER PRIMARY KEY, n INTEGER NOT NULL)",
	).Error)

	const iterations = 100
	const readers = 3

	errCh := make(chan error, readers+1)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range iterations {
			err := writer.Transaction(func(tx *gorm.DB) error {
				return tx.Exec("INSERT INTO counter (n) VALUES (?)", i).Error
			})
			if err != nil {
				errCh <- fmt.Errorf("write #%d failed: %w", i, err)
				return
			}
		}
	}()

	for r := range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range iterations {
				var count int
				err := reader.Raw("SELECT count(*) FROM counter").Scan(&count).Error
				if err != nil {
					errCh <- fmt.Errorf("reader #%d query %d failed: %w", r, i, err)
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	var count int
	require.NoError(t, writer.Raw("SELECT count(*) FROM counter").Scan(&count).Error)
	assert.Equal(t, iterations, count)
}

// closeDB 释放连接，Windows 上不关闭会占用 db 文件导致 t.TempDir 清理失败。
func closeDB(t *testing.T, db *gorm.DB) {
	t.Helper()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())
}

func TestPragmas_Validate(t *testing.T) {
	type fields struct {
		JournalMode       string
		Synchronous       int
		BusyTimeout       int
		WalAutoCheckpoint int
	}
	tests := []struct {
		name    string
		fields  fields
		wantErr assert.ErrorAssertionFunc
	}{
		{
			name: "std paramas",
			fields: fields{
				JournalMode:       "wal",
				BusyTimeout:       5000,
				WalAutoCheckpoint: 10,
			},
			wantErr: assert.NoError,
		},
		{
			name: "journal_mode=WALL",
			fields: fields{
				JournalMode:       "WALL",
				BusyTimeout:       5000,
				WalAutoCheckpoint: 10,
			},
			wantErr: assert.Error,
		},
		{
			name: "journal_mode=WAL",
			fields: fields{
				JournalMode:       "WAL",
				BusyTimeout:       5000,
				WalAutoCheckpoint: 10,
			},
			wantErr: assert.NoError,
		},
		{
			name: "busy_timeout=0",
			fields: fields{
				JournalMode:       "wal",
				BusyTimeout:       0,
				WalAutoCheckpoint: 10,
			},
			wantErr: assert.Error,
		},
		{
			name: "busy_timeout=-1",
			fields: fields{
				JournalMode:       "wal",
				BusyTimeout:       -1,
				WalAutoCheckpoint: 10,
			},
			wantErr: assert.Error,
		},
		{
			name: "wal_autocheckpoint=0",
			fields: fields{
				JournalMode:       "wal",
				BusyTimeout:       5000,
				WalAutoCheckpoint: 0,
			},
			wantErr: assert.Error,
		},
		{
			name: "wal_autocheckpoint=-1",
			fields: fields{
				JournalMode:       "wal",
				BusyTimeout:       5000,
				WalAutoCheckpoint: -1,
			},
			wantErr: assert.Error,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := Pragmas{
				JournalMode:       tt.fields.JournalMode,
				Synchronous:       tt.fields.Synchronous,
				BusyTimeout:       tt.fields.BusyTimeout,
				WalAutoCheckpoint: tt.fields.WalAutoCheckpoint,
			}
			//tt.wantErr(t, p.validate(), fmt.Sprintf("validate()"))
			tt.wantErr(t, p.Validate(), fmt.Sprintf("Validate()"))
		})
	}
}
