//go:build linux

package collector

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// 某个挂载点 statfs 失败只跳过它，其余挂载点照常返回；全部失败才报错。伪文件系统不调用 statfs。
func TestMountMetricsSkipsTheMountWhoseStatfsFails(t *testing.T) {
	mounts := []Mount{
		{Device: "/dev/vda1", Mountpoint: "/", FSType: "ext4"},
		{Device: "nas:/share", Mountpoint: "/mnt/stale", FSType: "ext4"},
		{Device: "tmpfs", Mountpoint: "/run", FSType: "tmpfs"},
		{Device: "/dev/vdb1", Mountpoint: "/data", FSType: "xfs", ReadOnly: true},
	}
	var called []string
	statfs := func(path string, st *unix.Statfs_t) error {
		called = append(called, path)
		if path == "/mnt/stale" {
			return errors.New("stale file handle")
		}
		st.Bsize, st.Blocks, st.Bavail = 4096, 1000, 250
		return nil
	}
	metrics, err := mountMetrics(mounts, statfs)
	require.NoError(t, err)
	require.Equal(t, []string{"/", "/mnt/stale", "/data"}, called)
	require.Len(t, metrics, 2)
	require.Equal(t, "/", metrics[0].GetMountpoint())
	require.Equal(t, uint64(4096*1000), metrics[0].GetTotalBytes())
	require.Equal(t, uint64(4096*250), metrics[0].GetAvailableBytes())
	require.Equal(t, uint64(4096*750), metrics[0].GetUsedBytes())
	require.InDelta(t, 75.0, metrics[0].GetUsagePercent(), 1e-9)
	require.Equal(t, "/data", metrics[1].GetMountpoint())
	require.True(t, metrics[1].GetReadOnly())

	_, err = mountMetrics(mounts, func(string, *unix.Statfs_t) error { return errors.New("permission denied") })
	require.ErrorContains(t, err, `statfs "/": permission denied`)
}
