package checkpoint

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStoreSavesAndListsProgress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "importer.db")
	s, err := Open(path)
	require.NoError(t, err)
	got, err := s.Lookup("job", "a.csv", "factor")
	require.NoError(t, err)
	require.Equal(t, Progress{}, got)

	require.NoError(t, s.Store("job", "a.csv", "factor", Progress{BatchesDone: 2, RowsDone: 2000}))
	require.NoError(t, s.Store("job", "a.csv", "factor", Progress{BatchesDone: 3, RowsDone: 2500, Status: "done"}))
	require.NoError(t, s.Save("job", "a.csv", "storage", 1, 10, false, "boom"))
	require.NoError(t, s.Close())

	// 重新打开：断点还在，建表语句可重复执行。
	s, err = Open(path)
	require.NoError(t, err)
	defer s.Close()
	got, err = s.Lookup("job", "a.csv", "factor")
	require.NoError(t, err)
	require.Equal(t, Progress{BatchesDone: 3, RowsDone: 2500, Status: "done"}, got)
	list, err := s.List("job")
	require.NoError(t, err)
	require.Len(t, list, 2)
	require.Equal(t, "storage", list[1].Target)
	require.Equal(t, "boom", list[1].Error)
	jobs, err := s.Jobs()
	require.NoError(t, err)
	require.Equal(t, []string{"job"}, jobs)
}

func TestStoreImplementsRunnerContract(t *testing.T) {
	s, err := Open(":memory:")
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.Save("j", "f", "t", 2, 20, false, ""))
	b, r, done, err := s.Get("j", "f", "t")
	require.NoError(t, err)
	require.Equal(t, []any{int64(2), int64(20), false}, []any{b, r, done})
	require.NoError(t, s.Save("j", "f", "t", 3, 30, true, ""))
	_, _, done, _ = s.Get("j", "f", "t")
	require.True(t, done)
}

func TestStoreUsesUnixMilliMtimeAndTrigger(t *testing.T) {
	s, err := Open(":memory:")
	require.NoError(t, err)
	defer s.Close()

	require.NoError(t, s.Store("j", "a.csv", "storage", Progress{BatchesDone: 1, RowsDone: 10}))
	var storedMtime int64
	require.NoError(t, s.db.QueryRow(`SELECT c_mtime FROM t_import_checkpoints WHERE c_job_id = 'j' AND c_file = 'a.csv' AND c_target = 'storage'`).Scan(&storedMtime))
	require.GreaterOrEqual(t, storedMtime, int64(1_000_000_000_000), "Store 写入的 c_mtime 必须是 Unix 毫秒整数")

	// 默认值与 UPDATE 触发器同样使用 Unix 毫秒整数。
	_, err = s.db.Exec(`INSERT INTO t_import_checkpoints (c_job_id, c_file, c_target) VALUES ('j', 'b.csv', 'storage')`)
	require.NoError(t, err)
	var defaultMtime int64
	require.NoError(t, s.db.QueryRow(`SELECT c_mtime FROM t_import_checkpoints WHERE c_job_id = 'j' AND c_file = 'b.csv' AND c_target = 'storage'`).Scan(&defaultMtime))
	require.GreaterOrEqual(t, defaultMtime, int64(1_000_000_000_000), "默认 c_mtime 必须是 Unix 毫秒整数")

	_, err = s.db.Exec(`UPDATE t_import_checkpoints SET c_mtime = 1000 WHERE c_job_id = 'j' AND c_file = 'b.csv' AND c_target = 'storage'`)
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE t_import_checkpoints SET c_batches_done = 5 WHERE c_job_id = 'j' AND c_file = 'b.csv' AND c_target = 'storage'`)
	require.NoError(t, err)
	var triggerMtime int64
	require.NoError(t, s.db.QueryRow(`SELECT c_mtime FROM t_import_checkpoints WHERE c_job_id = 'j' AND c_file = 'b.csv' AND c_target = 'storage'`).Scan(&triggerMtime))
	require.GreaterOrEqual(t, triggerMtime, int64(1_000_000_000_000), "UPDATE 触发器必须刷新 c_mtime 为 Unix 毫秒整数")
}
