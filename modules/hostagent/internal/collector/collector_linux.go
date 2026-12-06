//go:build linux

package collector

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/hostmetricpb"
	"golang.org/x/sys/unix"
	trpc "trpc.group/trpc-go/trpc-go"
)

type Collector struct {
	mu         sync.Mutex
	readFile   func(string) ([]byte, error)
	collectFS  func() ([]*hostmetricpb.FilesystemMetric, error)
	now        func() time.Time
	prevCPU    CPUStat
	prevCPUOK  bool
	prevDiskAt time.Time
	prevDisk   map[string]DiskStat
	prevNetAt  time.Time
	prevNet    map[string]NetworkStat
	// listPIDs 列出 /proc 下的进程号；processes 记住上一次采样的进程 CPU 时间。
	listPIDs  func() ([]int, error)
	readLink  func(string) (string, error)
	processes processTracker
}

func New() *Collector {
	return &Collector{
		readFile: os.ReadFile, collectFS: filesystemMetrics, now: time.Now, listPIDs: listProcPIDs, readLink: os.Readlink,
		prevDisk: map[string]DiskStat{}, prevNet: map[string]NetworkStat{},
	}
}

func (c *Collector) Collect(ctx context.Context) (*hostmetricpb.HostSnapshot, []*hostmetricpb.CollectorStatus, error) {
	if ctx == nil {
		ctx = trpc.BackgroundContext()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	statuses := make([]*hostmetricpb.CollectorStatus, 0, 6)
	read := func(name, path string) ([]byte, error) {
		b, err := c.readFile(path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		return b, nil
	}

	snap := &hostmetricpb.HostSnapshot{Cpu: &hostmetricpb.CpuMetric{LogicalCores: uint32(runtime.NumCPU())}, Memory: &hostmetricpb.MemoryMetric{}}
	cpuData, cpuErr := read("cpu", "/proc/stat")
	var currentCPU CPUStat
	if cpuErr == nil {
		currentCPU, cpuErr = ParseCPUStat(cpuData)
	}
	statuses = append(statuses, status("cpu", cpuErr))

	memData, memErr := read("memory", "/proc/meminfo")
	var totalMemory, availableMemory uint64
	if memErr == nil {
		totalMemory, availableMemory, memErr = ParseMeminfo(memData)
	}
	statuses = append(statuses, status("memory", memErr))

	if cpuErr != nil || memErr != nil {
		return nil, statuses, fmt.Errorf("required host collectors failed: %w", errors.Join(cpuErr, memErr))
	}
	totalCPU := cpuTotal(currentCPU)
	busyCPU := cpuBusy(currentCPU)
	// 两次采样之间整机 CPU 时间的增量，进程的 CPU 占用按它折算。
	var cpuDelta uint64
	if c.prevCPUOK {
		previousTotal := cpuTotal(c.prevCPU)
		previousBusy := cpuBusy(c.prevCPU)
		if cpuMonotonic(currentCPU, c.prevCPU) && totalCPU >= previousTotal && busyCPU >= previousBusy && totalCPU > previousTotal {
			snap.Cpu.UsagePercent = float64(busyCPU-previousBusy) * 100 / float64(totalCPU-previousTotal)
			snap.Cpu.UsageAvailable = true
			cpuDelta = totalCPU - previousTotal
		}
	}
	c.prevCPU, c.prevCPUOK = currentCPU, true
	snap.Memory.TotalBytes, snap.Memory.AvailableBytes = totalMemory, availableMemory
	snap.Memory.UsedBytes = totalMemory - availableMemory
	snap.Memory.UsagePercent = float64(snap.Memory.UsedBytes) * 100 / float64(totalMemory)

	diskData, diskErr := read("disk", "/proc/diskstats")
	if diskErr == nil {
		stats, err := ParseDiskStats(diskData)
		if err == nil {
			for _, d := range stats {
				if isPartition(d.Name) {
					continue
				}
				metric := &hostmetricpb.DiskMetric{Device: d.Name, ReadBytesTotal: d.ReadSectors * 512, WriteBytesTotal: d.WriteSectors * 512, ReadOpsTotal: d.ReadOps, WriteOpsTotal: d.WriteOps, IoTimeMsTotal: d.IOTimeMS}
				if previous, ok := c.prevDisk[d.Name]; ok {
					elapsed := now.Sub(c.prevDiskAt).Seconds()
					if elapsed > 0 &&
						d.ReadSectors >= previous.ReadSectors && d.WriteSectors >= previous.WriteSectors &&
						d.ReadOps >= previous.ReadOps && d.WriteOps >= previous.WriteOps &&
						d.IOTimeMS >= previous.IOTimeMS {
						metric.ReadBytesPerSecond = float64(d.ReadSectors-previous.ReadSectors) * 512 / elapsed
						metric.WriteBytesPerSecond = float64(d.WriteSectors-previous.WriteSectors) * 512 / elapsed
						metric.ReadIops = float64(d.ReadOps-previous.ReadOps) / elapsed
						metric.WriteIops = float64(d.WriteOps-previous.WriteOps) / elapsed
						metric.UtilizationPercent = float64(d.IOTimeMS-previous.IOTimeMS) / (elapsed * 10)
						if metric.UtilizationPercent > 100 {
							metric.UtilizationPercent = 100
						}
						metric.RateAvailable = true
					}
				}
				snap.Disks = append(snap.Disks, metric)
			}
			c.prevDisk = make(map[string]DiskStat, len(stats))
			for _, d := range stats {
				c.prevDisk[d.Name] = d
			}
			c.prevDiskAt = now
			statuses = append(statuses, status("disk", nil))
		} else {
			statuses = append(statuses, status("disk", err))
		}
	} else {
		statuses = append(statuses, status("disk", diskErr))
	}

	netData, netErr := read("network", "/proc/net/dev")
	if netErr == nil {
		stats, err := ParseNetworkStats(netData)
		if err == nil {
			for _, n := range stats {
				metric := &hostmetricpb.NetworkMetric{Device: n.Name, ReceiveBytesTotal: n.ReceiveBytes, TransmitBytesTotal: n.TransmitBytes, ReceiveErrorsTotal: n.ReceiveErrors, TransmitErrorsTotal: n.TransmitErrors, ReceiveDroppedTotal: n.ReceiveDropped, TransmitDroppedTotal: n.TransmitDropped, Operstate: readOperstate(n.Name)}
				if previous, ok := c.prevNet[n.Name]; ok {
					elapsed := now.Sub(c.prevNetAt).Seconds()
					if elapsed > 0 && n.ReceiveBytes >= previous.ReceiveBytes && n.TransmitBytes >= previous.TransmitBytes {
						metric.ReceiveBytesPerSecond = float64(n.ReceiveBytes-previous.ReceiveBytes) / elapsed
						metric.TransmitBytesPerSecond = float64(n.TransmitBytes-previous.TransmitBytes) / elapsed
						metric.RateAvailable = true
					}
					if elapsed > 0 && n.ReceiveErrors >= previous.ReceiveErrors && n.TransmitErrors >= previous.TransmitErrors {
						metric.ReceiveErrorsPerSecond = float64(n.ReceiveErrors-previous.ReceiveErrors) / elapsed
						metric.TransmitErrorsPerSecond = float64(n.TransmitErrors-previous.TransmitErrors) / elapsed
						metric.ErrorRateAvailable = true
					}
				}
				snap.Networks = append(snap.Networks, metric)
			}
			c.prevNet = make(map[string]NetworkStat, len(stats))
			for _, n := range stats {
				c.prevNet[n.Name] = n
			}
			c.prevNetAt = now
			statuses = append(statuses, status("network", nil))
		} else {
			statuses = append(statuses, status("network", err))
		}
	} else {
		statuses = append(statuses, status("network", netErr))
	}

	fs, fsErr := c.collectFS()
	if fsErr != nil {
		statuses = append(statuses, status("filesystem", fsErr))
	} else {
		snap.Filesystems = fs
		statuses = append(statuses, status("filesystem", nil))
	}
	// 进程排行只是告警时的辅助信息：读不到就空着，不影响其他指标。
	// 核数取 /proc/stat 里的行数：整机增量汇总的是全部在线的核，runtime.NumCPU 在限制了 CPU 亲和性时会偏小。
	cores := CountCPUs(cpuData)
	if cores == 0 {
		cores = runtime.NumCPU()
	}
	processes, processErr := c.topProcesses(cpuDelta, cores)
	snap.TopProcesses = processes
	statuses = append(statuses, status("process", processErr))
	sort.Slice(snap.Disks, func(i, j int) bool { return snap.Disks[i].Device < snap.Disks[j].Device })
	sort.Slice(snap.Networks, func(i, j int) bool { return snap.Networks[i].Device < snap.Networks[j].Device })
	sort.Slice(snap.Filesystems, func(i, j int) bool { return snap.Filesystems[i].Mountpoint < snap.Filesystems[j].Mountpoint })
	snap.Collectors = statuses
	return snap, statuses, nil
}

func cpuTotal(stat CPUStat) uint64 {
	return stat.User + stat.Nice + stat.System + stat.Idle + stat.IOWait + stat.IRQ + stat.SoftIRQ + stat.Steal
}

func cpuBusy(stat CPUStat) uint64 {
	return stat.User + stat.Nice + stat.System + stat.IRQ + stat.SoftIRQ + stat.Steal
}

func cpuMonotonic(current, previous CPUStat) bool {
	return current.User >= previous.User &&
		current.Nice >= previous.Nice &&
		current.System >= previous.System &&
		current.Idle >= previous.Idle &&
		current.IOWait >= previous.IOWait &&
		current.IRQ >= previous.IRQ &&
		current.SoftIRQ >= previous.SoftIRQ &&
		current.Steal >= previous.Steal
}

func status(name string, err error) *hostmetricpb.CollectorStatus {
	s := &hostmetricpb.CollectorStatus{Collector: name, Success: err == nil}
	if err != nil {
		s.Error = truncate(err.Error(), 512)
	}
	return s
}
func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}
func isPartition(name string) bool {
	if strings.HasPrefix(name, "loop") || strings.HasPrefix(name, "ram") || strings.HasPrefix(name, "fd") || strings.HasPrefix(name, "sr") {
		return true
	}
	_, err := os.Stat(filepath.Join("/sys/class/block", name, "partition"))
	return err == nil
}
func readOperstate(name string) string {
	b, err := os.ReadFile(filepath.Join("/sys/class/net", name, "operstate"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func filesystemMetrics() ([]*hostmetricpb.FilesystemMetric, error) {
	b, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return nil, err
	}
	mounts, err := ParseMounts(b)
	if err != nil {
		return nil, err
	}
	return mountMetrics(mounts, unix.Statfs)
}

// mountMetrics 逐个挂载点取容量。某个挂载点 statfs 报错（例如挂载点刚被卸载、句柄失效 ESTALE、无权限）只跳过它，
// 其余照常返回，不让一个挂载点拖掉整机的文件系统指标；一个都没取到时才报错。
func mountMetrics(mounts []Mount, statfs func(string, *unix.Statfs_t) error) ([]*hostmetricpb.FilesystemMetric, error) {
	var out []*hostmetricpb.FilesystemMetric
	var firstErr error
	for _, mount := range mounts {
		if excludedFS(mount.FSType) {
			continue
		}
		var st unix.Statfs_t
		if err := statfs(mount.Mountpoint, &st); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("statfs %q: %w", mount.Mountpoint, err)
			}
			continue
		}
		blockSize := uint64(st.Bsize)
		total := st.Blocks * blockSize
		available := st.Bavail * blockSize
		used := uint64(0)
		if total >= available {
			used = total - available
		}
		metric := &hostmetricpb.FilesystemMetric{
			Device: mount.Device, Mountpoint: mount.Mountpoint, FsType: mount.FSType,
			TotalBytes: total, UsedBytes: used, AvailableBytes: available, ReadOnly: mount.ReadOnly,
		}
		if total > 0 {
			metric.UsagePercent = float64(used) * 100 / float64(total)
		}
		out = append(out, metric)
	}
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

func excludedFS(fs string) bool {
	switch fs {
	case "proc", "sysfs", "devtmpfs", "devpts", "tmpfs", "cgroup", "cgroup2", "overlay", "squashfs", "pstore", "securityfs", "debugfs", "tracefs", "configfs", "fusectl", "mqueue", "hugetlbfs", "autofs", "binfmt_misc", "efivarfs", "bpf", "rpc_pipefs", "nsfs":
		return true
	}
	return strings.HasPrefix(fs, "nfs") || strings.HasPrefix(fs, "fuse")
}

// topProcesses 读 /proc 下每个进程的 stat，返回 CPU 与内存占用最高的几个。
// 采样期间退出的进程读不到是正常的，跳过；只对入选的进程再读一次 exe 链接取进程名。
// 这里只用 stat 和 readlink：都不需要目标进程的内存映射锁，目标进程卡住时不会把采集一起卡住。
func (c *Collector) topProcesses(cpuDelta uint64, cores int) ([]*hostmetricpb.ProcessMetric, error) {
	pids, err := c.listPIDs()
	if err != nil {
		c.processes.reset()
		return nil, fmt.Errorf("process: %w", err)
	}
	stats := make([]ProcStat, 0, len(pids))
	for _, pid := range pids {
		data, err := c.readFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			continue
		}
		stat, err := ParseProcStat(data)
		if err != nil {
			continue
		}
		stats = append(stats, stat)
	}
	if len(stats) == 0 && len(pids) > 0 {
		c.processes.reset()
		return nil, errors.New("process: no readable /proc/<pid>/stat")
	}
	name := func(stat ProcStat) string {
		// 别的用户的进程、内核线程读不到 exe，退回 comm。
		exe, _ := c.readLink("/proc/" + strconv.Itoa(stat.PID) + "/exe")
		return ProcessName(exe, stat.Comm)
	}
	return c.processes.top(stats, cpuDelta, cores, uint64(os.Getpagesize()), name), nil
}

// listProcPIDs 列出 /proc 下以数字命名的目录。
func listProcPIDs() ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	pids := make([]int, 0, len(entries))
	for _, entry := range entries {
		if pid, err := strconv.Atoi(entry.Name()); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}
