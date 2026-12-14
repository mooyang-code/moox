#!/usr/bin/env python3
"""列出 MooX 的垃圾清理候选项。只读：不删除、不改名、不读文件内容。

在目标主机上扫描（由本机经 host exec 传过去执行）：
    cleanup_scan.py host [--root /data/moox]
在操作员电脑上扫描：
    cleanup_scan.py local [--workdir .]

每行一项：类别、大小、最后修改日期、风险标记、绝对路径（制表符分隔）。
列出来不等于可以删，是否删除由用户决定。
"""
import argparse
import glob
import os
import stat
import subprocess
import sys
import time

DATABASE_SUFFIXES = ('.db', '.sqlite', '.duckdb', '.sst', '.parquet')


def inspect(path):
    """返回（字节数, 最新修改时间, 含数据文件, 含密钥）。不跟随符号链接。"""
    total, newest, data, secret = 0, 0, False, False
    pending = [path]
    while pending:
        current = pending.pop()
        try:
            info = os.lstat(current)
        except OSError:
            continue
        total += getattr(info, 'st_blocks', 0) * 512
        newest = max(newest, info.st_mtime)
        name = os.path.basename(current)
        if name.endswith(DATABASE_SUFFIXES):
            data = True
        if is_secret(current, name, info):
            secret = True
        if os.path.isdir(current) and not os.path.islink(current):
            try:
                pending.extend(os.path.join(current, child) for child in os.listdir(current))
            except OSError:
                pass
    return total, newest, data, secret


def is_secret(path, name, info):
    """部署根的 secrets/ 只有属主可读；源码树里的同名目录和测试样例不算。"""
    if '/testdata/' in path or name.endswith('.example'):
        return False
    if name == 'secrets':
        return stat.S_ISDIR(info.st_mode) and not info.st_mode & 0o077
    return name.endswith('.key') or name.startswith('moox.secrets')


def process_paths():
    """当前用户能看到的进程所用路径（仅 Linux）。"""
    paths = set()
    for link in glob.glob('/proc/[0-9]*/cwd') + glob.glob('/proc/[0-9]*/exe') + glob.glob('/proc/[0-9]*/fd/*'):
        try:
            paths.add(os.readlink(link))
        except OSError:
            pass
    return paths


def within(path, parent):
    return path == parent or path.startswith(parent.rstrip('/') + '/')


def human(size):
    for unit in ('B', 'K', 'M', 'G'):
        if size < 1024:
            return '%.1f%s' % (size, unit)
        size /= 1024.0
    return '%.1fT' % size


class Report:
    def __init__(self, used=(), unit_text=''):
        self.used = used
        self.unit_text = unit_text
        self.count = 0

    def add(self, category, path, note=''):
        size, newest, data, secret = inspect(path)
        flags = []
        if os.path.islink(path):
            flags.append('符号链接')
        real = os.path.realpath(path)
        if any(within(item, real) for item in self.used):
            flags.append('进程占用中')
        if path in self.unit_text:
            flags.append('单元文件引用')
        if 'keep' in os.path.basename(path).lower():
            flags.append('名称含keep')
        if data:
            flags.append('含数据文件')
        if secret:
            flags.append('含密钥')
        if note:
            flags.append(note)
        day = time.strftime('%Y-%m-%d', time.localtime(newest)) if newest else '-'
        print('\t'.join((category, human(size), day, ','.join(flags) or '-', path)))
        self.count += 1


def scan_host(root):
    home = os.path.expanduser('~')
    units_dir = os.path.join(home, '.config/systemd/user')
    units = glob.glob(os.path.join(units_dir, 'moox-*.service'))
    unit_text = ''
    for unit in units:
        with open(unit, errors='replace') as stream:
            unit_text += stream.read()
    components = {os.path.basename(unit)[len('moox-'):-len('.service')] for unit in units}
    report = Report(process_paths(), unit_text)

    if not os.path.isdir(root):
        print('# 部署根不存在：%s' % root)
    else:
        for path in sorted(glob.glob(os.path.join(root, '.deploy-*'))):
            if os.path.basename(path) != '.deploy.lock':
                report.add('部署临时文件', path)
        if not components:
            print('# 没有找到 moox 单元文件，无法判断哪些组件已移除，跳过部署根里的组件目录')
        else:
            for area in ('data', 'logs', 'config'):
                for path in sorted(glob.glob(os.path.join(root, area, '*'))):
                    if os.path.basename(path).split('.')[0] not in components:
                        report.add('无对应单元的%s' % area, path, '待核对')
            for path in sorted(glob.glob(os.path.join(root, 'bin', '*'))):
                if path not in unit_text and not path.endswith('-cli'):
                    report.add('单元未引用的程序', path, '待核对')

    # 部署根之外、主目录下名字以 moox 开头的内容：多为手工备份、构建目录或旧布局。
    for name in sorted(os.listdir(home)):
        path = os.path.join(home, name)
        if name.lower().startswith('moox') and not within(root, path) and not within(path, root):
            report.add('主目录残留', path)
    print('# 共 %d 项。只能看到当前用户的进程占用。' % report.count)


def git(workdir, *args):
    result = subprocess.run(('git', '-C', workdir) + args, capture_output=True, text=True)
    return result.returncode, result.stdout


def scan_local(workdir):
    report = Report()
    for pattern in ('moox.toml.*', 'moox.secrets.toml.*'):
        for path in sorted(glob.glob(os.path.join(workdir, pattern))):
            if not path.endswith('.example'):
                report.add('配置备份', path)
    for pattern in ('release', 'bin-linux', 'modules/collector/*.zip'):
        for path in sorted(glob.glob(os.path.join(workdir, pattern))):
            report.add('构建产物', path)
    cache = os.environ.get('XDG_CACHE_HOME') or os.path.expanduser('~/.cache')
    for path in sorted(glob.glob(os.path.join(cache, 'moox/cli/*'))):
        report.add('已下载的CLI', path, '当前版本需保留')

    code, listing = git(workdir, 'worktree', 'list', '--porcelain')
    if code == 0:
        trees = [line[len('worktree '):] for line in listing.splitlines() if line.startswith('worktree ')]
        for path in trees[1:]:  # 第一项是主工作目录
            if not os.path.isdir(path):
                continue
            status, changes = git(path, 'status', '--porcelain')
            dirty = status != 0 or changes.strip() != ''
            merged = git(path, 'merge-base', '--is-ancestor', 'HEAD', 'origin/main')[0] == 0
            note = ('有未提交改动' if dirty else '无未提交改动') + (',已合入origin/main' if merged else ',未合入origin/main')
            report.add('git工作树', path, note)
    print('# 共 %d 项。' % report.count)


def main():
    parser = argparse.ArgumentParser(description='只读列出 MooX 垃圾清理候选项')
    parser.add_argument('mode', choices=('host', 'local'))
    parser.add_argument('--root', default='/data/moox', help='目标主机上的部署根')
    parser.add_argument('--workdir', default='.', help='本机工作目录')
    args = parser.parse_args()
    print('# 类别\t大小\t最后修改\t风险标记\t路径')
    if args.mode == 'host':
        scan_host(os.path.abspath(args.root))
    else:
        scan_local(os.path.abspath(args.workdir))


if __name__ == '__main__':
    sys.exit(main())
