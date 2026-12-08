package handler

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yikakia/nga_grep/model/gen"
)

// TestInitDefaultDB 覆盖初始化的幂等性，以及启动时对 PRAGMA 的校验不会误判。
func TestInitDefaultDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nga.db")

	require.NotPanics(t, func() { InitDefaultDB(path) })
	// 重复调用（sync 与 http 并发启动时会出现）应当直接复用已有连接。
	require.NotPanics(t, func() { InitDefaultDB(path) })

	t.Cleanup(func() {
		// 关闭全局 DB，否则 Windows 上会占用 db 文件导致 t.TempDir 清理失败。
		// 注意：sync.Once 不会重新初始化，同一包内不要再新增依赖 InitDefaultDB 的测试。
		sqlDB, err := gen.Q.ThreadCount.UnderlyingDB().DB()
		require.NoError(t, err)
		require.NoError(t, sqlDB.Close())
	})
}
